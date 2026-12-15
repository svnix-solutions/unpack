package dns

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/network"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// ClusterResolver implements Resolver by tracking containers in the cluster and resolving service names
// to their IP addresses.
type ClusterResolver struct {
	store *store.Store
	// serviceIPs maps service names to container IPs.
	serviceIPs map[string][]netip.Addr
	// projectServiceIPs maps a scoped project's names for its services, as in its Compose file, to container IPs.
	projectServiceIPs map[string]map[string][]netip.Addr
	// containerProjects maps the IPs of containers of scoped projects to their project.
	containerProjects map[netip.Addr]string
	// machineIPs maps machine IDs and names to their IP.
	machineIPs map[string]netip.Addr
	// mu protects the serviceIPs and machineIPs map.
	mu sync.RWMutex
	// lastUpdate tracks when records were last updated.
	lastUpdate time.Time
	log        *slog.Logger
}

// NewClusterResolver creates a new cluster resolver using the cluster store.
func NewClusterResolver(store *store.Store) *ClusterResolver {
	return &ClusterResolver{
		store:      store,
		serviceIPs: make(map[string][]netip.Addr),
		log:        slog.With("component", "dns-resolver"),
	}
}

// Run starts watching for container changes and updates DNS records accordingly.
func (r *ClusterResolver) Run(ctx context.Context) error {
	containers, changes, err := r.store.SubscribeContainers(ctx)
	if err != nil {
		return fmt.Errorf("subscribe to container changes: %w", err)
	}
	r.log.Info("Subscribed to container changes in the cluster to keep DNS records updated.")

	// TODO: implement machine membership check using Corrossion Admin client to filter available containers.
	r.updateServiceIPs(containers)

	machines, mchanges, err := r.store.SubscribeMachines(ctx)
	if err != nil {
		return fmt.Errorf("subscribe to machine changes: %w", err)
	}
	r.log.Info("Subscribed to machine changes in the clsuter to keep machine DNS records updated.")
	r.updateMachineIPs(machines)

	for {
		select {
		case _, ok := <-changes:
			if !ok {
				return fmt.Errorf("subscription to container changes in cluster store failed")
			}
			r.log.Debug("Cluster containers changed, updating DNS records.")

			containers, err = r.store.ListContainers(ctx, store.ListOptions{})
			if err != nil {
				r.log.Error("Failed to list containers.", "err", err)
				continue
			}
			// TODO: implement machine membership check using Corrossion Admin client to filter available containers.
			r.updateServiceIPs(containers)

		case _, ok := <-mchanges:
			if !ok {
				return fmt.Errorf("machine subscription failed")
			}
			r.log.Debug("Cluster machines changed, updating DNS records.")

			machines, err := r.store.ListMachines(ctx)
			if err != nil {
				r.log.Error("Failed to list machines.", "err", err)
				continue
			}
			r.updateMachineIPs(machines)

		case <-ctx.Done():
			return nil
		}
	}
}

