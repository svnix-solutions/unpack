package caddyconfig

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"strings"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/certmagic"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

const (
	// TLSNamespace is where the cluster's TLS settings live in the cluster store.
	TLSNamespace = "caddy-tls"
	// tlsSettingsKey is the record of the settings in TLSNamespace.
	tlsSettingsKey = "settings"

	// CA names a CaddyTLSSettings.ca can have besides a directory URL.
	CALetsEncrypt        = "letsencrypt"
	CALetsEncryptStaging = "letsencrypt-staging"
	CAZeroSSL            = "zerossl"

	// caRootFile is the file, in the Caddy config directory, with the roots to trust for a custom ACME directory.
	caRootFile = "acme-ca-root.pem"
	// caRootContainerPath is where the Caddy container sees caRootFile.
	caRootContainerPath = "/etc/caddy/" + caRootFile

	maxEmailLen  = 254
	maxCARootLen = 64 << 10
)

// caDirectories are the ACME directories of the named CAs.
var caDirectories = map[string]string{
	CALetsEncrypt:        certmagic.LetsEncryptProductionCA,
	CALetsEncryptStaging: certmagic.LetsEncryptStagingCA,
	CAZeroSSL:            certmagic.ZeroSSLProductionCA,
}

// issuerOptions are the global options that choose the issuer, email or CA. When the caddy service's own config sets
// any of them, it wins over the cluster's TLS settings.
var issuerOptions = []string{"email", "acme_ca", "acme_ca_root", "acme_eab", "cert_issuer", "local_certs", "acme_dns"}

// TLSDirectory returns the ACME directory that settings choose, empty for Caddy's default.
func TLSDirectory(s *pb.CaddyTLSSettings) string {
	if s == nil || s.Ca == "" {
		return ""
	}
	if dir, ok := caDirectories[s.Ca]; ok {
		return dir
	}
	return s.Ca
}

// ValidateTLSSettings checks settings before they're stored.
func ValidateTLSSettings(s *pb.CaddyTLSSettings) error {
	if s.Email != "" {
		addr, err := mail.ParseAddress(s.Email)
		if err != nil || addr.Address != s.Email || addr.Name != "" || len(s.Email) > maxEmailLen {
			return fmt.Errorf("email %q isn't an email address", s.Email)
		}
	}
	custom := false
	if s.Ca != "" {
		if _, ok := caDirectories[s.Ca]; !ok {
			u, err := url.Parse(s.Ca)
			if err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(s.Ca, " \t\r\n\"{}") {
				return fmt.Errorf("CA %q must be %s, %s, %s or the https URL of an ACME directory",
					s.Ca, CALetsEncrypt, CALetsEncryptStaging, CAZeroSSL)
			}
			custom = true
		}
	}
	if s.Ca == CAZeroSSL && s.Email == "" {
		return errors.New("ZeroSSL needs an email address")
	}
	if err := validateDNSChallenge(s.Dns); err != nil {
		return err
	}
	if s.CaRoot != "" {
		if !custom {
			return errors.New("a CA root is only for the URL of an ACME directory")
		}
		if len(s.CaRoot) > maxCARootLen {
			return fmt.Errorf("the CA root is larger than %d KiB", maxCARootLen>>10)
		}
		if err := checkPEMCertificates(s.CaRoot); err != nil {
			return fmt.Errorf("CA root: %w", err)
		}
	}
	return nil
}

// checkPEMCertificates requires one or more PEM certificates and nothing else.
func checkPEMCertificates(s string) error {
	rest := []byte(s)
	n := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("has a %s, only certificates are allowed", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("a certificate doesn't parse: %w", err)
		}
		n++
	}
	if n == 0 {
		return errors.New("has no PEM certificate")
	}
	if strings.TrimSpace(string(rest)) != "" {
		return errors.New("has data that isn't a PEM certificate")
	}
	return nil
}

// tlsOptions are the global options for settings, one per line.
func tlsOptions(s *pb.CaddyTLSSettings) []string {
	if s == nil {
		return nil
	}
	var opts []string
	if s.Email != "" {
		opts = append(opts, "email "+s.Email)
	}
	if dir := TLSDirectory(s); dir != "" {
		opts = append(opts, "acme_ca "+dir)
	}
	if s.CaRoot != "" {
		opts = append(opts, "acme_ca_root "+caRootContainerPath)
	}
	if usesDNS(s) && s.Dns.AllHostnames {
		// One option over several lines: the block's lines are indented with the rest.
		opts = append(opts, strings.ReplaceAll(dnsDirective("acme_dns", s.Dns, ""), "\n", "\n\t"))
	}
	return opts
}

