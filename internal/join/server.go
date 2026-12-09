package join

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type joinRequest struct {
	Key           string           `json:"key"`
	Hostname      string           `json:"hostname"`
	PublicKey     string           `json:"publicKey"` // hex WireGuard public key
	Endpoints     []netip.AddrPort `json:"endpoints"`
	PublicIP      netip.Addr       `json:"publicIP"`
	WireGuardPort uint16           `json:"wireGuardPort,omitempty"`
}

type joinResponse struct {
	Name  string `json:"name,omitempty"`
	Join  []byte `json:"join,omitempty"` // JoinClusterRequest for the node's unpackd
	Error string `json:"error,omitempty"`
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

type server struct {
	dir string
	uc  *daemon
	sem chan struct{}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/join" {
		http.NotFound(w, r)
		return
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		reply(w, http.StatusServiceUnavailable, joinResponse{Error: "busy, try again"})
		return
	}
	var req joinRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		reply(w, http.StatusBadRequest, joinResponse{Error: "invalid request"})
		return
	}
	// Not tied to the connection: a node that disconnects halfway must not
	// leave a registration that was never recorded.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := s.join(ctx, req)
	if err != nil {
		code, msg := http.StatusBadGateway, "cluster is not available, see the join service log"
		var he *httpError
		if errors.As(err, &he) {
			code, msg = he.code, he.msg
		}
		slog.Warn("Join refused.", "remote", r.RemoteAddr, "code", code, "err", err)
		reply(w, code, joinResponse{Error: msg})
		return
	}
	reply(w, http.StatusOK, *resp)
}

func reply(w http.ResponseWriter, code int, v joinResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (r *joinRequest) validate() error {
	key, err := hex.DecodeString(r.PublicKey)
	if err != nil || len(key) != 32 {
		return errors.New("invalid public key")
	}
	r.PublicKey = hex.EncodeToString(key)
	if len(r.Endpoints) == 0 || len(r.Endpoints) > 32 {
		return errors.New("between 1 and 32 endpoints are required")
	}
	for _, ep := range r.Endpoints {
		if !ep.IsValid() || ep.Port() == 0 {
			return errors.New("invalid endpoint")
		}
	}
	return nil
}

// join registers a node. Joins run one at a time because unpackd picks the
// next free subnet without a lock.
func (s *server) join(ctx context.Context, req joinRequest) (resp *joinResponse, err error) {
	err = withKeys(s.dir, func(keys *keyStore, save func() error) error {
		k := keys.find(req.Key)
		if k == nil {
			return &httpError{http.StatusUnauthorized, "unknown join key"}
		}
		if err := req.validate(); err != nil {
			return &httpError{http.StatusBadRequest, err.Error()}
		}
		pub, _ := hex.DecodeString(req.PublicKey)

		// A node that already used this key may ask again, even after expiry:
		// it was registered but may have lost the answer.
		_, known := k.Nodes[req.PublicKey]
		if !known && time.Now().After(k.Expires) {
			return &httpError{http.StatusForbidden, "join key has expired"}
		}
		if !known && len(k.Nodes) >= k.Uses {
			return &httpError{http.StatusForbidden, "join key is already used"}
		}

		machines, err := s.uc.listMachines(ctx)
		if err != nil {
			return err
		}
		var self machine
		names := map[string]bool{}
		for _, m := range machines {
			names[m.name] = true
			if bytes.Equal(m.publicKey, pub) {
				self = m
			}
		}
		if self.id == "" {
			if known {
				return &httpError{http.StatusForbidden, "node was removed from the cluster, use a new join key"}
			}
			name := k.Name
			if name == "" {
				name = freeName(req.Hostname, names)
			}
			if self, err = s.uc.addMachine(ctx, name, req); err != nil {
				var re *rpcError
				if errors.As(err, &re) && (re.code == codeAlreadyExists || re.code == codeInvalidArgument) {
					return &httpError{http.StatusConflict, re.msg}
				}
				return err
			}
			slog.Info("Node registered.", "name", self.name, "id", self.id, "key", k.ID)
		}
		if !known {
			k.Nodes[req.PublicKey] = self.id
			if err := save(); err != nil {
				return err
			}
		}

		// Same order as "uc machine add": snapshot the version after adding.
		_, version, err := s.uc.inspect(ctx)
		if err != nil {
			return err
		}
		if machines, err = s.uc.listMachines(ctx); err != nil {
			return err
		}
		resp = &joinResponse{Name: self.name, Join: joinClusterRequest(self, machines, version, req.WireGuardPort)}
		return nil
	})
	return resp, err
}

var (
	labelRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	idRegex    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	notLabel   = regexp.MustCompile(`[^a-z0-9-]`)
)

func validName(n string) bool {
	return labelRegex.MatchString(n) && !idRegex.MatchString(n) && n != "rr" && n != "nearest"
}

// freeName turns a hostname into an unused machine name.
func freeName(hostname string, taken map[string]bool) string {
	label, _, _ := strings.Cut(strings.ToLower(hostname), ".")
	label = notLabel.ReplaceAllString(label, "-")
	label = strings.Trim(label[:min(len(label), 56)], "-")
	// Flatcar boots as "localhost" when no hostname is set.
	if !validName(label) || label == "localhost" {
		label = "node"
	}
	name := label
	for i := 1; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", label, i)
	}
	return name
}

// certificate loads the service's self-signed certificate, creating it once.
// Nodes trust it by its public key hash, which is part of the join string.
func certificate(dir string) (cert tls.Certificate, pin string, err error) {
	path := filepath.Join(dir, "tls.pem")
	err = withKeys(dir, func(*keyStore, func() error) error {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			if b, err = newCertificate(); err == nil {
				err = writeFile(dir, path, b)
			}
		}
		if err != nil {
			return err
		}
		cert, err = tls.X509KeyPair(b, b)
		return err
	})
	if err != nil {
		return cert, "", err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return cert, "", err
	}
	return cert, certPin(leaf), nil
}

func certPin(c *x509.Certificate) string {
	h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func newCertificate() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unpack-join"},
		NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})...), nil
}

// shutdownTimeout lets a join in progress finish (each takes at most 60s) and stays below systemd's default
// TimeoutStopSec of 90s.
const shutdownTimeout = 75 * time.Second

// serve runs the join service until ctx is canceled, then lets joins in progress finish.
func serve(ctx context.Context, dir, listen, socket string) error {
	cert, _, err := certificate(dir)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           &server{dir: dir, uc: newDaemon(socket), sem: make(chan struct{}, 64)},
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      5 * time.Minute, // joins queue behind each other
		MaxHeaderBytes:    8 << 10,
	}
	slog.Info("Join service started.", "listen", ln.Addr().String())

	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("Stopping join service.")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("stop join service: %w", err)
	}
	slog.Info("Join service stopped.")
	return nil
}
