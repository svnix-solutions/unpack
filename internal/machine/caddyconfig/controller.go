package caddyconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/fs"
	"github.com/svnix-solutions/unpack/internal/machine/hooks"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
)

const (
	CaddyServiceName = "caddy"
	CaddyGroup       = "unpack"
	VerifyPath       = "/.unpack-verify"
	// periodicReconciliationInterval is the interval at which the controller reconciles the Caddyfile
	// even if no container changes are observed.
	periodicReconciliationInterval = 30 * time.Second
)

// Controller keeps the local Caddy reverse proxy in sync with container state from the cluster store. It writes a
// Caddyfile that routes external traffic to healthy service containers across the internal network.
//
// Current Caddy deployments share one Caddyfile and one admin socket per machine. The controller must preserve a
// saved full Caddyfile when Caddy is unavailable because that file may be needed to restart or roll back a container.
// It writes a reduced bootstrap config only when no full file exists, including when an older offline file must be
// replaced, or when the local Caddy container keeps failing with the saved file, which may name a module its image
// lacks. The shared layout cannot give overlapping Caddy revisions separate configurations.
type Controller struct {
	machineID     string
	caddyfilePath string
	service       *Service
	generator     *CaddyfileGenerator
	client        *CaddyAdminClient
	store         *store.Store
	log           *slog.Logger
	// Tests use their own group so they can exercise real file publication without the daemon's unpack group.
	fileGroup string
	// lastFingerprint records the healthy application-container inputs used for the last full Caddyfile that was
	// successfully loaded into Caddy and saved to disk. It excludes the Caddy container, whose identity, start time,
	// and global config are tracked separately below.
	lastFingerprint []containerFingerprint
	lastCaddyCtrID  string
	lastStartedAt   string
	lastGlobal      string
	lastSavedBody   string
	// tls are the cluster's TLS settings, and lastTLS those of the last loaded Caddyfile.
	tls     *pb.CaddyTLSSettings
	lastTLS *pb.CaddyTLSSettings
	// certStore has the uploaded certificates, and secretValue opens cluster secrets for the DNS provider's
	// credentials. Either may be nil, as in tests.
	certStore   *CertStore
	secretValue func(ctx context.Context, name string) ([]byte, string, error)
	certs       []UploadedCert
	// tlsFiles identifies the uploaded certificates and DNS credentials written for the last loaded Caddyfile.
	lastTLSFiles string
	// hookUpstream is this machine's webhook receiver, empty for none. hookHostname is the hostname the webhooks are
	// served on, and lastHookHostname that of the last loaded Caddyfile.
	hookUpstream     string
	hookHostname     string
	lastHookHostname string
}

// SetHookReceiver sets the address of this machine's webhook receiver, for the webhook hostname's site.
func (c *Controller) SetHookReceiver(addr string) {
	c.hookUpstream = addr
}

// SetTLSSources sets where the controller reads uploaded certificates and the secrets holding DNS credentials.
func (c *Controller) SetTLSSources(certs *CertStore, secretValue func(ctx context.Context, name string) ([]byte, string, error)) {
	c.certStore = certs
	c.secretValue = secretValue
}

// containerFingerprint contains container identity and routing inputs that can change the generated Caddyfile.
// It excludes incidental Docker state so unrelated container updates do not cause a Caddy reload.
type containerFingerprint struct {
	ID          string
	IP          netip.Addr
	Ports       []api.PortSpec
	CaddyConfig string
}

// Equal returns whether two fingerprints describe the same container input to the Caddyfile generator.
func (f containerFingerprint) Equal(other containerFingerprint) bool {
	return f.ID == other.ID &&
		f.IP == other.IP &&
		api.PortsEqual(f.Ports, other.Ports) &&
		f.CaddyConfig == other.CaddyConfig
}

