// Package boot installs Flatcar on bare machines that join the cluster with a join key. An install code stands for a
// join key and the options of the machine's Ignition config, kept sealed in the cluster store. Caddy serves the boot
// files under /boot/ on the hook hostname, and passes the requests to the machine's hook receiver, which hands them
// to this package.
package boot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/flatcar"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Namespace is the cluster store keyspace of the install codes.
	Namespace = "boot"
	// CodePrefix starts the keys of the codes: c/<SHA-256 of the code>. Their values are sealed.
	CodePrefix = "c/"
	// MaxCodes is the most codes kept.
	MaxCodes = 1000
	// MaxMerge is the largest Ignition config to merge.
	MaxMerge = 64 << 10

	defaultTTL = 24 * time.Hour
	maxTTL     = 30 * 24 * time.Hour
)

// Alphabet is the install codes' 32 characters: no 0, O, 1 or I, which look alike.
const Alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// Code states.
const (
	StateWaiting    = "waiting"
	StateInstalling = "installing"
	StateJoined     = "joined"
	StateUsedUp     = "used_up"
	StateExpired    = "expired"
	StateRevoked    = "revoked"
	StateUnknown    = "unknown"
)

var (
	channels      = []string{"stable", "beta", "alpha", "lts"}
	diskPattern   = regexp.MustCompile(`^/dev/[A-Za-z0-9/_.:-]{1,120}$`)
	sshKeyPattern = regexp.MustCompile(`^(ssh-(ed25519|rsa)|ecdsa-sha2-nistp(256|384|521)|sk-[a-z0-9@.-]+) [A-Za-z0-9+/=]+( [^\n\r]*)?$`)
	dnsLabel      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Keyspace is the part of the cluster store keyspace the codes use. Code values must be sealed by it.
type Keyspace interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// JoinKeys returns the keys of the join service on a machine.
type JoinKeys func(ctx context.Context, machineID string) ([]*pb.JoinKey, error)

// Checksum returns the SHA-256 of a release file.
type Checksum func(ctx context.Context, version *semver.Version, name string) (string, error)

// record is a code as kept in the store.
type record struct {
	ID            string    `json:"id"`
	JoinMachineID string    `json:"joinMachineId"`
	JoinKeyID     string    `json:"joinKeyId"`
	Name          string    `json:"name,omitempty"`
	Uses          int32     `json:"uses"`
	Expires       time.Time `json:"expires"`
	Created       time.Time `json:"created"`
	Cluster       string    `json:"cluster,omitempty"`
	Channel       string    `json:"channel"`
	Version       string    `json:"version"`
	SSHKey        string    `json:"sshKey,omitempty"`
	Ingress       bool      `json:"ingress,omitempty"`
	Disk          string    `json:"disk,omitempty"`
	Wipe          bool      `json:"wipe,omitempty"`
	MergesConfig  bool      `json:"mergesConfig,omitempty"`
	// JoinString and Merge are cleared, and Spent says why, once the code can't be used any more.
	JoinString string `json:"joinString,omitempty"`
	Merge      []byte `json:"merge,omitempty"`
	Spent      string `json:"spent,omitempty"`

	Fetched       time.Time `json:"fetched,omitzero"`
	FetchedFrom   string    `json:"fetchedFrom,omitempty"`
	Report        string    `json:"report,omitempty"`
	ReportMessage string    `json:"reportMessage,omitempty"`
	Reported      time.Time `json:"reported,omitzero"`
}

// spend clears what the code needs to install a machine, once it can't any more.
func (r *record) spend(why string) {
	r.JoinString, r.Merge, r.Spent = "", nil, why
}

func (r *record) proto() *pb.InstallCode {
	c := &pb.InstallCode{
		Id: r.ID, JoinMachineId: r.JoinMachineID, JoinKeyId: r.JoinKeyID, Name: r.Name, Uses: r.Uses,
		Expires: timestamppb.New(r.Expires), Created: timestamppb.New(r.Created), Cluster: r.Cluster,
		Channel: r.Channel, Version: r.Version, SshKey: r.SSHKey, Ingress: r.Ingress, Disk: r.Disk, Wipe: r.Wipe,
		MergesIgnition: r.MergesConfig, FetchedFrom: r.FetchedFrom, Report: r.Report, ReportMessage: r.ReportMessage,
	}
	if !r.Fetched.IsZero() {
		c.Fetched = timestamppb.New(r.Fetched)
	}
	if !r.Reported.IsZero() {
		c.Reported = timestamppb.New(r.Reported)
	}
	return c
}

// Server serves the Boot API and the boot files.
type Server struct {
	pb.UnimplementedBootServer
	kv         Keyspace
	hostname   func(ctx context.Context) (string, error)
	joinKeys   JoinKeys
	checksum   Checksum
	releaseURL string
	now        func() time.Time
	log        *slog.Logger
	limiter    *limiter
	// mu makes reading and writing a code a single step on this machine.
	mu sync.Mutex
	// sums caches release checksums: version/file to SHA-256.
	sums sync.Map
}

// NewServer returns a server that keeps the codes in kv. hostname returns the hook hostname, joinKeys reads a join
// service's keys, and checksum and releaseURL find unpackd's sysext images.
func NewServer(kv Keyspace, hostname func(context.Context) (string, error), joinKeys JoinKeys, checksum Checksum,
	releaseURL string,
) *Server {
	return &Server{
		kv: kv, hostname: hostname, joinKeys: joinKeys, checksum: checksum, releaseURL: releaseURL,
		now: time.Now, log: slog.With("component", "boot"), limiter: newLimiter(),
	}
}

// NewCode returns a random code, as XXXX-XXXX.
func NewCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = Alphabet[int(b[i])%len(Alphabet)] // 256 is a multiple of 32, so every character is as likely
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// Normalize returns a code as XXXX-XXXX, from what someone typed, or "" if it can't be one.
func Normalize(typed string) string {
	var b []byte
	for _, c := range strings.ToUpper(typed) {
		switch {
		case c == '-' || c == ' ':
		case c < 128 && strings.IndexByte(Alphabet, byte(c)) >= 0:
			b = append(b, byte(c))
		default:
			return ""
		}
	}
	if len(b) != 8 {
		return ""
	}
	return string(b[:4]) + "-" + string(b[4:])
}

func codeKey(code string) string {
	sum := sha256.Sum256([]byte(code))
	return CodePrefix + hex.EncodeToString(sum[:])
}

func newID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) CreateInstallCode(ctx context.Context, req *pb.CreateInstallCodeRequest) (
	*pb.CreateInstallCodeResponse, error,
) {
	hostname, err := s.hostname(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read the hook hostname: %v", err)
	}
	if hostname == "" {
		return nil, status.Error(codes.FailedPrecondition, "the cluster has no hook hostname, which serves the boot "+
			"files: set one with 'unpack hook host HOSTNAME'")
	}

	uses := req.Uses
	if uses == 0 {
		uses = 1
	}
	ttl := defaultTTL
	if req.Ttl != nil {
		ttl = req.Ttl.AsDuration()
	}
	channel := req.Channel
	if channel == "" {
		channel = "stable"
	}
	invalid := func(format string, a ...any) error { return status.Errorf(codes.InvalidArgument, format, a...) }
	switch {
	case req.JoinString == "" || strings.ContainsAny(req.JoinString, "\n\r"):
		return nil, invalid("a join string is required")
	case req.JoinMachineId == "" || req.JoinKeyId == "":
		return nil, invalid("the join key's machine and ID are required")
	case uses < 1 || uses > 100:
		return nil, invalid("uses must be 1 to 100")
	case ttl < time.Minute || ttl > maxTTL:
		return nil, invalid("the validity must be 1 minute to 30 days")
	case req.Name != "" && uses != 1:
		return nil, invalid("a name is only for a code with one use")
	case req.Name != "" && !dnsLabel.MatchString(req.Name):
		return nil, invalid("%q isn't a machine name: lowercase letters, digits and dashes", req.Name)
	case !slices.Contains(channels, channel):
		return nil, invalid("%q isn't a Flatcar channel: %s", channel, strings.Join(channels, ", "))
	case req.SshKey != "" && !sshKeyPattern.MatchString(req.SshKey):
		return nil, invalid("the SSH key isn't one public key in authorized_keys format")
	case req.Disk != "" && !diskPattern.MatchString(req.Disk):
		return nil, invalid("%q isn't a disk: give a device such as /dev/nvme0n1", req.Disk)
	case req.Wipe && req.Disk == "":
		return nil, invalid("wiping is only for a code that names its disk")
	case len(req.MergeIgnition) > MaxMerge:
		return nil, invalid("the Ignition config to merge is larger than 64 KiB")
	case len([]rune(req.Cluster)) > 100 || strings.ContainsAny(req.Cluster, "\n\r"):
		return nil, invalid("the cluster name must be one line of at most 100 characters")
	}
	v, err := semver.NewVersion(req.Version)
	if err != nil || v.Prerelease() != "" {
		return nil, invalid("%q isn't a release version", req.Version)
	}
	// The config must build; the checksum is fetched when a machine asks for it.
	if _, err = flatcar.NodeConfig(flatcar.NodeOptions{
		JoinString: req.JoinString, Version: v.String(), Arch: "amd64", SysextSHA256: strings.Repeat("0", 64),
		SSHKey: req.SshKey, Ingress: req.Ingress, Merge: req.MergeIgnition,
	}); err != nil {
		return nil, invalid("%v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	existing, err := s.kv.List(ctx, CodePrefix, store.KeyspaceListOptions{KeysOnly: true})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the codes: %v", err)
	}
	if len(existing) >= MaxCodes {
		return nil, status.Errorf(codes.ResourceExhausted, "the cluster has %d install codes: delete some first",
			len(existing))
	}
	now := s.now().UTC().Truncate(time.Second)
	r := &record{
		ID: newID(), JoinMachineID: req.JoinMachineId, JoinKeyID: req.JoinKeyId, Name: req.Name, Uses: uses,
		Expires: now.Add(ttl), Created: now, Cluster: req.Cluster, Channel: channel, Version: v.String(),
		SSHKey: req.SshKey, Ingress: req.Ingress, Disk: req.Disk, Wipe: req.Wipe,
		MergesConfig: len(req.MergeIgnition) > 0, JoinString: req.JoinString, Merge: req.MergeIgnition,
	}
	code := NewCode()
	if err = s.put(ctx, codeKey(code), r); err != nil {
		return nil, status.Errorf(codes.Internal, "store the code: %v", err)
	}
	s.log.Info("Created an install code.", "id", r.ID, "join_key", r.JoinKeyID, "uses", uses)
	c := r.proto()
	c.State = StateWaiting
	return &pb.CreateInstallCodeResponse{Code: c, Value: code, Hostname: hostname}, nil
}

