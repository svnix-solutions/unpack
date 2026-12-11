package join

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

type agentOptions struct {
	joinFile, socket, publicIP string
	wgPort                     uint
	retry, readyTimeout        time.Duration
}

// parseJoin splits "https://HOST:PORT#PIN.KEY".
func parseJoin(s string) (endpoint, pin, key string, err error) {
	base, frag, _ := strings.Cut(strings.TrimSpace(s), "#")
	pin, key, ok := strings.Cut(frag, ".")
	u, uerr := url.Parse(base)
	if uerr != nil || u.Scheme != "https" || u.Host == "" || !ok || len(pin) != 43 || key == "" {
		return "", "", "", errors.New("invalid join string, expected https://HOST:PORT#PIN.KEY")
	}
	return "https://" + u.Host + "/v1/join", pin, key, nil
}

func runAgent(ctx context.Context, o agentOptions) error {
	b, err := os.ReadFile(o.joinFile)
	if err != nil {
		return err
	}
	endpoint, pin, key, err := parseJoin(string(b))
	if err != nil {
		return err
	}
	uc := newDaemon(o.socket)

	// Keep trying: the network, unpackd or the join service may not be up yet. A key the service refuses won't
	// start working, so that ends the agent.
	for {
		err := joinOnce(ctx, uc, endpoint, pin, key, o)
		if err == nil {
			break
		}
		var refused *refusedError
		if errors.As(err, &refused) && refused.needsNewKey() {
			return fmt.Errorf("%w: put a new join string in %s and restart the agent", err, o.joinFile)
		}
		if errors.As(err, &refused) {
			slog.Error("The join service refused the node, will retry.", "err", err, "retry_in", o.retry)
		} else {
			slog.Warn("Not joined yet, will retry.", "err", err, "retry_in", o.retry)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(o.retry):
		}
	}
	if err := os.Remove(o.joinFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete used join file: %w", err)
	}

	slog.Info("Waiting for the first sync with the cluster.")
	deadline := time.Now().Add(o.readyTimeout)
	for {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ms, err := uc.listMachines(rctx)
		cancel()
		if err == nil {
			slog.Info("Node is ready.", "cluster_machines", len(ms))
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node joined but can't sync, check that it can reach another machine on its WireGuard port: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func joinOnce(ctx context.Context, uc *daemon, endpoint, pin, key string, o agentOptions) error {
	lctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	self, _, err := uc.inspect(lctx)
	if err != nil {
		return err
	}
	if self.id != "" {
		slog.Info("Already a cluster member.", "name", self.name)
		return nil
	}
	if err := uc.checkPrerequisites(lctx); err != nil {
		return err
	}
	t, err := uc.token(lctx)
	if err != nil {
		return err
	}
	req := joinRequest{Key: key, Hostname: self.hostname, PublicKey: t.PublicKey,
		Endpoints: t.Endpoints, WireGuardPort: uint16(o.wgPort)}
	if o.wgPort != 0 {
		for i, ep := range req.Endpoints {
			req.Endpoints[i] = netip.AddrPortFrom(ep.Addr(), uint16(o.wgPort))
		}
	}
	switch o.publicIP {
	case "none":
	case "auto":
		req.PublicIP = t.PublicIP
	default:
		if req.PublicIP, err = netip.ParseAddr(o.publicIP); err != nil {
			return err
		}
	}

	resp, err := requestJoin(ctx, endpoint, pin, req)
	if err != nil {
		return err
	}
	jctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := uc.call(jctx, "Machine/JoinCluster", resp.Join); err != nil {
		return err
	}
	slog.Info("Joined the cluster.", "name", resp.Name)
	return nil
}

func requestJoin(ctx context.Context, endpoint, pin string, r joinRequest) (*joinResponse, error) {
	// The normal CA check is replaced by the pin, not removed: the service must
	// hold the private key named in the join string.
	client := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS13,
			InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if subtle.ConstantTimeCompare([]byte(certPin(cs.PeerCertificates[0])), []byte(pin)) != 1 {
					return errors.New("join service certificate doesn't match the join string")
				}
				return nil
			},
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hresp, err := client.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer hresp.Body.Close()
	var resp joinResponse
	if err := json.NewDecoder(io.LimitReader(hresp.Body, maxMessage)).Decode(&resp); err != nil {
		return nil, fmt.Errorf("join service: HTTP %d: %w", hresp.StatusCode, err)
	}
	if hresp.StatusCode != http.StatusOK {
		if hresp.StatusCode >= 400 && hresp.StatusCode < 500 {
			return nil, &refusedError{status: hresp.StatusCode, msg: resp.Error}
		}
		return nil, fmt.Errorf("join service: %s (HTTP %d)", resp.Error, hresp.StatusCode)
	}
	return &resp, nil
}

// refusedError is the join service turning the request down, as opposed to not answering.
type refusedError struct {
	status int
	msg    string
}

func (e *refusedError) Error() string {
	return fmt.Sprintf("join service: %s (HTTP %d)", e.msg, e.status)
}

// needsNewKey reports whether only a new key can help: the key is unknown, revoked, expired or used up, or this
// node was removed. A taken name (409) can be freed, and a bad request may be a passing problem, so those retry.
func (e *refusedError) needsNewKey() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden
}
