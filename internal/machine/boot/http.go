package boot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/flatcar"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

const (
	// PathPrefix starts the boot files' paths on the hook hostname.
	PathPrefix = "/boot/"
	// MaxWrongCodes is how many wrong codes an address may send in WrongCodeWindow.
	MaxWrongCodes   = 10
	WrongCodeWindow = time.Hour
	// maxLimited caps the addresses the limiter remembers.
	maxLimited = 10000
)

// limiter counts the wrong codes each address sends.
type limiter struct {
	mu    sync.Mutex
	wrong map[string][]time.Time
}

func newLimiter() *limiter { return &limiter{wrong: map[string][]time.Time{}} }

func recent(ts []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(ts, func(t time.Time) bool { return now.Sub(t) >= WrongCodeWindow })
}

// limited reports whether addr has sent MaxWrongCodes wrong codes in the last WrongCodeWindow.
func (l *limiter) limited(addr string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := recent(l.wrong[addr], now)
	if len(ts) == 0 {
		delete(l.wrong, addr)
		return false
	}
	l.wrong[addr] = ts
	return len(ts) >= MaxWrongCodes
}

func (l *limiter) add(addr string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.wrong) >= maxLimited {
		for a, ts := range l.wrong {
			if len(recent(ts, now)) == 0 {
				delete(l.wrong, a)
			}
		}
	}
	l.wrong[addr] = append(recent(l.wrong[addr], now), now)
}

// clientAddr is the address Caddy passed the request from: the last X-Forwarded-For entry, which Caddy sets.
func clientAddr(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		parts := strings.Split(xff[len(xff)-1], ",")
		if a := strings.TrimSpace(parts[len(parts)-1]); a != "" {
			return a
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func reply(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, msg+"\n")
}

// ServeHTTP serves the boot files under PathPrefix.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimPrefix(r.URL.Path, PathPrefix) {
	case "ipxe":
		s.serveIPXE(w, r)
	case "installer.ign":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			reply(w, http.StatusMethodNotAllowed, "use GET")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(flatcar.InstallerConfig())
	case "config":
		s.serveConfig(w, r)
	case "report":
		s.serveReport(w, r)
	default:
		reply(w, http.StatusNotFound, "not found")
	}
}

// lookup finds the code in the request, counting wrong ones. It writes the answer and returns nil when there's none.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (string, *record) {
	addr, now := clientAddr(r), s.now()
	if s.limiter.limited(addr, now) {
		reply(w, http.StatusTooManyRequests, "too many wrong codes from this address: try again in an hour")
		return "", nil
	}
	code := Normalize(r.URL.Query().Get("code"))
	if code == "" {
		s.limiter.add(addr, now)
		reply(w, http.StatusNotFound, "unknown code")
		return "", nil
	}
	rec, err := s.kv.Get(r.Context(), codeKey(code))
	if errors.Is(err, store.ErrKeyNotFound) {
		s.limiter.add(addr, now)
		s.log.Info("Refused an unknown install code.", "from", addr)
		reply(w, http.StatusNotFound, "unknown code")
		return "", nil
	} else if err != nil {
		s.log.Error("Failed to read an install code.", "err", err)
		reply(w, http.StatusServiceUnavailable, "can't check the code now: try again later")
		return "", nil
	}
	c := &record{}
	if err = json.Unmarshal(rec.Value, c); err != nil {
		s.log.Error("Failed to read an install code.", "err", err)
		reply(w, http.StatusServiceUnavailable, "can't read the code")
		return "", nil
	}
	return code, c
}

func (s *Server) bootURL(ctx context.Context) (string, error) {
	h, err := s.hostname(ctx)
	if err != nil || h == "" {
		return "", errors.New("no hook hostname")
	}
	return "https://" + h, nil
}