func (s *Server) put(ctx context.Context, key string, r *record) error {
	v, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.kv.Put(ctx, key, v)
}

type stored struct {
	key string
	rec *record
}

func (s *Server) all(ctx context.Context) ([]stored, error) {
	recs, err := s.kv.List(ctx, CodePrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]stored, 0, len(recs))
	for _, kv := range recs {
		r := &record{}
		if err := json.Unmarshal(kv.Value, r); err != nil {
			s.log.Warn("Skipping an install code that can't be read.", "key", kv.Key, "err", err)
			continue
		}
		out = append(out, stored{kv.Key, r})
	}
	return out, nil
}

// state works out a code's state from its join key, which is nil when the key is gone. It returns why the code is
// spent, or "" while it can still install machines.
func (s *Server) state(r *record, key *pb.JoinKey, keyKnown bool) (state, spent string) {
	expired := !s.now().Before(r.Expires)
	switch {
	case !keyKnown:
		if expired {
			return StateExpired, StateExpired
		}
		return StateUnknown, r.Spent
	case key == nil:
		if expired {
			return StateExpired, StateExpired
		}
		return StateRevoked, StateRevoked
	case int32(len(key.MachineIds)) >= r.Uses:
		if r.Uses == 1 {
			return StateJoined, StateUsedUp
		}
		return StateUsedUp, StateUsedUp
	case expired:
		return StateExpired, StateExpired
	case len(key.MachineIds) > 0:
		return StateJoined, ""
	case !r.Fetched.IsZero() || r.Report != "":
		return StateInstalling, ""
	}
	return StateWaiting, ""
}

