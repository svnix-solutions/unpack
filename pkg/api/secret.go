package api

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// SecretsDir is where secret files are mounted in a container when the mount doesn't give a path.
const SecretsDir = "/run/secrets"

// MaxSecretSize is the largest secret value the cluster stores.
const MaxSecretSize = 64 << 10

var secretNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// ValidateSecretName checks the name of a cluster secret: 1 to 128 letters, digits, '.', '_', '-' and '/', starting
// with a letter or digit, without empty, '.' or '..' path segments.
func ValidateSecretName(name string) error {
	if !secretNamePattern.MatchString(name) {
		return fmt.Errorf("invalid secret name %q: use 1 to 128 letters, digits, '.', '_', '-' and '/', "+
			"starting with a letter or digit", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid secret name %q: empty, '.' and '..' segments aren't allowed", name)
		}
	}
	return nil
}

// SecretRef is a cluster secret a container uses, and the revision of its value when the container was deployed.
// A new revision makes the deployment recreate the container, so it gets the new value.
type SecretRef struct {
	Name     string
	Revision string `json:",omitempty"`
}

// SecretMount mounts a cluster secret into a container as a file.
type SecretMount struct {
	// Secret is the name of the cluster secret.
	Secret string
	// ContainerPath is the absolute path of the file in the container. Default is /run/secrets/<Secret>.
	ContainerPath string `json:",omitempty"`
	// Uid owns the file. Default is 0.
	Uid string `json:",omitempty"`
	// Gid owns the file. Default is 0.
	Gid string `json:",omitempty"`
	// Mode of the file. Default is 0400.
	Mode *os.FileMode `json:",omitempty"`
}

// Path returns the path of the file in the container.
func (m *SecretMount) Path() string {
	if m.ContainerPath != "" {
		return m.ContainerPath
	}
	return SecretsDir + "/" + m.Secret
}

// Validate checks the mount.
func (m *SecretMount) Validate() error {
	if err := ValidateSecretName(m.Secret); err != nil {
		return err
	}
	cm := ConfigMount{ConfigName: m.Secret, ContainerPath: m.ContainerPath, Uid: m.Uid, Gid: m.Gid}
	if err := cm.Validate(); err != nil {
		return fmt.Errorf("secret %q: %w", m.Secret, err)
	}
	if m.ContainerPath != "" && filepath.Clean(m.ContainerPath) == "/" {
		return fmt.Errorf("secret %q: container path must be a file", m.Secret)
	}
	return nil
}

// Clone returns a deep copy of the mount.
func (m *SecretMount) Clone() SecretMount {
	c := *m
	if m.Mode != nil {
		mode := *m.Mode
		c.Mode = &mode
	}
	return c
}

// SecretNames returns the names of the cluster secrets the container spec mounts or sets as environment variables,
// sorted and without duplicates.
func (s *ContainerSpec) SecretNames() []string {
	var names []string
	for _, m := range s.SecretMounts {
		names = append(names, m.Secret)
	}
	for _, name := range s.SecretEnv {
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// validateSecrets checks the container's secret mounts and environment variables, and that Secrets lists exactly the
// secrets they use.
func (s *ContainerSpec) validateSecrets() error {
	paths := make(map[string]string)
	for _, m := range s.SecretMounts {
		if err := m.Validate(); err != nil {
			return err
		}
		p := filepath.Clean(m.Path())
		if other, ok := paths[p]; ok {
			return fmt.Errorf("secrets %q and %q are mounted at the same path %q", other, m.Secret, p)
		}
		paths[p] = m.Secret
	}
	for env, name := range s.SecretEnv {
		if env == "" {
			return fmt.Errorf("secret %q is set as an environment variable without a name", name)
		}
		if err := ValidateSecretName(name); err != nil {
			return err
		}
		if _, ok := s.Env[env]; ok {
			return fmt.Errorf("environment variable %q is set both as a value and from secret %q", env, name)
		}
	}
	if len(s.Secrets) == 0 {
		// The revisions are filled in at deploy time, so a spec without them is valid.
		return nil
	}
	names := make([]string, 0, len(s.Secrets))
	for _, r := range s.Secrets {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	if !slices.Equal(slices.Compact(names), s.SecretNames()) || len(names) != len(s.Secrets) {
		return fmt.Errorf("the secret revisions don't match the secrets the container uses")
	}
	return nil
}
