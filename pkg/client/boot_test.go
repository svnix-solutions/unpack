package client

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func TestClusterVersion(t *testing.T) {
	member := func(v string) *pb.MachineMember { return &pb.MachineMember{Machine: &pb.MachineInfo{DaemonVersion: v}} }
	v, err := ClusterVersion(api.MachineMembersList{member("1.2.0"), member("1.10.1"), member("dev"),
		member("2.0.0-rc.1"), {}})
	assert.NoError(t, err)
	assert.Equal(t, "1.10.1", v)
	_, err = ClusterVersion(api.MachineMembersList{member("dev")})
	assert.Error(t, err)
}

func TestGuessJoinURL(t *testing.T) {
	ip := netip.MustParseAddr("203.0.113.5")
	assert.Equal(t, "https://203.0.113.5:8443", GuessJoinURL(&pb.MachineInfo{PublicIp: pb.NewIP(ip)}))
	ep := pb.NewIPPort(netip.MustParseAddrPort("[2001:db8::1]:51820"))
	assert.Equal(t, "https://[2001:db8::1]:8443",
		GuessJoinURL(&pb.MachineInfo{Network: &pb.NetworkConfig{Endpoints: []*pb.IPPort{ep}}}))
	assert.Empty(t, GuessJoinURL(&pb.MachineInfo{}))
}