func NewController(machineID string, service *Service, adminSock string, store *store.Store) (*Controller, error) {
	configDir := service.configDir
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		return nil, fmt.Errorf("create directory for Caddy configuration '%s': %w", configDir, err)
	}
	if err := fs.Chown(configDir, "", CaddyGroup); err != nil {
		return nil, fmt.Errorf("change owner of directory for Caddy configuration '%s': %w", configDir, err)
	}

	log := slog.With("component", "caddy-controller")
	client := NewCaddyAdminClient(adminSock)

	// The generator is initialised by Run() after resolving the machine name from the store.
	return &Controller{
		machineID:     machineID,
		caddyfilePath: filepath.Join(configDir, "Caddyfile"),
		service:       service,
		client:        client,
		store:         store,
		log:           log,
		fileGroup:     CaddyGroup,
	}, nil
}

// Run reconciles on container changes and every periodicReconciliationInterval. Failed work is retried every second,
// but repeated retry failures are logged only during the periodic check.
// The periodic check also covers missed events and outstanding failures after the daemon restarts.
func (c *Controller) Run(ctx context.Context) error {
	// Default the machine name to the machine ID so the Caddyfile header still carries a stable identifier if
	// the store lookup fails.
	machineName := c.machineID
	if m, err := c.store.GetMachine(ctx, c.machineID); err != nil {
		c.log.Error("Failed to get machine from store, Caddy configuration will use machine ID as the name.",
			"machine_id", c.machineID, "err", err)
	} else {
		machineName = m.Name
	}
	c.generator = NewCaddyfileGenerator(c.machineID, machineName, c.client, c.log)

	containers, changes, err := c.store.SubscribeContainers(ctx)
	if err != nil {
		return fmt.Errorf("subscribe to container changes: %w", err)
	}
	c.log.Info("Subscribed to container changes in the cluster to generate Caddy configuration.")

	tlsKV, err := c.store.Keyspace(TLSNamespace)
	if err != nil {
		return fmt.Errorf("open TLS settings keyspace: %w", err)
	}
	tlsStore := NewTLSStore(tlsKV)
	// The TLS settings are also read on every periodic reconciliation, so a lost subscription only delays them: it's
	// renewed then, and never stops the controller.
	var tlsChanges <-chan store.KeyEvent
	subscribeTLS := func() {
		if _, ch, err := tlsKV.Subscribe(ctx, tlsSettingsKey, store.KeyspaceSubscribeOptions{}); err != nil {
			c.log.Warn("Failed to subscribe to the cluster's TLS settings, will retry.", "err", err)
		} else {
			tlsChanges = ch
		}
	}
	subscribeTLS()
	// The webhook hostname is watched like the TLS settings.
	hooksKV, err := c.store.Keyspace(hooks.Namespace)
	if err != nil {
		return fmt.Errorf("open hook settings keyspace: %w", err)
	}
	var hookChanges <-chan store.KeyEvent
	subscribeHooks := func() {
		if _, ch, err := hooksKV.Subscribe(ctx, hooks.SettingsKey, store.KeyspaceSubscribeOptions{}); err != nil {
			c.log.Warn("Failed to subscribe to the webhook settings, will retry.", "err", err)
		} else {
			hookChanges = ch
		}
	}
	if c.hookUpstream != "" {
		subscribeHooks()
	}
	loadHooks := func() {
		if c.hookUpstream == "" {
			return
		}
		h, err := hooks.Hostname(ctx, hooksKV)
		if err != nil {
			c.log.Error("Failed to read the webhook hostname, keeping the previous one.", "err", err)
			return
		}
		c.hookHostname = h
	}
	loadHooks()
	loadTLS := func() {
		s, err := tlsStore.Get(ctx)
		if err != nil {
			c.log.Error("Failed to read the cluster's TLS settings, keeping the previous ones.", "err", err)
			return
		}
		c.tls = s
		if c.certStore != nil {
			certs, err := c.certStore.List(ctx)
			if err != nil {
				c.log.Error("Failed to read the uploaded certificates, keeping the previous ones.", "err", err)
				return
			}
			c.certs = certs
		}
	}
	loadTLS()
	// Uploaded certificates are watched like the settings; the periodic reconciliation also reads them.
	var certChanges <-chan store.KeyEvent
	subscribeCerts := func() {
		kv, err := c.store.Keyspace(CertsNamespace)
		if err == nil {
			_, certChanges, err = kv.Subscribe(ctx, "", store.KeyspaceSubscribeOptions{Prefix: true})
		}
		if err != nil {
			c.log.Warn("Failed to subscribe to the uploaded certificates, will retry.", "err", err)
			certChanges = nil
		}
	}
	if c.certStore != nil {
		subscribeCerts()
	}

	var retryC <-chan time.Time
	periodic := time.NewTicker(periodicReconciliationInterval)
	defer periodic.Stop()

	handleResult := func(err error, logFailure bool) {
		c.service.setReconciliationResult(err)
		if err == nil {
			retryC = nil
			return
		}
		if logFailure {
			c.log.Error("Failed to reconcile Caddy configuration, will retry.", "err", err)
		}
		retryC = time.After(time.Second)
	}

	reconcile := func(logFailure bool) {
		ctrs, err := c.store.ListContainers(ctx, store.ListOptions{})
		if err != nil {
			err = fmt.Errorf("list containers: %w", err)
		} else {
			err = c.generateAndLoadCaddyfile(ctx, ctrs)
		}
		handleResult(err, logFailure)
	}

	// The subscription supplies an initial snapshot, so the first attempt need not wait for a change event.
	handleResult(c.generateAndLoadCaddyfile(ctx, containers), true)

	for {
		select {
		case _, ok := <-changes:
			if !ok {
				return fmt.Errorf("subscription to container changes in cluster store failed")
			}
			c.log.Debug("Cluster containers changed, regenerating Caddy configuration.")

			reconcile(true)
		case ev, ok := <-tlsChanges:
			if !ok || (ev.Err != nil && ev.Key == "") {
				c.log.Warn("Subscription to the cluster's TLS settings ended, will renew it.")
				tlsChanges = nil
				continue
			}
			c.log.Info("Cluster TLS settings changed, regenerating Caddy configuration.")
			loadTLS()
			reconcile(true)
		case ev, ok := <-certChanges:
			if !ok || (ev.Err != nil && ev.Key == "") {
				c.log.Warn("Subscription to the uploaded certificates ended, will renew it.")
				certChanges = nil
				continue
			}
			c.log.Info("Uploaded certificates changed, regenerating Caddy configuration.")
			loadTLS()
			reconcile(true)
		case ev, ok := <-hookChanges:
			if !ok || (ev.Err != nil && ev.Key == "") {
				c.log.Warn("Subscription to the webhook settings ended, will renew it.")
				hookChanges = nil
				continue
			}
			c.log.Info("Webhook hostname changed, regenerating Caddy configuration.")
			loadHooks()
			reconcile(true)
		case <-periodic.C:
			if tlsChanges == nil {
				subscribeTLS()
			}
			if certChanges == nil && c.certStore != nil {
				subscribeCerts()
			}
			if hookChanges == nil && c.hookUpstream != "" {
				subscribeHooks()
			}
			loadTLS()
			loadHooks()
			reconcile(true)
		case <-retryC:
			reconcile(false)
		case <-ctx.Done():
			return nil
		}
	}
}

