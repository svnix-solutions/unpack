package network

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var (
	epPrivate = netip.MustParseAddrPort("192.168.200.2:51820")
	epPublic  = netip.MustParseAddrPort("203.0.113.7:51820")
	epShared  = netip.MustParseAddrPort("10.0.2.15:51820")
)

func noneLocal(netip.Addr) bool { return false }

func localIs(addrs ...netip.AddrPort) func(netip.Addr) bool {
	return func(a netip.Addr) bool {
		for _, ap := range addrs {
			if ap.Addr() == a {
				return true
			}
		}
		return false
	}
}

func ptr(ap netip.AddrPort) *netip.AddrPort { return &ap }

// A reconfiguration with an unchanged endpoint, such as when another machine joins the cluster, must not make
// a working peer look newly configured: it would be marked down 15s later and rotated away from its endpoint.
func TestUpdateConfigKeepsStatusForSameEndpoint(t *testing.T) {
	all := []netip.AddrPort{epShared, epPrivate, epPublic}
	p := newPeer(PeerConfig{Endpoint: ptr(epPrivate), AllEndpoints: all}, nil)
	p.lastEndpointChangeTime = time.Now().Add(-20 * time.Second)
	p.lastHandshakeTime = time.Now().Add(-19 * time.Second)
	p.calculateStatus()
	assert.Equal(t, PeerStatusUp, p.status)
	changed := p.lastEndpointChangeTime

	// A new config with an equal endpoint value in a different variable.
	p.updateConfig(PeerConfig{Endpoint: ptr(epPrivate), AllEndpoints: append([]netip.AddrPort(nil), all...)})
	assert.Equal(t, changed, p.lastEndpointChangeTime)
	p.calculateStatus()
	assert.Equal(t, PeerStatusUp, p.status)

	// Past the connection timeout, still no new handshake: the peer must stay up and keep its endpoint.
	p.lastEndpointChangeTime = time.Now().Add(-40 * time.Second)
	p.lastHandshakeTime = time.Now().Add(-39 * time.Second)
	p.calculateStatus()
	assert.Equal(t, PeerStatusUp, p.status)
	_, rotate := p.shouldChangeEndpoint(noneLocal)
	assert.False(t, rotate)
}

func TestUpdateConfigResetsStatusForNewEndpoint(t *testing.T) {
	p := newPeer(PeerConfig{Endpoint: ptr(epPrivate)}, nil)
	p.status = PeerStatusUp
	p.lastEndpointChangeTime = time.Now().Add(-time.Hour)

	p.updateConfig(PeerConfig{Endpoint: ptr(epPublic)})
	assert.Equal(t, PeerStatusUnknown, p.status)
	assert.WithinDuration(t, time.Now(), p.lastEndpointChangeTime, time.Second)

	p.lastEndpointChangeTime = time.Now().Add(-time.Hour)
	p.updateConfig(PeerConfig{})
	assert.Equal(t, PeerStatusUnknown, p.status, "endpoint removed")
}

func TestSameEndpoint(t *testing.T) {
	assert.True(t, sameEndpoint(nil, nil))
	assert.True(t, sameEndpoint(ptr(epPrivate), ptr(epPrivate)))
	assert.False(t, sameEndpoint(ptr(epPrivate), ptr(epPublic)))
	assert.False(t, sameEndpoint(nil, ptr(epPublic)))
	assert.False(t, sameEndpoint(ptr(epPrivate), nil))
}

func TestShouldChangeEndpoint(t *testing.T) {
	all := []netip.AddrPort{epShared, epPrivate, epPublic}
	tests := []struct {
		name     string
		current  *netip.AddrPort
		status   string
		all      []netip.AddrPort
		isLocal  func(netip.Addr) bool
		want     netip.AddrPort
		wantMove bool
	}{
		{name: "up peer keeps its endpoint", current: ptr(epPrivate), status: PeerStatusUp, all: all, isLocal: noneLocal},
		{name: "unknown peer keeps its endpoint", current: ptr(epPrivate), status: PeerStatusUnknown, all: all,
			isLocal: noneLocal},
		{name: "no endpoints", status: PeerStatusUnknown, isLocal: noneLocal},
		{name: "no endpoint set: first one", status: PeerStatusUnknown, all: all, isLocal: noneLocal,
			want: epShared, wantMove: true},
		{name: "no endpoint set: first one that isn't local", status: PeerStatusUnknown, all: all,
			isLocal: localIs(epShared), want: epPrivate, wantMove: true},
		{name: "down: next one", current: ptr(epShared), status: PeerStatusDown, all: all, isLocal: noneLocal,
			want: epPrivate, wantMove: true},
		{name: "down: wraps around", current: ptr(epPublic), status: PeerStatusDown, all: all, isLocal: noneLocal,
			want: epShared, wantMove: true},
		{name: "down: skips local addresses", current: ptr(epPublic), status: PeerStatusDown, all: all,
			isLocal: localIs(epShared), want: epPrivate, wantMove: true},
		{name: "down: current endpoint not in the list", current: ptr(netip.MustParseAddrPort("198.51.100.1:51820")),
			status: PeerStatusDown, all: all, isLocal: noneLocal, want: epShared, wantMove: true},
		{name: "down: only endpoint", current: ptr(epPrivate), status: PeerStatusDown,
			all: []netip.AddrPort{epPrivate}, isLocal: noneLocal},
		{name: "down: the others are local", current: ptr(epPrivate), status: PeerStatusDown, all: all,
			isLocal: localIs(epShared, epPublic)},
		{name: "down: all local", current: ptr(epShared), status: PeerStatusDown,
			all: []netip.AddrPort{epShared}, isLocal: localIs(epShared)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &peer{config: PeerConfig{Endpoint: tt.current, AllEndpoints: tt.all}, status: tt.status}
			got, move := p.shouldChangeEndpoint(tt.isLocal)
			assert.Equal(t, tt.wantMove, move)
			if tt.wantMove {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestLocalAddrChecker(t *testing.T) {
	isLocal := localAddrChecker()
	assert.True(t, isLocal(netip.MustParseAddr("127.0.0.1")))
	assert.True(t, isLocal(netip.MustParseAddr("::ffff:127.0.0.1")), "IPv4-mapped")
	assert.False(t, isLocal(netip.MustParseAddr("192.0.2.123")))
}
