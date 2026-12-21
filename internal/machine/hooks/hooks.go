// Package hooks receives webhooks, such as a git host's push events, for a client the internet can't reach. Caddy
// serves them on the hostname set for the cluster and passes them to the machine's receiver, which checks each one
// against its hook's cluster secret and keeps it in the cluster store until a client lists and deletes it.
package hooks

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/secrets"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Namespace is the cluster store keyspace of the hook settings and the kept deliveries.
	Namespace = "hooks"
	// SettingsKey holds the settings.
	SettingsKey = "settings"
	// DeliveryPrefix starts the keys of the kept deliveries: d/<hook>/<id>. Their values are sealed.
	DeliveryPrefix = "d/"
	// SecretPrefix starts the name of a hook's cluster secret: hook/<hook>.
	SecretPrefix = "hook/"
	// Port is the receiver's port on the machine's address, which Caddy passes the requests to.
	Port = 51080
	// MaxBody is the largest request body kept.
	MaxBody = 1 << 20
	// MaxWaiting is the most deliveries kept for one hook. Further ones are refused until the client collects them.
	MaxWaiting = 100
)

// namePattern leaves room for the secret's prefix within a secret name's 128 characters.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,122}$`)

// hostnamePattern is a DNS name with at least two labels.
var hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Reserved names a hook can't have, because their paths serve something else: boot serves Flatcar installs.
var Reserved = []string{"boot"}

// ValidName reports whether name can name a hook.
func ValidName(name string) bool {
	return namePattern.MatchString(name) && !slices.Contains(Reserved, name)
}

// Keyspace is the part of the cluster store keyspace the hooks use. Delivery values must be sealed by it.
type Keyspace interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// SecretValue returns a cluster secret's value, and an error wrapping secrets.ErrNotFound when there's none.
type SecretValue func(ctx context.Context, name string) ([]byte, string, error)

// Server serves the Hooks API and receives the webhooks.
type Server struct {
	pb.UnimplementedHooksServer
	kv     Keyspace
	secret SecretValue
	now    func() time.Time
	log    *slog.Logger
	// mu makes counting a hook's deliveries and keeping one a single step on this machine.
	mu sync.Mutex
}

// NewServer returns a server that keeps its settings and deliveries in kv.
func NewServer(kv Keyspace, secret SecretValue) *Server {
	return &Server{kv: kv, secret: secret, now: time.Now, log: slog.With("component", "hooks")}
}

type settings struct {
	Hostname string `json:"hostname"`
}

// Hostname returns the hostname the hooks are served on, or "" when none is set.
func Hostname(ctx context.Context, kv interface {
	Get(ctx context.Context, key string) (store.Record, error)
},
) (string, error) {
	r, err := kv.Get(ctx, SettingsKey)
	if errors.Is(err, store.ErrKeyNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var s settings
	if err = json.Unmarshal(r.Value, &s); err != nil {
		return "", fmt.Errorf("read the hook settings: %w", err)
	}
	return s.Hostname, nil
}

func (s *Server) GetHookSettings(ctx context.Context, _ *emptypb.Empty) (*pb.HookSettings, error) {
	h, err := Hostname(ctx, s.kv)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.HookSettings{Hostname: h}, nil
}

func (s *Server) SetHookSettings(ctx context.Context, req *pb.HookSettings) (*pb.HookSettings, error) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(req.Hostname)), ".")
	if h != "" {
		if _, err := netip.ParseAddr(h); err == nil || len(h) > 253 || !hostnamePattern.MatchString(h) {
			return nil, status.Errorf(codes.InvalidArgument,
				"%q isn't a hostname: give a DNS name that points at the cluster's machines, such as hooks.example.com",
				req.Hostname)
		}
	}
	v, _ := json.Marshal(settings{Hostname: h})
	if err := s.kv.Put(ctx, SettingsKey, v); err != nil {
		return nil, status.Errorf(codes.Internal, "store the hook settings: %v", err)
	}
	return &pb.HookSettings{Hostname: h}, nil
}

func (s *Server) list(ctx context.Context, hook string) ([]*pb.HookDelivery, error) {
	prefix := DeliveryPrefix
	if hook != "" {
		prefix += hook + "/"
	}
	recs, err := s.kv.List(ctx, prefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]*pb.HookDelivery, 0, len(recs))
	for _, r := range recs {
		d := &pb.HookDelivery{}
		if err := proto.Unmarshal(r.Value, d); err != nil {
			s.log.Warn("Skipping a delivery that can't be read.", "key", r.Key, "err", err)
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *pb.HookDelivery) int { return strings.Compare(a.Id, b.Id) })
	return out, nil
}

func (s *Server) ListHookDeliveries(ctx context.Context, req *pb.ListHookDeliveriesRequest) (
	*pb.ListHookDeliveriesResponse, error,
) {
	if req.Hook != "" && !ValidName(req.Hook) {
		return nil, status.Errorf(codes.InvalidArgument, "%q isn't a hook name", req.Hook)
	}
	ds, err := s.list(ctx, req.Hook)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the deliveries: %v", err)
	}
	return &pb.ListHookDeliveriesResponse{Deliveries: ds}, nil
}