// filterHealthyContainers filters out unhealthy, hook, and caddy containers.
// TODO: Filters out containers from this machine that are likely unavailable. The availability can be determined
// by the cluster membership state of the machine that the container is running on. Implement machine membership
// check using Corrossion Admin client.
func filterHealthyContainers(containers []store.ContainerRecord) []store.ContainerRecord {
	healthy := make([]store.ContainerRecord, 0, len(containers))
	for _, cr := range containers {
		if cr.Container.IsHook() {
			continue
		}
		if cr.Container.ServiceName() == CaddyServiceName {
			continue
		}
		if cr.Container.Healthy() {
			healthy = append(healthy, cr)
		}
	}
	return healthy
}

// generateAndLoadCaddyfile reconciles the shared Caddyfile for the selected local Caddy container. A full candidate
// reaches disk only after Caddy accepts it. Without an admin endpoint, the controller keeps a saved full file intact
// and writes a bootstrap config only when the file is absent or already a bootstrap, or Caddy is crash-looping.
func (c *Controller) generateAndLoadCaddyfile(ctx context.Context, containers []store.ContainerRecord) error {
	caddyCtr := selectLocalCaddyContainer(containers, c.machineID)
	if caddyCtr != nil && caddyCtr.State.Running {
		c.service.WatchCaddyContainer(ctx, caddyCtr.ID)
	} else {
		c.service.WatchCaddyContainer(ctx, "")
	}
	if caddyCtr == nil {
		// Caddy is not running locally which means there is no reliable source for the global config, skipping.
		return nil
	}

	// Caddy reads the CA roots when it loads the config, including at its start from the saved Caddyfile.
	if err := c.writeCARoot(); err != nil {
		return err
	}
	tlsFiles, err := c.writeTLSFiles(ctx)
	if err != nil {
		return err
	}
	c.generator.SetTLSSettings(c.tls)
	c.generator.SetUploadedCerts(c.certs)
	c.generator.SetHookSite(c.hookHostname, c.hookUpstream)

	saved, readErr := os.ReadFile(c.caddyfilePath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("read saved Caddyfile: %w", readErr)
	}
	haveSaved := readErr == nil

	healthyCtrs := filterHealthyContainers(containers)
	fingerprint := fingerprintContainers(healthyCtrs)

	if !caddyCtr.State.Running || !c.client.IsAvailable() {
		if haveSaved && !isBootstrapCaddyfile(string(saved)) && !crashLooping(caddyCtr) {
			// Caddy may need this file to restart or roll back. A hosts-only replacement could drop
			// storage or other global settings while the admin API is unavailable.
			if caddyCtr.State.Running {
				return fmt.Errorf("caddy admin socket unavailable, preserving saved Caddyfile")
			}
			return nil
		}

		bootstrap, err := c.generator.Generate(ctx, *caddyCtr, healthyCtrs, true)
		if err != nil {
			return fmt.Errorf("generate Caddy bootstrap config: %w", err)
		}
		if err = c.writeCaddyfileIfChanged(bootstrap); err != nil {
			return fmt.Errorf("save Caddy bootstrap config: %w", err)
		}
		if caddyCtr.State.Running {
			return fmt.Errorf("caddy admin socket unavailable, bootstrap config saved")
		}
		return nil
	}

	if haveSaved &&
		caddyfileBody(string(saved)) == c.lastSavedBody &&
		!isBootstrapCaddyfile(string(saved)) &&
		c.lastCaddyCtrID == caddyCtr.ID &&
		c.lastStartedAt == caddyCtr.State.StartedAt &&
		c.lastGlobal == caddyCtr.ServiceSpec.CaddyConfig() &&
		equalTLS(c.lastTLS, c.tls) &&
		c.lastTLSFiles == tlsFiles &&
		c.lastHookHostname == c.hookHostname &&
		slices.EqualFunc(fingerprint, c.lastFingerprint, containerFingerprint.Equal) {
		// No changes to the inputs that affect the generated Caddyfile, so no reload is needed.
		return nil
	}

	caddyfile, err := c.generator.Generate(ctx, *caddyCtr, healthyCtrs, false)
	if err != nil {
		return fmt.Errorf("generate Caddyfile: %w", err)
	}
	// Try to load the config which may fail if the config is invalid. Generally, a config can pass
	// the adaptation/validation step but still fail to load, for example, if it references resources
	// that are not available.
	load := c.client.Load
	if tlsFiles != c.lastTLSFiles {
		// The certificates or credentials changed, perhaps with the same Caddyfile: Caddy must read them again.
		load = c.client.ForceLoad
	}
	if err = load(ctx, caddyfile); err != nil {
		return fmt.Errorf("load Caddyfile: %w", err)
	}
	if err = c.writeCaddyfileIfChanged(caddyfile); err != nil {
		return fmt.Errorf("save loaded Caddyfile: %w", err)
	}
	c.lastFingerprint = fingerprint
	c.lastCaddyCtrID = caddyCtr.ID
	c.lastStartedAt = caddyCtr.State.StartedAt
	c.lastGlobal = caddyCtr.ServiceSpec.CaddyConfig()
	c.lastSavedBody = caddyfileBody(caddyfile)
	c.lastTLS = c.tls
	c.lastTLSFiles = tlsFiles
	c.lastHookHostname = c.hookHostname
	c.log.Info("New Caddy configuration loaded into local Caddy instance.", "path", c.caddyfilePath)

	return nil
}