func findKey(keys []*pb.JoinKey, id string) *pb.JoinKey {
	for _, k := range keys {
		if k.Id == id {
			return k
		}
	}
	return nil
}

func (s *Server) ListInstallCodes(ctx context.Context, _ *emptypb.Empty) (*pb.ListInstallCodesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	codesList, err := s.all(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the codes: %v", err)
	}
	type keysOf struct {
		keys []*pb.JoinKey
		ok   bool
	}
	byMachine := map[string]keysOf{}
	out := make([]*pb.InstallCode, 0, len(codesList))
	for _, c := range codesList {
		k, seen := byMachine[c.rec.JoinMachineID]
		if !seen {
			keys, err := s.joinKeys(ctx, c.rec.JoinMachineID)
			if err != nil {
				s.log.Warn("Failed to read the join keys of an install code.", "machine", c.rec.JoinMachineID,
					"err", err)
			}
			k = keysOf{keys, err == nil}
			byMachine[c.rec.JoinMachineID] = k
		}
		key := findKey(k.keys, c.rec.JoinKeyID)
		st, spent := s.state(c.rec, key, k.ok)
		if spent != "" && c.rec.Spent == "" {
			c.rec.spend(spent)
			if err := s.put(ctx, c.key, c.rec); err != nil {
				s.log.Error("Failed to clear a spent install code.", "id", c.rec.ID, "err", err)
			}
		}
		p := c.rec.proto()
		p.State = st
		if key != nil {
			p.MachineIds = key.MachineIds
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *pb.InstallCode) int { return b.Created.AsTime().Compare(a.Created.AsTime()) })
	return &pb.ListInstallCodesResponse{Codes: out}, nil
}