func (s *Server) DeleteHookDeliveries(ctx context.Context, req *pb.DeleteHookDeliveriesRequest) (*emptypb.Empty, error) {
	if len(req.Ids) == 0 {
		return &emptypb.Empty{}, nil
	}
	recs, err := s.kv.List(ctx, DeliveryPrefix, store.KeyspaceListOptions{KeysOnly: true})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list the deliveries: %v", err)
	}
	for _, r := range recs {
		if slices.Contains(req.Ids, r.Key[strings.LastIndex(r.Key, "/")+1:]) {
			if err := s.kv.Delete(ctx, r.Key, store.KeyspaceDeleteOptions{}); err != nil {
				return nil, status.Errorf(codes.Internal, "delete %s: %v", r.Key, err)
			}
		}
	}
	return &emptypb.Empty{}, nil
}

// ServeHTTP receives a delivery: POST /<hook>.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, msg string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, msg+"\n")
	}
	hook := strings.TrimPrefix(r.URL.Path, "/")
	if !ValidName(hook) {
		reply(http.StatusNotFound, "no such hook")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		reply(http.StatusMethodNotAllowed, "send deliveries with POST")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			reply(http.StatusRequestEntityTooLarge, "the body is larger than 1 MiB")
			return
		}
		reply(http.StatusBadRequest, "can't read the body")
		return
	}
	ctx := r.Context()
	secret, _, err := s.secret(ctx, SecretPrefix+hook)
	if errors.Is(err, secrets.ErrNotFound) {
		reply(http.StatusNotFound, "no such hook")
		return
	} else if err != nil {
		s.log.Error("Failed to read a hook's secret.", "hook", hook, "err", err)
		reply(http.StatusServiceUnavailable, "can't check the delivery now: try again later")
		return
	}

	var source string
	switch sig, token := r.Header.Get("X-Hub-Signature-256"), r.Header.Get("X-Gitlab-Token"); {
	case sig != "":
		source = "github"
		mac := hmac.New(sha256.New, secret)
		mac.Write(body)
		got, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256="))
		if err != nil || !strings.HasPrefix(sig, "sha256=") || !hmac.Equal(got, mac.Sum(nil)) {
			reply(http.StatusUnauthorized, "the signature doesn't match the hook's secret")
			return
		}
	case token != "":
		source = "gitlab"
		if subtle.ConstantTimeCompare([]byte(token), secret) != 1 {
			reply(http.StatusUnauthorized, "the token doesn't match the hook's secret")
			return
		}
	default:
		reply(http.StatusUnauthorized, "the delivery isn't signed: set the hook's secret at the sender")
		return
	}

	now := s.now().UTC()
	d := &pb.HookDelivery{
		Id:         newID(now),
		Hook:       hook,
		ReceivedAt: timestamppb.New(now),
		Source:     source,
		Event:      firstHeader(r.Header, "X-GitHub-Event", "X-Gitea-Event", "X-Gitlab-Event"),
		DeliveryId: firstHeader(r.Header, "X-GitHub-Delivery", "X-Gitea-Delivery", "X-Gitlab-Event-UUID"),
		Body:       body,
	}
	v, err := proto.Marshal(d)
	if err != nil {
		reply(http.StatusInternalServerError, "can't keep the delivery")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	waiting, err := s.kv.List(ctx, DeliveryPrefix+hook+"/", store.KeyspaceListOptions{KeysOnly: true})
	if err != nil {
		s.log.Error("Failed to count a hook's deliveries.", "hook", hook, "err", err)
		reply(http.StatusServiceUnavailable, "can't keep the delivery now: try again later")
		return
	}
	if len(waiting) >= MaxWaiting {
		reply(http.StatusServiceUnavailable, fmt.Sprintf(
			"%d deliveries are waiting for this hook to be collected: try again later", len(waiting)))
		return
	}
	if err = s.kv.Put(ctx, DeliveryPrefix+hook+"/"+d.Id, v); err != nil {
		s.log.Error("Failed to keep a delivery.", "hook", hook, "err", err)
		reply(http.StatusServiceUnavailable, "can't keep the delivery now: try again later")
		return
	}
	s.log.Info("Kept a delivery.", "hook", hook, "id", d.Id, "event", d.Event, "source", source)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"id": d.Id})
}

// newID orders deliveries by when they were received; the random part keeps IDs from two machines apart.
func newID(t time.Time) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%019d-%s", t.UnixNano(), hex.EncodeToString(b))
}

func firstHeader(h http.Header, names ...string) string {
	for _, n := range names {
		if v := h.Get(n); v != "" {
			return v
		}
	}
	return ""
}

// Receiver serves the deliveries on the machine's address, for Caddy to pass them to.
type Receiver struct {
	server *http.Server
	addr   netip.Addr
	log    *slog.Logger
}

// NewReceiver returns a receiver for s on addr's Port. Requests under prefix go to other instead, when it's set.
func NewReceiver(s *Server, addr netip.Addr, prefix string, other http.Handler) *Receiver {
	var h http.Handler = s
	if other != nil {
		mux := http.NewServeMux()
		mux.Handle("/", s)
		mux.Handle(prefix, other)
		h = mux
	}
	return &Receiver{
		server: &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
			WriteTimeout: 30 * time.Second},
		addr: addr,
		log:  s.log,
	}
}

// Addr is the address Caddy passes the deliveries to.
func (r *Receiver) Addr() string { return net.JoinHostPort(r.addr.String(), strconv.Itoa(Port)) }

// Run serves until ctx is done.
func (r *Receiver) Run(ctx context.Context) error {
	l, err := net.Listen("tcp", r.Addr())
	if err != nil {
		return fmt.Errorf("listen hook receiver: %w", err)
	}
	errCh := make(chan error, 1)
	go func() {
		if err := r.server.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("hook receiver failed: %w", err)
		}
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		r.log.Info("Stopping hook receiver.")
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return r.server.Shutdown(stopCtx)
	}
}