// writeCARoot writes the CA roots of the TLS settings next to the Caddyfile, or removes the file when they have none.
func (c *Controller) writeCARoot() error {
	path := filepath.Join(filepath.Dir(c.caddyfilePath), caRootFile)
	if c.tls == nil || c.tls.CaRoot == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove CA roots: %w", err)
		}
		return nil
	}
	if saved, err := os.ReadFile(path); err == nil && string(saved) == c.tls.CaRoot {
		return nil
	}
	if err := c.publishFile(path, c.tls.CaRoot); err != nil {
		return fmt.Errorf("write CA roots: %w", err)
	}
	return nil
}

// writeTLSFiles writes the uploaded certificates and the DNS provider's credentials for Caddy, root-only, and
// removes the ones no longer used. It returns what it wrote, as an identifier that changes with any of them. A DNS
// secret that can't be read leaves its file out: Caddy then reports the provider's error.
func (c *Controller) writeTLSFiles(ctx context.Context) (string, error) {
	configDir := filepath.Dir(c.caddyfilePath)
	var id strings.Builder

	certFilesWanted := map[string]string{}
	for _, cert := range c.certs {
		certFilesWanted[cert.Info.Name+".crt"] = cert.Chain
		certFilesWanted[cert.Info.Name+".key"] = cert.Key
		fmt.Fprintf(&id, "cert %s %s\n", cert.Info.Name, cert.Revision)
	}
	if err := c.syncPrivateDir(filepath.Join(configDir, certsDir), certFilesWanted); err != nil {
		return "", fmt.Errorf("write uploaded certificates: %w", err)
	}

	dnsFilesWanted := map[string]string{}
	if usesDNS(c.tls) && c.secretValue != nil {
		for _, param := range slices.Sorted(maps.Keys(c.tls.Dns.Secrets)) {
			secret := c.tls.Dns.Secrets[param]
			value, rev, err := c.secretValue(ctx, secret)
			if err != nil {
				c.log.Warn("Failed to read the DNS provider's secret, Caddy won't have it.", "param", param,
					"secret", secret, "err", err)
				fmt.Fprintf(&id, "dns %s %s missing\n", param, secret)
				continue
			}
			dnsFilesWanted[param] = strings.TrimRight(string(value), "\r\n")
			fmt.Fprintf(&id, "dns %s %s %s\n", param, secret, rev)
		}
	}
	if err := c.syncPrivateDir(filepath.Join(configDir, dnsCredentialsDir), dnsFilesWanted); err != nil {
		return "", fmt.Errorf("write DNS provider credentials: %w", err)
	}
	return id.String(), nil
}