func (s *Server) serveIPXE(w http.ResponseWriter, r *http.Request) {
	base, err := s.bootURL(r.Context())
	if err != nil {
		reply(w, http.StatusServiceUnavailable, "the cluster has no hook hostname")
		return
	}
	code := ""
	if r.URL.Query().Has("code") {
		var c *record
		if code, c = s.lookup(w, r); c == nil {
			return
		}
		if c.Spent != "" || !s.now().Before(c.Expires) {
			reply(w, http.StatusGone, "this code has expired or is used up: make a new one")
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, flatcar.IPXEScript(base, code))
}

func (s *Server) serveConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		reply(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	arch := r.URL.Query().Get("arch")
	if arch != "amd64" && arch != "arm64" {
		reply(w, http.StatusBadRequest, "arch must be amd64 or arm64")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	code, c := s.lookup(w, r)
	if c == nil {
		return
	}
	ctx, key := r.Context(), codeKey(code)
	addr := clientAddr(r)
	if c.Spent == "" {
		keys, err := s.joinKeys(ctx, c.JoinMachineID)
		if err != nil {
			s.log.Error("Failed to read the join key of an install code.", "id", c.ID, "err", err)
			reply(w, http.StatusServiceUnavailable, "can't check the code's join key now: try again later")
			return
		}
		if _, spent := s.state(c, findKey(keys, c.JoinKeyID), true); spent != "" {
			c.spend(spent)
			if err = s.put(ctx, key, c); err != nil {
				s.log.Error("Failed to clear a spent install code.", "id", c.ID, "err", err)
			}
		}
	}
	switch c.Spent {
	case "":
	case StateRevoked:
		reply(w, http.StatusNotFound, "this code was revoked")
		return
	default:
		reply(w, http.StatusGone, "this code has expired or is used up: make a new one")
		return
	}

	sum, err := s.sysextSum(ctx, c.Version, arch)
	if err != nil {
		s.log.Error("Failed to find unpackd's sysext image.", "version", c.Version, "arch", arch, "err", err)
		reply(w, http.StatusServiceUnavailable, "can't find unpackd "+c.Version+" for "+arch+": "+err.Error())
		return
	}
	cfg, err := flatcar.NodeConfig(flatcar.NodeOptions{
		JoinString: c.JoinString, Version: c.Version, Arch: arch, ReleaseURL: s.releaseURL, SysextSHA256: sum,
		SSHKey: c.SSHKey, Ingress: c.Ingress, Merge: c.Merge,
	})
	if err != nil {
		reply(w, http.StatusInternalServerError, err.Error())
		return
	}
	c.Fetched, c.FetchedFrom = s.now().UTC().Truncate(time.Second), addr
	if err = s.put(ctx, key, c); err != nil {
		s.log.Warn("Failed to record an install code's fetch.", "id", c.ID, "err", err)
	}
	s.log.Info("Served an install config.", "id", c.ID, "from", addr, "arch", arch)

	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Unpack-Cluster", c.Cluster)
	h.Set("X-Unpack-Name", c.Name)
	h.Set("X-Unpack-Channel", c.Channel)
	h.Set("X-Unpack-Disk", c.Disk)
	h.Set("X-Unpack-Wipe", strconv.FormatBool(c.Wipe))
	_, _ = w.Write(cfg)
}

var reports = []string{"installing", "installed", "failed"}

func (s *Server) serveReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		reply(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	if err := r.ParseForm(); err != nil {
		reply(w, http.StatusBadRequest, "can't read the form")
		return
	}
	state, msg := r.PostForm.Get("state"), r.PostForm.Get("message")
	if !slices.Contains(reports, state) {
		reply(w, http.StatusBadRequest, "state must be installing, installed or failed")
		return
	}
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300])
	}
	msg = strings.Map(func(c rune) rune {
		if c < ' ' {
			return ' '
		}
		return c
	}, msg)
	s.mu.Lock()
	defer s.mu.Unlock()
	code, c := s.lookup(w, r)
	if c == nil {
		return
	}
	c.Report, c.ReportMessage, c.Reported = state, msg, s.now().UTC().Truncate(time.Second)
	if err := s.put(r.Context(), codeKey(code), c); err != nil {
		reply(w, http.StatusServiceUnavailable, "can't keep the report now")
		return
	}
	s.log.Info("An installer reported.", "id", c.ID, "state", state, "message", msg)
	w.WriteHeader(http.StatusNoContent)
}
