package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v3"
)

// UntrustedOptions configures LoadUntrustedProject.
type UntrustedOptions struct {
	// Name is the project name. It's required when the file has no top-level 'name', and wins over it otherwise.
	Name string
	// Env holds the variables for interpolation and for secrets with an 'environment' source. Nothing else is
	// read: not this process's environment, nor any .env file.
	Env map[string]string
	// Profiles are the profiles to enable.
	Profiles []string
	// Overrides are more Compose files, merged over the first in order, as with several '-f' flags. Each is held to
	// the same limits.
	Overrides [][]byte
	// Build, if set, allows 'build' in services, for files that come from the repository the images are built from.
	// It's called for each service that has one, and returns the image to run in its place, such as one the caller
	// built from the same commit on a machine. Without it, 'build' is refused.
	Build func(service string, build UntrustedBuild) (image string, err error)
}

// UntrustedBuild is a service's 'build' section, for UntrustedOptions.Build. Only the parts a build from a
// repository on a machine can use are given; the rest are refused or ignored with a warning.
type UntrustedBuild struct {
	// Context is relative to the first file's directory, clean and slash-separated: "." for that directory. It may
	// start with "../"; the caller decides whether a context may leave the directory or the repository.
	Context string
	// Dockerfile is relative to the context, clean and slash-separated. Empty means "Dockerfile".
	Dockerfile string
	// Args are the build args with a value, after interpolation.
	Args map[string]string
	// Target is the stage to build, or empty for the last one.
	Target string
	// Image is the service's 'image', if it has one, which usually names the built image.
	Image string
}

// LoadUntrustedProject loads a Compose file written by someone who mustn't get access to the machine this runs on,
// such as a user of a web console that deploys on their behalf. UntrustedOptions.Overrides adds more files, and
// UntrustedOptions.Build allows 'build' sections, to deploy from a repository.
//
// Unlike LoadProject, it never reads this process's environment or a file on this machine, and never runs a command.
// It refuses everything that would: 'include', 'extends' from another file, 'env_file', 'label_file', 'build',
// secrets and configs from a 'file', and secrets from a command ('x-command' or a 'driver'). Image tag templates are
// refused too, as they read a local git repo. Cluster secrets ('external: true') are allowed: the machine that starts
// a container reads them. Warnings about features Unpack doesn't support are returned rather than printed.
//
// What the file does on the cluster, such as bind-mounting a machine's directory, is not limited.
func LoadUntrustedProject(
	ctx context.Context, content []byte, opts UntrustedOptions,
) (*types.Project, []string, error) {
	allowBuild := opts.Build != nil
	name, err := checkUntrustedYAML(content, allowBuild)
	if err != nil {
		return nil, nil, err
	}
	for i, o := range opts.Overrides {
		n, err := checkUntrustedYAML(o, allowBuild)
		if err != nil {
			return nil, nil, fmt.Errorf("override file %d: %w", i+1, err)
		}
		if n != "" {
			name = n
		}
	}
	if opts.Name != "" {
		name = opts.Name
	}
	if name == "" {
		return nil, nil, errors.New("the project needs a name: set one, or a top-level 'name' in the file")
	}
	if name != loader.NormalizeProjectName(name) {
		return nil, nil, loader.InvalidProjectNameErr(name)
	}

	// An empty directory of its own, so nothing relative to the working directory can be found.
	dir, err := os.MkdirTemp("", "unpack-compose-*")
	if err != nil {
		return nil, nil, fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)
	paths := []string{filepath.Join(dir, "compose.yaml")}
	for i := range opts.Overrides {
		paths = append(paths, filepath.Join(dir, fmt.Sprintf("override-%d.yaml", i+1)))
	}
	for i, data := range append([][]byte{content}, opts.Overrides...) {
		if err = os.WriteFile(paths[i], data, 0o600); err != nil {
			return nil, nil, fmt.Errorf("write compose file: %w", err)
		}
	}

	env := make([]string, 0, len(opts.Env))
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	project, warnings, err := loadProjectWith(ctx, paths, []composecli.ProjectOptionsFn{
		composecli.WithWorkingDirectory(dir),
		composecli.WithName(name),
		composecli.WithEnv(env),
		composecli.WithProfiles(opts.Profiles),
	})
	if err != nil {
		// The temporary directory means nothing to the caller.
		return nil, nil, errors.New(strings.ReplaceAll(err.Error(), dir+string(filepath.Separator), ""))
	}

	if allowBuild {
		w, err := replaceBuilds(project, dir, opts.Build)
		if err != nil {
			return nil, nil, err
		}
		warnings = append(warnings, w...)
	}

	// Check the loaded project too, in case the YAML check missed a way to spell one of these.
	if err = checkUntrustedProject(project); err != nil {
		return nil, nil, err
	}
	return project, warnings, nil
}