// syncPrivateDir makes dir hold exactly files, by name, readable by root only. An empty set removes dir.
func (c *Controller) syncPrivateDir(dir string, files map[string]string) error {
	if len(files) == 0 {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := files[e.Name()]; !ok {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if saved, err := os.ReadFile(path); err == nil && string(saved) == content {
			continue
		}
		if err := writePrivateFile(path, content); err != nil {
			return err
		}
	}
	return nil
}

// writePrivateFile replaces path with content atomically, readable by its owner only.
func writePrivateFile(path, content string) error {
	dir, name := filepath.Dir(path), filepath.Base(path)
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", name, err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err = tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("set temporary %s permissions: %w", name, err)
	}
	if _, err = tmp.WriteString(content); err != nil {
		return fmt.Errorf("write temporary %s: %w", name, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temporary %s: %w", name, err)
	}
	return os.Rename(tmp.Name(), path)
}

// isBootstrapCaddyfile distinguishes a reduced startup file from a full file that must survive Caddy outage.
// It also recognizes the older daemon's offline file. That file omitted every x-caddy block, including globals,
// so treating it as a protected full file would preserve the configuration-loss bug:
// https://github.com/psviderski/uncloud/issues/412
// crashLooping reports whether Docker is restarting the container after it failed, so the saved Caddyfile may be what
// stops it. Docker resets the exit code when the container starts, and a container stopped on purpose isn't restarted.
func crashLooping(ctr *api.ServiceContainer) bool {
	return ctr.State != nil && (ctr.State.Restarting || (ctr.RestartCount > 0 && ctr.State.ExitCode != 0))
}

func isBootstrapCaddyfile(caddyfile string) bool {
	return strings.Contains(caddyfile, bootstrapMarker) || strings.Contains(caddyfile, legacyBootstrapMarker)
}

// fingerprintContainers returns a fingerprint of containers that the Caddyfile generator depends on.
func fingerprintContainers(containers []store.ContainerRecord) []containerFingerprint {
	fingerprints := make([]containerFingerprint, len(containers))
	for i, cr := range containers {
		// Ignore ports parsing error as not much we can do about it. The generator just logs them and skips
		// the container.
		ports, _ := cr.Container.ServicePorts()
		fingerprints[i] = containerFingerprint{
			ID:          cr.Container.ID,
			IP:          cr.Container.UnpackNetworkIP(),
			Ports:       ports,
			CaddyConfig: cr.Container.ServiceSpec.CaddyConfig(),
		}
	}
	slices.SortFunc(fingerprints, func(a, b containerFingerprint) int {
		return strings.Compare(a.ID, b.ID)
	})

	return fingerprints
}

// selectLocalCaddyContainer chooses which local Caddy container supplies global Caddy config. A running container
// takes precedence over a newer stopped replacement, even if the running container is unhealthy. If two revisions
// run at once, the shared admin socket does not identify its owner, so this choice remains best effort.
func selectLocalCaddyContainer(records []store.ContainerRecord, machineID string) *api.ServiceContainer {
	var selected *api.ServiceContainer
	for _, cr := range records {
		ctr := cr.Container
		if cr.MachineID != machineID || ctr.ServiceName() != CaddyServiceName || ctr.IsHook() {
			continue
		}
		if selected == nil {
			selected = &ctr
			continue
		}
		if ctr.State.Running != selected.State.Running {
			if ctr.State.Running {
				selected = &ctr
			}
			continue
		}
		if ctr.CreatedTime().Compare(selected.CreatedTime()) > 0 {
			selected = &ctr
		}
	}

	return selected
}

// writeCaddyfileIfChanged atomically replaces the saved Caddyfile only if its body differs from the new content.
func (c *Controller) writeCaddyfileIfChanged(caddyfile string) error {
	saved, err := os.ReadFile(c.caddyfilePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read Caddyfile '%s': %w", c.caddyfilePath, err)
	}
	if err == nil && caddyfileBody(caddyfile) == caddyfileBody(string(saved)) {
		return nil
	}
	return c.publishFile(c.caddyfilePath, caddyfile)
}

// publishFile replaces path with content atomically, readable by Caddy's group.
func (c *Controller) publishFile(path, content string) error {
	dir, name := filepath.Dir(path), filepath.Base(path)
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", name, err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	if err = tmp.Chmod(0o640); err != nil {
		return fmt.Errorf("set temporary %s permissions: %w", name, err)
	}
	if err = fs.Chown(tmp.Name(), "", c.fileGroup); err != nil {
		return fmt.Errorf("change owner of temporary %s: %w", name, err)
	}

	if _, err = tmp.WriteString(content); err != nil {
		return fmt.Errorf("write temporary %s: %w", name, err)
	}
	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("sync temporary %s: %w", name, err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close temporary %s: %w", name, err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace '%s': %w", path, err)
	}

	return nil
}

// caddyfileBody returns the Caddyfile content without its first line, which carries a generation timestamp that
// rotates on every regeneration.
func caddyfileBody(caddyfile string) string {
	if _, after, ok := strings.Cut(caddyfile, "\n"); ok {
		return after
	}
	return caddyfile
}