// IssuerOverrides returns the global options in the caddy service's Caddy config that set the issuer, email or CA.
// A config that doesn't parse has none: Caddy reports its errors when it loads it.
func IssuerOverrides(global string) []string {
	tokens, start, end := globalBlock(global)
	if start < 0 {
		return nil
	}
	var found []string
	depth := 0
	line := -1
	for _, t := range tokens[start+1 : end] {
		switch t.Text {
		case "{":
			depth++
			continue
		case "}":
			depth--
			continue
		}
		// The first token on a line at the block's top level is an option name.
		if depth == 0 && t.Line != line {
			for _, o := range issuerOptions {
				if t.Text == o && !containsString(found, o) {
					found = append(found, o)
				}
			}
		}
		line = t.Line
	}
	return found
}

// applyTLSSettings adds the options for settings to the global Caddy config global, which may be empty. It adds them
// to its global options block, or puts one before it if it has none. It changes nothing when the config sets the
// issuer, email or CA itself, or when the settings have nothing to set.
func applyTLSSettings(global string, s *pb.CaddyTLSSettings) string {
	opts := tlsOptions(s)
	if len(opts) == 0 || len(IssuerOverrides(global)) > 0 {
		return global
	}
	block := "\t" + strings.Join(opts, "\n\t") + "\n"
	tokens, start, end := globalBlock(global)
	if start < 0 {
		header := "# TLS settings of the cluster.\n{\n" + block + "}\n"
		if strings.TrimSpace(global) == "" {
			return header
		}
		return header + "\n" + global
	}
	// Insert the options before the block's closing brace: the nth "}" token on its line.
	closing := tokens[end]
	nth := 0
	for _, t := range tokens[:end] {
		if t.Line == closing.Line && t.Text == "}" {
			nth++
		}
	}
	lines := strings.SplitAfter(global, "\n")
	idx := closing.Line - 1
	if idx < 0 || idx >= len(lines) {
		return global
	}
	l := lines[idx]
	pos := -1
	for i := 0; i <= nth; i++ {
		next := strings.Index(l[pos+1:], "}")
		if next < 0 {
			return global
		}
		pos += next + 1
	}
	lines[idx] = l[:pos] + "\n" + block + l[pos:]
	return strings.Join(lines, "")
}

// globalBlock tokenizes a Caddy config and finds its global options block: the tokens of the opening and closing
// braces, or -1 for both when it has none. A global options block is a block without keys at the start.
func globalBlock(config string) ([]caddyfile.Token, int, int) {
	tokens, err := caddyfile.Tokenize([]byte(config), "global")
	if err != nil || len(tokens) == 0 || tokens[0].Text != "{" {
		return nil, -1, -1
	}
	depth := 0
	for i, t := range tokens {
		switch t.Text {
		case "{":
			depth++
		case "}":
			depth--
			if depth == 0 {
				return tokens, 0, i
			}
		}
	}
	return nil, -1, -1
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TLSStore keeps the cluster's TLS settings in the cluster store.
type TLSStore struct {
	kv tlsKeyspace
}

type tlsKeyspace interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
}

func NewTLSStore(kv tlsKeyspace) *TLSStore {
	return &TLSStore{kv: kv}
}

// Get returns the settings, empty when none were stored.
func (s *TLSStore) Get(ctx context.Context) (*pb.CaddyTLSSettings, error) {
	rec, err := s.kv.Get(ctx, tlsSettingsKey)
	if errors.Is(err, store.ErrKeyNotFound) {
		return &pb.CaddyTLSSettings{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := &pb.CaddyTLSSettings{}
	if err = protojson.Unmarshal(rec.Value, out); err != nil {
		return nil, fmt.Errorf("decode TLS settings: %w", err)
	}
	return out, nil
}

// Put validates and stores the settings.
func (s *TLSStore) Put(ctx context.Context, v *pb.CaddyTLSSettings) error {
	if err := ValidateTLSSettings(v); err != nil {
		return err
	}
	b, err := protojson.Marshal(v)
	if err != nil {
		return err
	}
	return s.kv.Put(ctx, tlsSettingsKey, b)
}

func equalTLS(a, b *pb.CaddyTLSSettings) bool {
	return proto.Equal(a, b)
}
