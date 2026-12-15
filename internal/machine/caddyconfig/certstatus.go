package caddyconfig

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// LogSource follows a container's logs from its start.
type LogSource func(ctx context.Context, containerID string) (<-chan api.LogEntry, error)

// attempt is the last attempt to obtain or renew a hostname's certificate that Caddy logged.
type attempt struct {
	time       time.Time
	renewal    bool
	inProgress bool
	succeeded  bool
	err        string
	issuer     string
	nextRetry  time.Time
}

// attempts keeps the last attempt per hostname, from one Caddy container's logs.
type attempts struct {
	mu          sync.RWMutex
	containerID string
	byHost      map[string]*attempt
}

func (a *attempts) get(host string) *attempt {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if at, ok := a.byHost[host]; ok {
		c := *at
		return &c
	}
	return nil
}

// caddyLog is the part of a Caddy JSON log line the certificate status uses.
type caddyLog struct {
	TS         float64 `json:"ts"`
	Logger     string  `json:"logger"`
	Msg        string  `json:"msg"`
	Identifier string  `json:"identifier"`
	Issuer     string  `json:"issuer"`
	Error      string  `json:"error"`
	RetryingIn float64 `json:"retrying_in"`
}

// jobErrorName finds the hostname in the error of a retried job, such as "[example.com] Obtain: ...".
var jobErrorName = regexp.MustCompile(`^\[([^\]]+)\] (Obtain|Renew)`)

// observe updates the attempts from one log line. Lines that aren't about certificates are ignored.
func (a *attempts) observe(line []byte) {
	var l caddyLog
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &l) != nil {
		return
	}
	if !strings.HasPrefix(l.Logger, "tls") {
		return
	}
	at := time.Unix(0, int64(l.TS*float64(time.Second))).UTC()
	if l.TS == 0 {
		at = time.Now().UTC()
	}
	host := l.Identifier
	renewal := strings.HasSuffix(l.Logger, ".renew")
	switch l.Msg {
	case "will retry", "final attempt; giving up":
		m := jobErrorName.FindStringSubmatch(l.Error)
		if m == nil {
			return
		}
		host, renewal = m[1], m[2] == "Renew"
	}
	if host == "" {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.byHost[host]
	if cur == nil {
		cur = &attempt{}
		a.byHost[host] = cur
	}
	switch l.Msg {
	case "obtaining certificate", "renewing certificate":
		*cur = attempt{time: at, renewal: l.Msg == "renewing certificate", inProgress: true, err: cur.err,
			issuer: cur.issuer}
	case "could not get certificate from issuer":
		cur.time, cur.renewal, cur.inProgress, cur.succeeded = at, renewal, true, false
		cur.err, cur.issuer = l.Error, l.Issuer
	case "will retry":
		cur.time, cur.renewal, cur.inProgress, cur.succeeded = at, renewal, false, false
		if cur.err == "" {
			cur.err = l.Error
		}
		if l.RetryingIn > 0 && !math.IsInf(l.RetryingIn, 0) {
			// Caddy logs durations in seconds.
			cur.nextRetry = at.Add(time.Duration(l.RetryingIn * float64(time.Second)))
		}
	case "final attempt; giving up":
		cur.time, cur.renewal, cur.inProgress, cur.succeeded = at, renewal, false, false
		if cur.err == "" {
			cur.err = l.Error
		}
		cur.nextRetry = time.Time{}
	case "certificate obtained successfully", "certificate renewed successfully":
		*cur = attempt{time: at, renewal: l.Msg == "certificate renewed successfully", succeeded: true,
			issuer: l.Issuer}
	default:
		if cur.time.IsZero() {
			delete(a.byHost, host)
		}
	}
}

// followCaddyLogs keeps the attempts up to date from the logs of the local Caddy container with containerID, from
// the container's start, until ctx is done or the logs end.
func (s *Service) followCaddyLogs(ctx context.Context, containerID string) {
	if s.logs == nil {
		return
	}
	entries, err := s.logs(ctx, containerID)
	if err != nil {
		slog.Warn("Failed to follow Caddy's logs for certificate status.", "container", containerID, "err", err)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-entries:
			if !ok {
				return
			}
			if e.Err != nil {
				if !errors.Is(e.Err, context.Canceled) {
					slog.Warn("Caddy's logs ended, certificate status may be incomplete.", "err", e.Err)
				}
				return
			}
			s.attempts.observe(e.Message)
		}
	}
}

// WatchCaddyContainer starts following the logs of the local Caddy container when it changes. The controller calls it
// on every reconciliation, with an empty ID when Caddy doesn't run here.
func (s *Service) WatchCaddyContainer(ctx context.Context, containerID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.caddyContainer = containerID
	s.mu.Unlock()
	s.attempts.mu.Lock()
	defer s.attempts.mu.Unlock()
	if s.attempts.containerID == containerID {
		return
	}
	if s.stopLogs != nil {
		s.stopLogs()
		s.stopLogs = nil
	}
	s.attempts.containerID = containerID
	s.attempts.byHost = map[string]*attempt{}
	if containerID == "" {
		return
	}
	logCtx, cancel := context.WithCancel(ctx)
	s.stopLogs = cancel
	go func() {
		s.followCaddyLogs(logCtx, containerID)
		// If the logs ended without the container changing, follow them again on the next reconciliation. Lines are
		// read from the start again, so nothing is counted twice.
		s.attempts.mu.Lock()
		if s.attempts.containerID == containerID && logCtx.Err() == nil {
			s.attempts.containerID = ""
		}
		s.attempts.mu.Unlock()
	}()
}