// replaceBuilds replaces each service's 'build' with the image build returns for it. dir is the project's directory.
func replaceBuilds(project *types.Project, dir string, build func(string, UntrustedBuild) (string, error)) (
	[]string, error,
) {
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(project.Services)) {
		s := project.Services[name]
		if s.Build == nil {
			continue
		}
		b, ignored, err := untrustedBuild(s.Build, dir)
		if err != nil {
			return nil, fmt.Errorf("service '%s': %w", name, err)
		}
		if len(ignored) > 0 {
			warnings = append(warnings, fmt.Sprintf("service '%s': build '%s' ignored: images are built with only "+
				"'context', 'dockerfile', 'args' and 'target'", name, strings.Join(ignored, "', '")))
		}
		b.Image = s.Image
		image, err := build(name, b)
		if err != nil {
			return nil, fmt.Errorf("service '%s': %w", name, err)
		}
		s.Image, s.Build = image, nil
		project.Services[name] = s
	}
	return warnings, nil
}

// untrustedBuild returns the parts of a build section a machine can build, and the names of the ones it ignores.
func untrustedBuild(b *types.BuildConfig, dir string) (UntrustedBuild, []string, error) {
	switch {
	case b.DockerfileInline != "":
		return UntrustedBuild{}, nil, errors.New("build 'dockerfile_inline' is not supported here: commit the Dockerfile")
	case len(b.AdditionalContexts) > 0:
		return UntrustedBuild{}, nil, errors.New("build 'additional_contexts' is not supported here")
	case len(b.SSH) > 0:
		return UntrustedBuild{}, nil, errors.New("build 'ssh' is not supported here")
	case len(b.Secrets) > 0:
		return UntrustedBuild{}, nil, errors.New("build 'secrets' is not supported here")
	case !filepath.IsAbs(b.Context):
		return UntrustedBuild{}, nil, errors.New("the build context must be a directory of the repository, not a URL")
	}
	rel, err := filepath.Rel(dir, b.Context)
	if err != nil {
		return UntrustedBuild{}, nil, fmt.Errorf("build context: %w", err)
	}
	out := UntrustedBuild{Context: filepath.ToSlash(rel), Target: b.Target}
	if b.Dockerfile != "" {
		if filepath.IsAbs(b.Dockerfile) || strings.HasPrefix(b.Dockerfile, "/") {
			return UntrustedBuild{}, nil, errors.New("the Dockerfile path must be relative to the build context")
		}
		out.Dockerfile = path.Clean(filepath.ToSlash(b.Dockerfile))
	}
	for k, v := range b.Args {
		if v != nil {
			if out.Args == nil {
				out.Args = map[string]string{}
			}
			out.Args[k] = *v
		}
	}

	var ignored []string
	for key, set := range map[string]bool{
		"cache_from": len(b.CacheFrom) > 0, "cache_to": len(b.CacheTo) > 0, "extra_hosts": len(b.ExtraHosts) > 0,
		"isolation": b.Isolation != "", "labels": len(b.Labels) > 0, "network": b.Network != "",
		"no_cache": b.NoCache, "platforms": len(b.Platforms) > 0, "privileged": b.Privileged, "pull": b.Pull,
		"shm_size": b.ShmSize != 0, "tags": len(b.Tags) > 0, "ulimits": len(b.Ulimits) > 0,
		"entitlements": len(b.Entitlements) > 0,
	} {
		if set {
			ignored = append(ignored, key)
		}
	}
	slices.Sort(ignored)
	return out, ignored, nil
}

// untrustedKeys are the keys that read local files or run local commands, by section.
var untrustedKeys = map[string][]string{
	"services": {"env_file", "label_file", "build", "credential_spec"},
	"secrets":  {"file", "driver", "driver_opts", SecretCommandExtensionKey},
	"configs":  {"file"},
}

