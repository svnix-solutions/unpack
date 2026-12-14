package snapshot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"golang.org/x/crypto/ssh"
)

// Namespace is where the snapshot settings live in the cluster store, so every machine sees them.
const Namespace = "snapshots"

const (
	publicKeyKey    = "public_key"
	targetsPrefix   = TargetsPrefix
	schedulesPrefix = "schedule/"
)

// SettingsStore is the cluster store's keyspace for snapshot settings.
type SettingsStore interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Target is where snapshots are uploaded: S3-compatible storage or an SFTP server.
type Target struct {
	Name string      `json:"name"`
	S3   *S3Config   `json:"s3,omitempty"`
	SFTP *SFTPConfig `json:"sftp,omitempty"`
}

// SFTPConfig is a directory on an SFTP server.
type SFTPConfig struct {
	Host       string `json:"host"`
	Port       int    `json:"port,omitempty"`
	User       string `json:"user"`
	Path       string `json:"path,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	Password   string `json:"password,omitempty"`
	// HostKey is the server's pinned host key, in authorized_keys format.
	HostKey string `json:"host_key,omitempty"`
}

func (c *SFTPConfig) addr() string {
	port := c.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

// S3Config is an S3-compatible bucket.
type S3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	Insecure        bool   `json:"insecure,omitempty"`
}

var targetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Validate checks a target before it's stored.
func (t Target) Validate() error {
	if !targetName.MatchString(t.Name) {
		return fmt.Errorf("target name %q: use letters, digits, '-' and '_', at most 63", t.Name)
	}
	switch {
	case t.S3 == nil && t.SFTP == nil:
		return errors.New("a target needs S3 or SFTP settings")
	case t.S3 != nil && t.SFTP != nil:
		return errors.New("a target is S3 or SFTP, not both")
	case t.SFTP != nil:
		return t.SFTP.validate()
	}
	s := t.S3
	switch {
	case s.Endpoint == "":
		return errors.New("S3 endpoint is required")
	case strings.Contains(s.Endpoint, "://") || strings.Contains(s.Endpoint, "/"):
		return errors.New("S3 endpoint is a host and optional port, without a scheme or path")
	case s.Bucket == "":
		return errors.New("S3 bucket is required")
	case s.AccessKeyID == "" || s.SecretAccessKey == "":
		return errors.New("S3 access key ID and secret are required")
	}
	if strings.Contains(s.Prefix, "..") {
		return errors.New("S3 prefix must not contain '..'")
	}
	return nil
}

func (c *SFTPConfig) validate() error {
	switch {
	case c.Host == "":
		return errors.New("SFTP host is required")
	case strings.ContainsAny(c.Host, "/@ ") || strings.Contains(c.Host, "://"):
		return errors.New("SFTP host is a name or address, without a scheme, user or path")
	case c.Port < 0 || c.Port > 65535:
		return errors.New("SFTP port must be between 1 and 65535")
	case c.User == "":
		return errors.New("SFTP user is required")
	case c.PrivateKey == "" && c.Password == "":
		return errors.New("SFTP needs a private key or a password")
	case strings.Contains(c.Path, ".."):
		return errors.New("SFTP path must not contain '..'")
	}
	if c.PrivateKey != "" {
		if _, err := ssh.ParsePrivateKey([]byte(c.PrivateKey)); err != nil {
			return fmt.Errorf("SFTP private key: %w (use a key without a passphrase)", err)
		}
	}
	if c.HostKey != "" {
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.HostKey)); err != nil {
			return fmt.Errorf("SFTP host key: %w", err)
		}
	}
	return nil
}

type settings struct {
	s SettingsStore
}

// publicKey returns the cluster's age recipient, or nil when none is set.
func (s settings) publicKey(ctx context.Context) (*age.X25519Recipient, error) {
	rec, err := s.s.Get(ctx, publicKeyKey)
	if errors.Is(err, store.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := age.ParseX25519Recipient(strings.TrimSpace(string(rec.Value)))
	if err != nil {
		return nil, fmt.Errorf("stored snapshot public key: %w", err)
	}
	return r, nil
}

func (s settings) setPublicKey(ctx context.Context, key string) error {
	r, err := age.ParseX25519Recipient(strings.TrimSpace(key))
	if err != nil {
		return fmt.Errorf("public key: %w", err)
	}
	return s.s.Put(ctx, publicKeyKey, []byte(r.String()))
}

func (s settings) target(ctx context.Context, name string) (Target, error) {
	rec, err := s.s.Get(ctx, targetsPrefix+name)
	if errors.Is(err, store.ErrKeyNotFound) {
		return Target{}, fmt.Errorf("no snapshot target %q", name)
	}
	if err != nil {
		return Target{}, err
	}
	var t Target
	if err = json.Unmarshal(rec.Value, &t); err != nil {
		return Target{}, fmt.Errorf("parse target %q: %w", name, err)
	}
	return t, nil
}

func (s settings) targets(ctx context.Context) ([]Target, error) {
	recs, err := s.s.List(ctx, targetsPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	targets := make([]Target, 0, len(recs))
	for _, rec := range recs {
		var t Target
		if err = json.Unmarshal(rec.Value, &t); err != nil {
			return nil, fmt.Errorf("parse target %s: %w", rec.Key, err)
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// putTarget stores a target. An empty secret keeps the one already stored under the same name, and so does an empty
// SFTP host key while the host and port stay the same. pin is called for an SFTP target that still has no host key.
func (s settings) putTarget(ctx context.Context, t Target, pin func(context.Context, *SFTPConfig) (string, error)) error {
	old, oldErr := s.target(ctx, t.Name)
	if t.S3 != nil && t.S3.SecretAccessKey == "" && oldErr == nil && old.S3 != nil {
		t.S3.SecretAccessKey = old.S3.SecretAccessKey
	}
	if c := t.SFTP; c != nil && oldErr == nil && old.SFTP != nil {
		if c.PrivateKey == "" && c.Password == "" {
			c.PrivateKey, c.Password = old.SFTP.PrivateKey, old.SFTP.Password
		}
		if c.HostKey == "" && c.addr() == old.SFTP.addr() {
			c.HostKey = old.SFTP.HostKey
		}
	}
	if err := t.Validate(); err != nil {
		return err
	}
	if t.SFTP != nil && t.SFTP.HostKey == "" {
		key, err := pin(ctx, t.SFTP)
		if err != nil {
			return err
		}
		t.SFTP.HostKey = key
	}
	if err := t.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return s.s.Put(ctx, targetsPrefix+t.Name, b)
}

func (s settings) deleteTarget(ctx context.Context, name string) error {
	if _, err := s.target(ctx, name); err != nil {
		return err
	}
	return s.s.Delete(ctx, targetsPrefix+name, store.KeyspaceDeleteOptions{})
}

// Schedule takes snapshots of a volume on its machine at the times its cron expression gives.
type Schedule struct {
	ID          string    `json:"id"`
	Volume      string    `json:"volume"`
	MachineID   string    `json:"machine_id"`
	Target      string    `json:"target"`
	Cron        string    `json:"cron"`
	TimeZone    string    `json:"time_zone,omitempty"`
	Consistency string    `json:"consistency"`
	Before      *Hook     `json:"before,omitempty"`
	After       *Hook     `json:"after,omitempty"`
	Updated     time.Time `json:"updated"`
}

// Hook is a command run in a container before or after a scheduled snapshot.
type Hook struct {
	Container string        `json:"container"`
	Command   []string      `json:"command"`
	Timeout   time.Duration `json:"timeout,omitempty"`
}

var scheduleID = regexp.MustCompile(`^[a-f0-9]{12}$`)

// Validate checks a schedule before it's stored, except that its target exists.
func (sc Schedule) Validate() error {
	switch {
	case sc.ID != "" && !scheduleID.MatchString(sc.ID):
		return fmt.Errorf("schedule ID %q isn't one this cluster made", sc.ID)
	case sc.Volume == "":
		return errors.New("volume is required")
	case sc.MachineID == "":
		return errors.New("the volume's machine is required")
	case sc.Target == "":
		return errors.New("target is required")
	case sc.Consistency != "stop" && sc.Consistency != "live":
		return errors.New("consistency must be stop or live")
	}
	if _, err := parseCron(sc.Cron, sc.TimeZone); err != nil {
		return err
	}
	for name, h := range map[string]*Hook{"before": sc.Before, "after": sc.After} {
		if h == nil {
			continue
		}
		if h.Container == "" || len(h.Command) == 0 {
			return fmt.Errorf("the %s command needs a container and a command", name)
		}
		if h.Timeout < 0 || h.Timeout > time.Hour {
			return fmt.Errorf("the %s command's timeout must be at most an hour", name)
		}
	}
	return nil
}

func (s settings) schedules(ctx context.Context) ([]Schedule, error) {
	recs, err := s.s.List(ctx, schedulesPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]Schedule, 0, len(recs))
	for _, rec := range recs {
		var sc Schedule
		if err = json.Unmarshal(rec.Value, &sc); err != nil {
			return nil, fmt.Errorf("parse schedule %s: %w", rec.Key, err)
		}
		out = append(out, sc)
	}
	slices.SortFunc(out, func(a, b Schedule) int {
		return strings.Compare(a.Volume+"\x00"+a.ID, b.Volume+"\x00"+b.ID)
	})
	return out, nil
}

// putSchedule stores a schedule, giving a new one an ID, and returns it.
func (s settings) putSchedule(ctx context.Context, sc Schedule, now time.Time) (Schedule, error) {
	if sc.ID == "" {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return Schedule{}, err
		}
		sc.ID = hex.EncodeToString(b)
	} else if _, err := s.s.Get(ctx, schedulesPrefix+sc.ID); errors.Is(err, store.ErrKeyNotFound) {
		return Schedule{}, fmt.Errorf("no schedule %q", sc.ID)
	}
	if err := sc.Validate(); err != nil {
		return Schedule{}, err
	}
	if _, err := s.target(ctx, sc.Target); err != nil {
		return Schedule{}, err
	}
	sc.Updated = now.UTC().Truncate(time.Second)
	b, err := json.Marshal(sc)
	if err != nil {
		return Schedule{}, err
	}
	return sc, s.s.Put(ctx, schedulesPrefix+sc.ID, b)
}

func (s settings) deleteSchedule(ctx context.Context, id string) error {
	if _, err := s.s.Get(ctx, schedulesPrefix+id); errors.Is(err, store.ErrKeyNotFound) {
		return fmt.Errorf("no schedule %q", id)
	} else if err != nil {
		return err
	}
	return s.s.Delete(ctx, schedulesPrefix+id, store.KeyspaceDeleteOptions{})
}

// TargetsPrefix starts the keys of the snapshot targets, which hold storage credentials.
const TargetsPrefix = "target/"