// updateServiceIPs processes container records and updates the serviceIPs map.
func (r *ClusterResolver) updateServiceIPs(containers []store.ContainerRecord) {
	newServiceIPs := make(map[string][]netip.Addr, len(r.serviceIPs))
	newProjectIPs := map[string]map[string][]netip.Addr{}
	newContainerProjects := map[netip.Addr]string{}

	containersCount := 0
	for _, record := range containers {
		if record.Container.IsHook() {
			continue
		}
		if !record.Container.Healthy() {
			continue
		}

		ip := record.Container.UnpackNetworkIP()
		if !ip.IsValid() {
			// Container is not connected to the unpack Docker network (could be host network).
			continue
		}

		ctr := record.Container
		if ctr.ServiceID() == "" || ctr.ServiceName() == "" {
			// Container is not part of a service, skip it.
			continue
		}

		newServiceIPs[ctr.ServiceName()] = append(newServiceIPs[ctr.ServiceName()], ip)
		// Also add the service ID as a valid lookup.
		newServiceIPs[ctr.ServiceID()] = append(newServiceIPs[ctr.ServiceID()], ip)

		// Add <machine-id>.m.<service-name> as a lookup
		serviceNameWithMachineID := record.MachineID + ".m." + ctr.ServiceName()
		newServiceIPs[serviceNameWithMachineID] = append(newServiceIPs[serviceNameWithMachineID], ip)

		// A service of a scoped project is also its project's <name in the Compose file>.
		labels := ctr.ServiceSpec.Labels
		if project, name := labels[api.LabelProject], labels[api.LabelProjectService]; project != "" && name != "" {
			if newProjectIPs[project] == nil {
				newProjectIPs[project] = map[string][]netip.Addr{}
			}
			newProjectIPs[project][name] = append(newProjectIPs[project][name], ip)
			newContainerProjects[ip] = project
		}

		containersCount++
	}

	// Sort each service's IPs so they have a deterministic order for comparison.
	for _, ips := range newServiceIPs {
		slices.SortFunc(ips, func(a, b netip.Addr) int { return a.Compare(b) })
	}
	for _, names := range newProjectIPs {
		for _, ips := range names {
			slices.SortFunc(ips, func(a, b netip.Addr) int { return a.Compare(b) })
		}
	}
	// Skip the swap when the services or their container IPs haven't changed.
	r.mu.RLock()
	same := maps.EqualFunc(r.serviceIPs, newServiceIPs, slices.Equal[[]netip.Addr]) &&
		maps.EqualFunc(r.projectServiceIPs, newProjectIPs, func(a, b map[string][]netip.Addr) bool {
			return maps.EqualFunc(a, b, slices.Equal[[]netip.Addr])
		})
	r.mu.RUnlock()
	if same {
		return
	}

	// Update the maps atomically.
	r.mu.Lock()
	r.serviceIPs = newServiceIPs
	r.projectServiceIPs = newProjectIPs
	r.containerProjects = newContainerProjects
	r.mu.Unlock()

	r.log.Info("DNS records updated.", "services", len(newServiceIPs)/3, "containers", containersCount)
}

func (r *ClusterResolver) updateMachineIPs(machines []*pb.MachineInfo) {
	newMachineIPs := make(map[string]netip.Addr, len(machines))

	for _, machine := range machines {
		subnet, err := machine.Network.Subnet.ToPrefix()
		if err != nil {
			continue
		}
		addr := network.MachineIP(subnet)
		newMachineIPs[machine.Name+".m"] = addr
		newMachineIPs[machine.Id+".m"] = addr
	}
	r.mu.Lock()
	r.machineIPs = newMachineIPs
	r.mu.Unlock()

	r.log.Info("DNS records updated.", "machines", len(machines))
}

// Resolve returns IP addresses of the service containers or machines. from is the address the query came from: a
// container of a scoped project gets its project's service of that name, if there is one, before a service of the
// cluster with that name.
func (r *ClusterResolver) Resolve(name string, from netip.Addr) []netip.Addr {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if project, ok := r.containerProjects[from]; ok {
		if ips := r.projectServiceIPs[project][name]; len(ips) > 0 {
			return slices.Clone(ips)
		}
	}

	// Return a copy of the IPs slice to prevent modification of the original.
	ips, ok := r.serviceIPs[name]
	if ok && len(ips) > 0 {
		return slices.Clone(ips)
	}

	ip, ok := r.machineIPs[name]
	if ok {
		return slices.Clone([]netip.Addr{ip})
	}

	if name == "m" { // all machines subdomain
		// collect all unique IP address
		uniq := map[string]netip.Addr{}
		for _, addr := range r.machineIPs {
			uniq[addr.String()] = addr
		}
		return slices.Clone(slices.Collect(maps.Values(uniq)))
	}

	return nil
}
