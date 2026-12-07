//go:build darwin

package docker

import (
	"context"
	"fmt"
	"net/netip"
)

// EnsureUnpackNetwork is a stub for Darwin.
func (c *Controller) EnsureUnpackNetwork(
	ctx context.Context, subnet netip.Prefix, mtu int, dnsServer netip.Addr,
) error {
	return fmt.Errorf("not supported on Darwin")
}

// Cleanup is a stub for Darwin.
func (c *Controller) Cleanup() error {
	return fmt.Errorf("not supported on Darwin")
}
