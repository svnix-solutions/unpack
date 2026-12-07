package join

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const (
	defaultSocket = "/run/unpack/api/uncloud.sock"
	// unpackd rejects clients that don't send a version. This is the Uncloud
	// version whose API this code was written against.
	apiVersion       = "0.22.0"
	minDaemonVersion = "0.20.0"
	maxMessage       = 16 << 20

	codeInvalidArgument = 3
	codeAlreadyExists   = 6
)

type rpcError struct {
	code int
	msg  string
}

func (e *rpcError) Error() string { return fmt.Sprintf("unpackd: %s (code %d)", e.msg, e.code) }

// daemon calls the local unpackd: plain gRPC over its Unix socket.
type daemon struct{ http *http.Client }

func newDaemon(socket string) *daemon {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &daemon{&http.Client{Transport: &http.Transport{
		Protocols: &p,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}}
}

func (u *daemon) call(ctx context.Context, method string, req []byte) ([]byte, error) {
	frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(req)))
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/api."+method,
		bytes.NewReader(append(frame, req...)))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/grpc")
	hreq.Header.Set("TE", "trailers")
	hreq.Header.Set("uncloud-client-version", apiVersion)
	hreq.Header.Set("uncloud-min-server-version", minDaemonVersion)

	resp, err := u.http.Do(hreq)
	if err != nil {
		return nil, fmt.Errorf("call unpackd %s: %w", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMessage+1))
	if err != nil {
		return nil, fmt.Errorf("read unpackd %s response: %w", method, err)
	}
	if len(body) > maxMessage {
		return nil, fmt.Errorf("unpackd %s response is too large", method)
	}

	// Errors may arrive as headers only, without a body or trailers.
	status, msg := resp.Trailer.Get("grpc-status"), resp.Trailer.Get("grpc-message")
	if status == "" {
		status, msg = resp.Header.Get("grpc-status"), resp.Header.Get("grpc-message")
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return nil, fmt.Errorf("unpackd %s: no gRPC status (HTTP %d)", method, resp.StatusCode)
	}
	if code != 0 {
		if m, err := url.PathUnescape(msg); err == nil {
			msg = m
		}
		return nil, &rpcError{code, msg}
	}
	if len(body) < 5 || body[0] != 0 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
		return nil, fmt.Errorf("unpackd %s: malformed gRPC response", method)
	}
	return body[5:], nil
}

type machine struct {
	id, name, hostname string
	publicKey          []byte
	raw                []byte // MachineInfo
}

func parseMachine(raw []byte) (machine, error) {
	fs, err := parse(raw)
	if err != nil {
		return machine{}, err
	}
	network, err := parse(get(fs, 3))
	if err != nil {
		return machine{}, err
	}
	return machine{
		id: string(get(fs, 1)), name: string(get(fs, 2)), hostname: string(get(fs, 5)),
		publicKey: get(network, 4), raw: raw,
	}, nil
}

// inspect returns this machine and its raw store version map entries.
func (u *daemon) inspect(ctx context.Context) (m machine, storeVersion [][]byte, err error) {
	b, err := u.call(ctx, "Machine/InspectMachine", nil)
	if err != nil {
		return m, nil, err
	}
	resp, err := parse(b)
	if err != nil {
		return m, nil, err
	}
	details, err := parse(get(resp, 1))
	if err != nil {
		return m, nil, err
	}
	for _, f := range details {
		if f.num == 5 {
			storeVersion = append(storeVersion, f.bytes)
		}
	}
	m, err = parseMachine(get(details, 2))
	return m, storeVersion, err
}

func (u *daemon) checkPrerequisites(ctx context.Context) error {
	b, err := u.call(ctx, "Machine/CheckPrerequisites", nil)
	if err != nil {
		return err
	}
	fs, err := parse(b)
	if err != nil {
		return err
	}
	for _, f := range fs {
		if f.num == 1 && f.value == 1 {
			return nil
		}
	}
	return errors.New(string(get(fs, 2)))
}

// nodeToken is what unpackd reports about a machine that hasn't joined yet.
type nodeToken struct {
	PublicKey string // hex
	PublicIP  netip.Addr
	Endpoints []netip.AddrPort
}

func (u *daemon) token(ctx context.Context) (t nodeToken, err error) {
	b, err := u.call(ctx, "Machine/Token", nil)
	if err != nil {
		return t, err
	}
	fs, err := parse(b)
	if err != nil {
		return t, err
	}
	enc, ok := strings.CutPrefix(string(get(fs, 1)), "mtkn:")
	if !ok {
		return t, errors.New("unexpected machine token format")
	}
	js, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return t, fmt.Errorf("decode machine token: %w", err)
	}
	return t, json.Unmarshal(js, &t)
}

func (u *daemon) listMachines(ctx context.Context) ([]machine, error) {
	b, err := u.call(ctx, "Cluster/ListMachines", nil)
	if err != nil {
		return nil, err
	}
	resp, err := parse(b)
	if err != nil {
		return nil, err
	}
	var out []machine
	for _, f := range resp {
		if f.num != 1 {
			continue
		}
		member, err := parse(f.bytes)
		if err != nil {
			return nil, err
		}
		m, err := parseMachine(get(member, 1))
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func ipMessage(a netip.Addr) []byte {
	b, _ := a.MarshalBinary()
	return putBytes(nil, 1, b)
}

func (u *daemon) addMachine(ctx context.Context, name string, r joinRequest) (machine, error) {
	key, err := hex.DecodeString(r.PublicKey)
	if err != nil {
		return machine{}, err
	}
	var network []byte
	for _, ep := range r.Endpoints {
		network = putBytes(network, 3, putUint(putBytes(nil, 1, ipMessage(ep.Addr())), 2, uint64(ep.Port())))
	}
	network = putBytes(network, 4, key)
	req := putBytes(putBytes(nil, 1, []byte(name)), 2, network)
	if r.PublicIP.IsValid() {
		req = putBytes(req, 3, ipMessage(r.PublicIP))
	}
	b, err := u.call(ctx, "Cluster/AddMachine", req)
	if err != nil {
		return machine{}, err
	}
	fs, err := parse(b)
	if err != nil {
		return machine{}, err
	}
	return parseMachine(get(fs, 1))
}

// joinClusterRequest builds the message that the new node hands to its own unpackd.
func joinClusterRequest(self machine, others []machine, storeVersion [][]byte, wgPort uint16) []byte {
	b := putBytes(nil, 1, self.raw)
	for _, m := range others {
		if m.id != self.id {
			b = putBytes(b, 3, m.raw)
		}
	}
	b = putUint(b, 5, uint64(wgPort))
	for _, e := range storeVersion {
		b = putBytes(b, 6, e)
	}
	return b
}