func (s *Server) DeleteInstallCode(ctx context.Context, req *pb.DeleteInstallCodeRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	codesList, err := s.all(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the codes: %v", err)
	}
	for _, c := range codesList {
		if c.rec.ID == req.Id {
			if err := s.kv.Delete(ctx, c.key, store.KeyspaceDeleteOptions{}); err != nil {
				return nil, status.Errorf(codes.Internal, "delete the code: %v", err)
			}
			s.log.Info("Deleted an install code.", "id", req.Id)
			return &emptypb.Empty{}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "no install code %q", req.Id)
}

// Run clears the join strings of expired codes every 10 minutes, until ctx is done.
func (s *Server) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		s.clearExpired(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) clearExpired(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	codesList, err := s.all(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.log.Warn("Failed to list the install codes to clear expired ones.", "err", err)
		}
		return
	}
	for _, c := range codesList {
		if c.rec.Spent == "" && !s.now().Before(c.rec.Expires) {
			c.rec.spend(StateExpired)
			if err := s.put(ctx, c.key, c.rec); err != nil {
				s.log.Warn("Failed to clear an expired install code.", "id", c.rec.ID, "err", err)
			}
		}
	}
}

// sysextSum returns the SHA-256 of a release's sysext image, cached.
func (s *Server) sysextSum(ctx context.Context, version, arch string) (string, error) {
	name := flatcar.SysextName(version, arch)
	if v, ok := s.sums.Load(version + "/" + name); ok {
		return v.(string), nil
	}
	v, err := semver.NewVersion(version)
	if err != nil {
		return "", err
	}
	sum, err := s.checksum(ctx, v, name)
	if err != nil {
		return "", fmt.Errorf("find the checksum of %s: %w", name, err)
	}
	s.sums.Store(version+"/"+name, sum)
	return sum, nil
}
