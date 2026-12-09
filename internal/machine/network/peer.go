package network

import (
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	PeerStatusUnknown = "unknown"
	PeerStatusUp      = "up"
	PeerStatusDown    = "down"
)

type peer struct {
	config                 PeerConfig
	lastEndpointChangeTime time.Time
	lastHandshakeTime      time.Time
	receiveBytes           int64
	transmitBytes          int64
	status                 string
}

func newPeer(config PeerConfig, wgPeer *wgtypes.Peer) *peer {
	p := &peer{
		config: config,
		status: PeerStatusUnknown,
	}
	if p.config.Endpoint != nil {
		p.lastEndpointChangeTime = time.Now()
		// Reset the endpoint change time if the endpoint is the same as the one in the current WireGuard peer.
		// This is to avoid unnecessary endpoint rotation for the already connected peer.
		if wgPeer != nil && wgPeer.Endpoint != nil {
			wgEndpoint := wgPeer.Endpoint.AddrPort()
			if *p.config.Endpoint == wgEndpoint {
				p.lastEndpointChangeTime = time.Time{}
			}
		}
	}
	return p
}

func (p *peer) updateConfig(config PeerConfig) {
	// Compare the endpoint values, not the pointers: every reconfiguration passes a new config, and treating an
	// unchanged endpoint as a new one resets the status of a working peer and gets it rotated away from the endpoint.
	if !sameEndpoint(p.config.Endpoint, config.Endpoint) {
		p.lastEndpointChangeTime = time.Now()
		p.status = PeerStatusUnknown
	}
	p.config = config
}

func (p *peer) updateFromDevice(wgPeer wgtypes.Peer) (endpointChanged bool) {
	if wgPeer.Endpoint != nil {
		wgEndpoint := wgPeer.Endpoint.AddrPort()
		if p.config.Endpoint == nil || *p.config.Endpoint != wgEndpoint {
			// The peer endpoint has been automatically updated on the WireGuard device which normally happens
			// when the peer establishes a reverse connection to this machine.
			p.config.Endpoint = &wgEndpoint
			// Reset the endpoint change time to not attempt to rotate the endpoint and correctly calculate the status.
			p.lastEndpointChangeTime = time.Time{}
			endpointChanged = true
			slog.Info("Peer endpoint automatically updated on WireGuard interface by establishing a reverse "+
				"connection to this machine.", "public_key", p.config.PublicKey, "endpoint", wgEndpoint)
		}
	}
	p.lastHandshakeTime = wgPeer.LastHandshakeTime
	p.receiveBytes = wgPeer.ReceiveBytes
	p.transmitBytes = wgPeer.TransmitBytes
	p.calculateStatus()
	return
}

// Peer status calculation is based on Talos Kubespan implementation:
// https://github.com/siderolabs/talos/blob/v1.8.0/internal/app/machined/pkg/adapters/kubespan/peer_status.go

// endpointConnectionTimeout is time to wait for initial handshake when the endpoint is just set.
const endpointConnectionTimeout = 15 * time.Second

// peerDownInterval is the time since last handshake when established peer is considered to be down.
//
// WG whitepaper defines a downed peer as being:
// Handshake Timeout (180s) + Rekey Timeout (5s) + Rekey Attempt Timeout (90s)
//
// This interval is applied when the link is already established.
const peerDownInterval = (180 + 5 + 90) * time.Second

// calculateStatus updates the peer's connection status based on other field values.
//
// Goal: endpoint is ultimately down if we haven't seen handshake for more than peerDownInterval,
// but as the endpoints get updated we want faster feedback, so we start checking more aggressively
// that the handshake happened within endpointConnectionTimeout since last endpoint change.
//
// Timeline:
//
// ---------------------------------------------------------------------->
// ^            ^                                   ^
// |            |                                   |
// T0           T0+endpointConnectionTimeout        T0+peerDownInterval
//
// Where T0 = lastEndpointChangeTime
//
// The question is where is LastHandshakeTimeout vs. those points above:
//
//   - if we're past (T0+peerDownInterval), simply check that time since last handshake < peerDownInterval
//   - if we're between (T0+endpointConnectionTimeout) and (T0+peerDownInterval), and there's no handshake
//     after the endpoint change, assume that the endpoint is down
//   - if we're between (T0) and (T0+endpointConnectionTimeout), and there's no handshake since the endpoint change,
//     consider the state to be unknown
func (p *peer) calculateStatus() {
	lastStatus := p.status
	sinceLastHandshake := time.Since(p.lastHandshakeTime)
	sinceEndpointChange := time.Since(p.lastEndpointChangeTime)

	switch {
	case sinceEndpointChange > peerDownInterval: // past T0+peerDownInterval
		// If we got handshake in the last peerDownInterval, endpoint is up.
		if sinceLastHandshake < peerDownInterval {
			p.status = PeerStatusUp
		} else {
			p.status = PeerStatusDown
		}
	case sinceEndpointChange < endpointConnectionTimeout: // between (T0) and (T0+endpointConnectionTimeout)
		// Endpoint got recently updated, consider no handshake as 'unknown'.
		if p.lastHandshakeTime.After(p.lastEndpointChangeTime) {
			p.status = PeerStatusUp
		} else {
			p.status = PeerStatusUnknown
		}
	default: // otherwise, we're between (T0+endpointConnectionTimeout) and (T0+peerDownInterval)
		// If we haven't had the handshake yet, consider the endpoint to be down.
		if p.lastHandshakeTime.After(p.lastEndpointChangeTime) {
			p.status = PeerStatusUp
		} else {
			p.status = PeerStatusDown
		}
	}

	if p.status == PeerStatusDown && p.config.Endpoint == nil {
		// No endpoint, so unknown.
		p.status = PeerStatusUnknown
	}
	if p.status != lastStatus {
		slog.Info("Peer status changed.", "public_key", p.config.PublicKey,
			"status", p.status, "previous_status", lastStatus)
	}
}

// sameEndpoint reports whether a and b are both nil or point to equal endpoints.
func sameEndpoint(a, b *netip.AddrPort) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// shouldChangeEndpoint returns the next endpoint to use and a boolean indicating if the endpoint should be changed.
// isLocal reports whether an address belongs to this machine: such an endpoint can't reach the peer, which happens
// when the peer and this machine have the same private address on different networks, so it is skipped.
func (p *peer) shouldChangeEndpoint(isLocal func(netip.Addr) bool) (netip.AddrPort, bool) {
	if p.config.Endpoint != nil && p.status != PeerStatusDown {
		// Shouldn't change the endpoint if it's set and the status is 'up' or 'unknown'.
		return netip.AddrPort{}, false
	}
	if len(p.config.AllEndpoints) == 0 {
		// No endpoints to choose from.
		return netip.AddrPort{}, false
	}

	// Try the endpoints in order, starting after the current one, or from the first one if no endpoint is set.
	start := 0
	if p.config.Endpoint != nil {
		start = slices.Index(p.config.AllEndpoints, *p.config.Endpoint) + 1 // 0 if not found
	}
	n := len(p.config.AllEndpoints)
	for i := range n {
		endpoint := p.config.AllEndpoints[(start+i)%n]
		if isLocal(endpoint.Addr()) {
			continue
		}
		if p.config.Endpoint != nil && endpoint == *p.config.Endpoint {
			// The current endpoint is the only usable one, so there's nothing to rotate to.
			return netip.AddrPort{}, false
		}
		return endpoint, true
	}
	// All the endpoints are this machine's own addresses.
	return netip.AddrPort{}, false
}
