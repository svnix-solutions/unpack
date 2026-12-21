// Package flatcar builds the Ignition configs that install Flatcar machines for Unpack. A machine's config comes from
// node.bu, the Butane file people can also fill in by hand, so the two never drift apart.
package flatcar

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed node.bu
var nodeBu []byte

// IgnitionVersion is the Ignition spec the configs use; Butane's flatcar 1.0.0 variant gives the same.
const IgnitionVersion = "3.3.0"

// The values node.bu is written for, replaced in a machine's config.
const (
	templateVersion = "0.1.1"
	templateArch    = "amd64"
	templateRelease = "https://github.com/svnix-solutions/unpack/releases"
	joinPlaceholder = "https://REPLACE_ME:8443#REPLACE_ME"
	sshPlaceholder  = "ssh-ed25519 REPLACE_ME"
	hashPlaceholder = "sha256-REPLACE_ME"
	joinAgentStart  = "ExecStart=/usr/bin/unpackd join agent"
)

// NodeOptions are the values of one machine's config.
type NodeOptions struct {
	// JoinString is the join key's string, written to /etc/unpack/join.
	JoinString string
	// Version and Arch (amd64 or arm64) pick unpackd's sysext image.
	Version, Arch string
	// ReleaseURL is where the image is downloaded from, laid out like the GitHub releases. Empty: GitHub.
	ReleaseURL string
	// SysextSHA256 is the image's SHA-256, from the release's checksums.txt.
	SysextSHA256 string
	// SSHKey is a public key for the core user. Empty: none.
	SSHKey string
	// Ingress makes the machine take ingress traffic, on its detected public IP.
	Ingress bool
	// Merge is Ignition config merged into this one.
	Merge []byte
}

// SysextName is the release file with unpackd's sysext image.
func SysextName(version, arch string) string { return "unpack-" + version + "-" + arch + ".raw" }

var (
	sha256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

// NodeConfig returns a machine's Ignition config, as JSON.
func NodeConfig(o NodeOptions) ([]byte, error) {
	switch {
	case o.Arch != "amd64" && o.Arch != "arm64":
		return nil, fmt.Errorf("%q isn't a supported architecture: amd64 or arm64", o.Arch)
	case !versionPattern.MatchString(o.Version):
		return nil, fmt.Errorf("%q isn't a release version", o.Version)
	case !sha256Pattern.MatchString(o.SysextSHA256):
		return nil, errors.New("the sysext image's SHA-256 is missing")
	case o.JoinString == "" || strings.ContainsAny(o.JoinString, "\n\r"):
		return nil, errors.New("the join string is missing")
	case strings.ContainsAny(o.SSHKey, "\n\r"):
		return nil, errors.New("the SSH key must be one line")
	}
	if len(o.Merge) > 0 {
		if err := checkMerge(o.Merge); err != nil {
			return nil, err
		}
	}
	release := strings.TrimSuffix(o.ReleaseURL, "/")
	if release == "" {
		release = templateRelease
	}

	cfg, err := parseNodeBu()
	if err != nil {
		return nil, err
	}
	out := ignitionConfig{Ignition: ignitionSection{Version: IgnitionVersion}}

	if o.SSHKey != "" {
		for _, u := range cfg.Passwd.Users {
			keys := make([]string, 0, len(u.SSHAuthorizedKeys))
			for _, k := range u.SSHAuthorizedKeys {
				if k == sshPlaceholder {
					k = o.SSHKey
				}
				keys = append(keys, k)
			}
			out.Passwd = &ignitionPasswd{Users: append(out.Passwd.users(), ignitionUser{Name: u.Name, SSHAuthorizedKeys: keys})}
		}
	}

	sysext := func(s string) string {
		s = strings.ReplaceAll(s, templateRelease+"/download/v"+templateVersion+"/", release+"/download/v"+o.Version+"/")
		return strings.ReplaceAll(s, SysextName(templateVersion, templateArch), SysextName(o.Version, o.Arch))
	}
	for _, f := range cfg.Storage.Files {
		file := ignitionFile{Path: sysext(f.Path), Mode: f.Mode, Overwrite: f.Overwrite}
		switch {
		case f.Contents.Source != "":
			file.Contents.Source = sysext(f.Contents.Source)
			if f.Contents.Verification.Hash == hashPlaceholder {
				file.Contents.Verification = &ignitionVerification{Hash: "sha256-" + o.SysextSHA256}
			}
		default:
			text := f.Contents.Inline
			if text == joinPlaceholder {
				text = o.JoinString
			}
			file.Contents.Source = dataURL([]byte(text))
		}
		out.Storage.Files = append(out.Storage.Files, file)
	}
	for _, l := range cfg.Storage.Links {
		out.Storage.Links = append(out.Storage.Links, ignitionLink{Path: l.Path, Target: sysext(l.Target), Hard: l.Hard})
	}
	for _, u := range cfg.Systemd.Units {
		contents := u.Contents
		if u.Name == "unpack-join.service" && o.Ingress {
			contents = strings.Replace(contents, joinAgentStart+"\n", joinAgentStart+" --public-ip auto\n", 1)
		}
		out.Systemd.Units = append(out.Systemd.Units, ignitionUnit{Name: u.Name, Enabled: u.Enabled, Contents: contents})
	}
	if len(o.Merge) > 0 {
		out.Ignition.Config = &ignitionConfigRefs{Merge: []ignitionResource{{Source: dataURL(o.Merge)}}}
	}

	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if s := string(b); strings.Contains(s, "REPLACE_ME") {
		return nil, errors.New("node.bu has a placeholder the config doesn't fill")
	}
	return b, nil
}

// checkMerge accepts Ignition config of spec 3.x.
func checkMerge(b []byte) error {
	var c struct {
		Ignition struct {
			Version string `json:"version"`
		} `json:"ignition"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("the Ignition config to merge isn't JSON: %w", err)
	}
	if !strings.HasPrefix(c.Ignition.Version, "3.") {
		return fmt.Errorf("the Ignition config to merge must use spec 3.x, not %q", c.Ignition.Version)
	}
	return nil
}

func dataURL(b []byte) string { return "data:;base64," + base64.StdEncoding.EncodeToString(b) }

// butane is the part of Butane's flatcar variant that node.bu uses.
type butane struct {
	Variant string `yaml:"variant"`
	Version string `yaml:"version"`
	Passwd  struct {
		Users []struct {
			Name              string   `yaml:"name"`
			SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys"`
		} `yaml:"users"`
	} `yaml:"passwd"`
	Storage struct {
		Files []struct {
			Path      string `yaml:"path"`
			Mode      int    `yaml:"mode"`
			Overwrite *bool  `yaml:"overwrite"`
			Contents  struct {
				Inline       string `yaml:"inline"`
				Source       string `yaml:"source"`
				Verification struct {
					Hash string `yaml:"hash"`
				} `yaml:"verification"`
			} `yaml:"contents"`
		} `yaml:"files"`
		Links []struct {
			Path   string `yaml:"path"`
			Target string `yaml:"target"`
			Hard   bool   `yaml:"hard"`
		} `yaml:"links"`
	} `yaml:"storage"`
	Systemd struct {
		Units []struct {
			Name     string `yaml:"name"`
			Enabled  *bool  `yaml:"enabled"`
			Contents string `yaml:"contents"`
		} `yaml:"units"`
	} `yaml:"systemd"`
}

