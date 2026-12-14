package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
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
}

// LoadUntrustedProject loads a Compose file written by someone who mustn't get access to the machine this runs on,
// such as a user of a web console that deploys on their behalf.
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
	name, err := checkUntrustedYAML(content)
	if err != nil {
		return nil, nil, err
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
	path := filepath.Join(dir, "compose.yaml")
	if err = os.WriteFile(path, content, 0o600); err != nil {
		return nil, nil, fmt.Errorf("write compose file: %w", err)
	}

	env := make([]string, 0, len(opts.Env))
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	project, warnings, err := loadProjectWith(ctx, []string{path}, []composecli.ProjectOptionsFn{
		composecli.WithWorkingDirectory(dir),
		composecli.WithName(name),
		composecli.WithEnv(env),
		composecli.WithProfiles(opts.Profiles),
	})
	if err != nil {
		// The temporary directory means nothing to the caller.
		return nil, nil, errors.New(strings.ReplaceAll(err.Error(), dir+string(filepath.Separator), ""))
	}

	// Check the loaded project too, in case the YAML check missed a way to spell one of these.
	if err = checkUntrustedProject(project); err != nil {
		return nil, nil, err
	}
	return project, warnings, nil
}

// untrustedKeys are the keys that read local files or run local commands, by section.
var untrustedKeys = map[string][]string{
	"services": {"env_file", "label_file", "build", "credential_spec"},
	"secrets":  {"file", "driver", "driver_opts", SecretCommandExtensionKey},
	"configs":  {"file"},
}

// checkUntrustedYAML refuses the parts of a Compose file that read local files or run local commands, before
// compose-go loads it, since loading already reads them. It returns the file's top-level name, if any.
func checkUntrustedYAML(content []byte) (string, error) {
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
						if slices.Contains(untrustedKeys[key], field) {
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