// httpsHostnames returns the hostnames that a loaded Caddy JSON config serves over HTTPS, sorted: the hosts that the
// routes of servers not listening only on port 80 match.
func httpsHostnames(config []byte) ([]string, error) {
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string `json:"listen"`
					Routes []route  `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return nil, fmt.Errorf("decode Caddy config: %w", err)
	}
	seen := map[string]bool{}
	for _, srv := range cfg.Apps.HTTP.Servers {
		if httpOnly(srv.Listen) {
			continue
		}
		collectHosts(srv.Routes, seen)
	}
	hosts := make([]string, 0, len(seen))
	for h := range seen {
		if net.ParseIP(h) == nil && !strings.ContainsAny(h, "{}") && h != "localhost" {
			hosts = append(hosts, h)
		}
	}
	slices.Sort(hosts)
	return hosts, nil
}

type route struct {
	Match []struct {
		Host []string `json:"host"`
	} `json:"match"`
	Handle []struct {
		Handler string  `json:"handler"`
		Routes  []route `json:"routes"`
	} `json:"handle"`
}

func collectHosts(routes []route, seen map[string]bool) {
	for _, r := range routes {
		for _, m := range r.Match {
			for _, h := range m.Host {
				seen[strings.ToLower(h)] = true
			}
		}
		for _, h := range r.Handle {
			if h.Handler == "subroute" {
				collectHosts(h.Routes, seen)
			}
		}
	}
}

func httpOnly(listen []string) bool {
	if len(listen) == 0 {
		return false
	}
	for _, l := range listen {
		if !strings.HasSuffix(l, ":80") {
			return false
		}
	}
	return true
}

// servedCertificate makes a TLS handshake with Caddy at addr for host and returns the certificate it serves.
func servedCertificate(ctx context.Context, addr, host string) (*pb.ServedCertificate, error) {
	name := host
	if strings.HasPrefix(name, "*.") {
		// Any name under a wildcard gets its certificate.
		name = "unpack-check" + name[1:]
	}
	d := tls.Dialer{Config: &tls.Config{ServerName: name, InsecureSkipVerify: true}}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("no certificate")
	}
	leaf := certs[0]
	sum := sha256.Sum256(leaf.Raw)
	issuer := issuerName(leaf)
	return &pb.ServedCertificate{
		Subject:   leaf.Subject.CommonName,
		Names:     leaf.DNSNames,
		Issuer:    issuer,
		NotBefore: timestamppb.New(leaf.NotBefore),
		NotAfter:  timestamppb.New(leaf.NotAfter),
		Sha256:    hex.EncodeToString(sum[:]),
	}, nil
}

// CertificateStatus reports the hostnames the local Caddy serves over HTTPS, with the certificate it serves for each
// and its last attempt to obtain or renew one. unavailable says why there's nothing to report.
func (s *Service) CertificateStatus(ctx context.Context) (hosts []*pb.HostnameCertificate, unavailable string) {
	if s.admin == nil || !s.admin.IsAvailable() {
		return nil, "Caddy isn't running on this machine"
	}
	config, err := s.admin.Config(ctx)
	if err != nil {
		return nil, fmt.Sprintf("read Caddy's config: %v", err)
	}
	names, err := httpsHostnames(config)
	if err != nil {
		return nil, err.Error()
	}

	out := make([]*pb.HostnameCertificate, len(names))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, name := range names {
		out[i] = &pb.HostnameCertificate{Hostname: name}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			served, err := servedCertificate(ctx, s.httpsAddr, name)
			if err != nil {
				out[i].ServeError = err.Error()
			} else {
				out[i].Served = served
			}
		}()
		if at := s.attempts.get(name); at != nil {
			out[i].LastAttempt = attemptProto(at)
		}
	}
	wg.Wait()
	return out, ""
}

func attemptProto(at *attempt) *pb.CertificateAttempt {
	p := &pb.CertificateAttempt{
		Time:       timestamppb.New(at.time),
		Renewal:    at.renewal,
		InProgress: at.inProgress,
		Succeeded:  at.succeeded,
		Error:      at.err,
		Issuer:     at.issuer,
	}
	if !at.nextRetry.IsZero() {
		p.NextRetry = timestamppb.New(at.nextRetry)
	}
	return p
}

// issuerName names a certificate's issuer: its organization and common name, as "Org (CN)", or whichever it has.
func issuerName(c *x509.Certificate) string {
	issuer := c.Issuer.CommonName
	if len(c.Issuer.Organization) > 0 {
		if issuer == "" {
			issuer = c.Issuer.Organization[0]
		} else {
			issuer = c.Issuer.Organization[0] + " (" + issuer + ")"
		}
	}
	return issuer
}
