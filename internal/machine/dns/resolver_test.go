package dns

import (
	"net/netip"
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func TestClusterResolver_UpdateServiceIPs(t *testing.T) {
	t.Parallel()

	containers := []store.ContainerRecord{
		newRecord("svc-id-1", "web", "10.210.0.2", "mach-1"),
		newRecord("svc-id-1", "web", "10.210.0.3", "mach-2"),
		newRecord("svc-id-2", "api", "10.210.1.2", "mach-1"),
	}

	r := NewClusterResolver(nil)
	r.updateServiceIPs(containers)

	firstMapPtr := reflect.ValueOf(r.serviceIPs).Pointer()
	assert.NotZero(t, firstMapPtr, "first call should populate the map")
	assert.NotEmpty(t, r.Resolve("web", netip.Addr{}))
	assert.NotEmpty(t, r.Resolve("api", netip.Addr{}))

	// Second call with the same input must not swap the map.
	r.updateServiceIPs(containers)
	assert.Equal(t, firstMapPtr, reflect.ValueOf(r.serviceIPs).Pointer(),
		"second call with identical input must not rewrite the map")

	// Reordering the input also must not rewrite the map.
	reordered := []store.ContainerRecord{containers[2], containers[0], containers[1]}
	r.updateServiceIPs(reordered)
	assert.Equal(t, firstMapPtr, reflect.ValueOf(r.serviceIPs).Pointer(),
		"reordered input with same containers must not rewrite the map")

	// A real change must rewrite the map.
	changed := append([]store.ContainerRecord{}, containers...)
	changed = append(changed, newRecord("svc-id-3", "db", "10.210.2.2", "mach-1"))
	r.updateServiceIPs(changed)
	assert.NotEqual(t, firstMapPtr, reflect.ValueOf(r.serviceIPs).Pointer(),
		"adding a new service should rewrite the map")
	assert.NotEmpty(t, r.Resolve("db", netip.Addr{}))
}

func newRecord(serviceID, serviceName, ip, machineID string) store.ContainerRecord {
	return store.ContainerRecord{
		Container: api.ServiceContainer{
			Container: api.Container{
				InspectResponse: container.InspectResponse{
					ContainerJSONBase: &container.ContainerJSONBase{
						ID:    serviceName + "-" + ip,
						State: &container.State{Running: true},
					},
					NetworkSettings: &container.NetworkSettings{
						Networks: map[string]*network.EndpointSettings{
							// Hardcoded to avoid an import cycle via internal/machine/docker.
							"unpack": {IPAddress: ip},
						},
					},
					Config: &container.Config{
						Labels: map[string]string{
							api.LabelServiceID:   serviceID,
							api.LabelServiceName: serviceName,
						},
					},
				},
			},
		},
		MachineID: machineID,
	}
}

func TestClusterResolver_UpdateMachineIPs(t *testing.T) {
	t.Parallel()

	machines := []*pb.MachineInfo{
		newMachineRecord("x0y0z0", "mach-1", "10.210.0.0/24"),
		newMachineRecord("x1y1z1", "mach-2", "10.210.1.0/24"),
		newMachineRecord("x2y2z2", "mach-3", "10.210.2.0/24"),
	}

	r := NewClusterResolver(nil)
	r.updateMachineIPs(machines)

	assert.NotEmpty(t, r.Resolve("mach-1.m", netip.Addr{}))
	assert.NotEmpty(t, r.Resolve("mach-3.m", netip.Addr{}))
	assert.NotEmpty(t, r.Resolve("x0y0z0.m", netip.Addr{}))

	assert.Equal(t, 3, len(r.Resolve("m", netip.Addr{})))
}

func newMachineRecord(machineID, machineName, prefix string) *pb.MachineInfo {
	return &pb.MachineInfo{
		Id:   machineID,
		Name: machineName,
		Network: &pb.NetworkConfig{
			Subnet: pb.NewIPPrefix(netip.MustParsePrefix(prefix)),
		},
	}
}

func TestClusterResolver_ProjectScope(t *testing.T) {
	t.Parallel()

	scoped := func(r store.ContainerRecord, project, name string) store.ContainerRecord {
		r.Container.ServiceSpec.Labels = map[string]string{api.LabelProject: project, api.LabelProjectService: name}
		return r
	}
	containers := []store.ContainerRecord{
		newRecord("svc-db", "db", "10.210.0.2", "mach-1"),
		scoped(newRecord("svc-st-db", "shop-staging-db", "10.210.0.3", "mach-1"), "shop-staging", "db"),
		scoped(newRecord("svc-st-web", "shop-staging-web", "10.210.0.4", "mach-1"), "shop-staging", "web"),
		scoped(newRecord("svc-pr-db", "shop-production-db", "10.210.1.3", "mach-2"), "shop-production", "db"),
		scoped(newRecord("svc-pr-web", "shop-production-web", "10.210.1.4", "mach-2"), "shop-production", "web"),
	}
	r := NewClusterResolver(nil)
	r.updateServiceIPs(containers)

	ip := netip.MustParseAddr
	stagingWeb, productionWeb, other := ip("10.210.0.4"), ip("10.210.1.4"), ip("10.210.2.9")
	assert.Equal(t, []netip.Addr{ip("10.210.0.3")}, r.Resolve("db", stagingWeb), "staging's db for staging")
	assert.Equal(t, []netip.Addr{ip("10.210.1.3")}, r.Resolve("db", productionWeb), "production's db for production")
	assert.Equal(t, []netip.Addr{ip("10.210.0.2")}, r.Resolve("db", other), "the cluster's db for anyone else")
	assert.Equal(t, []netip.Addr{ip("10.210.0.2")}, r.Resolve("db", netip.Addr{}))
	assert.Equal(t, []netip.Addr{ip("10.210.1.3")}, r.Resolve("shop-production-db", stagingWeb),
		"another project's service by its full name")
	assert.Empty(t, r.Resolve("cache", stagingWeb), "a name neither the project nor the cluster has")

	// Moving a service into a project is a change, even with the same IPs.
	before := reflect.ValueOf(r.projectServiceIPs).Pointer()
	containers[0] = scoped(containers[0], "shop-staging", "cache")
	r.updateServiceIPs(containers)
	assert.NotEqual(t, before, reflect.ValueOf(r.projectServiceIPs).Pointer())
	assert.Equal(t, []netip.Addr{ip("10.210.0.2")}, r.Resolve("cache", stagingWeb))
}