func parseNodeBu() (*butane, error) {
	dec := yaml.NewDecoder(strings.NewReader(string(nodeBu)))
	dec.KnownFields(true)
	var b butane
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("read node.bu: %w", err)
	}
	if b.Variant != "flatcar" || b.Version != "1.0.0" {
		return nil, fmt.Errorf("node.bu is Butane %s %s, not flatcar 1.0.0", b.Variant, b.Version)
	}
	return &b, nil
}

type ignitionConfig struct {
	Ignition ignitionSection `json:"ignition"`
	Passwd   *ignitionPasswd `json:"passwd,omitempty"`
	Storage  struct {
		Files []ignitionFile `json:"files,omitempty"`
		Links []ignitionLink `json:"links,omitempty"`
	} `json:"storage"`
	Systemd struct {
		Units []ignitionUnit `json:"units,omitempty"`
	} `json:"systemd"`
}

type ignitionSection struct {
	Version string              `json:"version"`
	Config  *ignitionConfigRefs `json:"config,omitempty"`
}

type ignitionConfigRefs struct {
	Merge []ignitionResource `json:"merge,omitempty"`
}

type ignitionResource struct {
	Source       string                `json:"source"`
	Verification *ignitionVerification `json:"verification,omitempty"`
}

type ignitionVerification struct {
	Hash string `json:"hash"`
}

type ignitionPasswd struct {
	Users []ignitionUser `json:"users"`
}

func (p *ignitionPasswd) users() []ignitionUser {
	if p == nil {
		return nil
	}
	return p.Users
}

type ignitionUser struct {
	Name              string   `json:"name"`
	SSHAuthorizedKeys []string `json:"sshAuthorizedKeys,omitempty"`
}

type ignitionFile struct {
	Path      string           `json:"path"`
	Mode      int              `json:"mode,omitempty"`
	Overwrite *bool            `json:"overwrite,omitempty"`
	Contents  ignitionResource `json:"contents"`
}

type ignitionLink struct {
	Path   string `json:"path"`
	Target string `json:"target"`
	Hard   bool   `json:"hard"`
}

type ignitionUnit struct {
	Name     string `json:"name"`
	Enabled  *bool  `json:"enabled,omitempty"`
	Contents string `json:"contents,omitempty"`
}