// checkUntrustedYAML refuses the parts of a Compose file that read local files or run local commands, before
// compose-go loads it, since loading already reads them. allowBuild allows 'build' in services: loading doesn't read
// its files, and the caller replaces it. It returns the file's top-level name, if any.
func checkUntrustedYAML(content []byte, allowBuild bool) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return "", fmt.Errorf("parse compose file: %w", err)
	}
	if len(doc.Content) == 0 {
		return "", errors.New("the compose file is empty")
	}
	top, err := mapping(doc.Content[0])
	if err != nil {
		return "", fmt.Errorf("compose file: %w", err)
	}

	var name string
	for key, values := range top {
		value := values[len(values)-1]
		switch key {
		case "include":
			return "", errors.New("'include' is not allowed here: put everything in one file")
		case "name":
			name = value.Value
		case "services", "secrets", "configs":
			items, err := mapping(value)
			if err != nil {
				return "", fmt.Errorf("%s: %w", key, err)
			}
			for itemName, itemValues := range items {
				for _, item := range itemValues {
					fields, err := mapping(item)
					if err != nil {
						// compose-go reports it.
						continue
					}
					for field, fieldValues := range fields {
						allowed := allowBuild && key == "services" && field == "build"
						if slices.Contains(untrustedKeys[key], field) && !allowed {
							return "", fmt.Errorf("%s '%s': '%s' is not allowed here",
								strings.TrimSuffix(key, "s"), itemName, field)
						}
						if key != "services" || field != "extends" {
							continue
						}
						for _, ext := range fieldValues {
							if m, err := mapping(ext); err == nil && m["file"] != nil {
								return "", fmt.Errorf(
									"service '%s': 'extends' from another file is not allowed here", itemName)
							}
						}
					}
				}
			}
		}
	}
	return name, nil
}

// mapping returns the keys of a YAML mapping with every value each has, following aliases and merge keys ('<<').
// All values are kept, so a check sees whichever one compose-go ends up using.
func mapping(node *yaml.Node) (map[string][]*yaml.Node, error) {
	m := map[string][]*yaml.Node{}
	if err := addMapping(m, node, 0); err != nil {
		return nil, err
	}
	return m, nil
}

func addMapping(m map[string][]*yaml.Node, node *yaml.Node, depth int) error {
	if depth > 32 {
		return errors.New("aliases nested too deep")
	}
	for node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	switch node.Kind {
	case yaml.MappingNode:
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return nil
		}
		fallthrough
	default:
		return fmt.Errorf("line %d: expected a mapping", node.Line)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		for value.Kind == yaml.AliasNode {
			value = value.Alias
		}
		if key.Value == "<<" && key.Tag == "!!merge" {
			merged := []*yaml.Node{value}
			if value.Kind == yaml.SequenceNode {
				merged = value.Content
			}
			for _, mm := range merged {
				if err := addMapping(m, mm, depth+1); err != nil {
					return err
				}
			}
			continue
		}
		m[key.Value] = append(m[key.Value], value)
	}
	return nil
}

func checkUntrustedProject(project *types.Project) error {
	for _, s := range project.AllServices() {
		switch {
		case len(s.EnvFiles) > 0:
			return fmt.Errorf("service '%s': 'env_file' is not allowed here", s.Name)
		case len(s.LabelFiles) > 0:
			return fmt.Errorf("service '%s': 'label_file' is not allowed here", s.Name)
		case s.Build != nil:
			return fmt.Errorf("service '%s': 'build' is not allowed here", s.Name)
		case s.Image == "":
			return fmt.Errorf("service '%s': 'image' is required", s.Name)
		case strings.Contains(s.Image, "{{"):
			return fmt.Errorf("service '%s': image templates are not allowed here", s.Name)
		}
	}
	for name, secret := range project.Secrets {
		if secret.File != "" || secret.Driver != "" {
			return fmt.Errorf("secret '%s': only 'environment' and 'external' (cluster) secrets are allowed here", name)
		}
	}
	for name, config := range project.Configs {
		if config.File != "" {
			return fmt.Errorf("config '%s': 'file' is not allowed here, use 'content'", name)
		}
	}
	return nil
}
