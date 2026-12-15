package caddyconfig

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Service provides methods to interact with the Caddy configuration on the machine.
type Service struct {
	configDir               string
	mu                      sync.RWMutex
	lastReconciliationError error

	// admin is the local Caddy's admin API, and httpsAddr where it serves HTTPS, for the certificate status.
	admin     *CaddyAdminClient
	httpsAddr string
	// logs follows the local Caddy container's logs, nil if they can't be read.
	logs     LogSource
	attempts attempts
	stopLogs context.CancelFunc
	// caddyContainer is the running local Caddy container, empty if none; modules lists its Caddy modules.
	caddyContainer string
	modules        ModuleLister
	moduleCache    moduleCache
}

// SetModuleLister sets how the Caddy container's modules are read, to report its DNS providers.
func (s *Service) SetModuleLister(l ModuleLister) {
	s.modules = l
}

// DNSProviders returns the DNS providers the local running Caddy includes. known is false when Caddy isn't running
// here or its modules couldn't be read.
func (s *Service) DNSProviders(ctx context.Context) (providers []string, known bool) {
	s.mu.RLock()
	id := s.caddyContainer
	s.mu.RUnlock()
	if id == "" || s.modules == nil {
		return nil, false
	}
	mods, err := s.moduleCache.get(ctx, s.modules, id)
	if err != nil {
		return nil, false
	}
	return dnsProvidersIn(mods), true
}

// NewService creates a new Service instance with the specified Caddy configuration directory.
func NewService(configDir string) *Service {
	return &Service{configDir: configDir, httpsAddr: "127.0.0.1:443", attempts: attempts{byHost: map[string]*attempt{}}}
}

// SetCertificateSources sets where the certificate status comes from: the local Caddy's admin socket and the logs of
// its container.
func (s *Service) SetCertificateSources(adminSock string, logs LogSource) {
	s.admin = NewCaddyAdminClient(adminSock)
	s.logs = logs
}

// Caddyfile retrieves the saved Caddyfile from the machine's config directory. The saved file may differ from the
// running configuration if Caddy accepted a load but the subsequent write failed.
func (s *Service) Caddyfile() (string, time.Time, error) {
	path := filepath.Join(s.configDir, "Caddyfile")
	content, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read Caddyfile from file '%s': %w", path, err)
	}

	// Get the file modification time.
	fileInfo, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("get Caddyfile file info '%s': %w", path, err)
	}

	return string(content), fileInfo.ModTime(), nil
}

// LastReconciliationError reports the most recent unsuccessful controller attempt, if any. A successful attempt
// clears it. An empty value does not prove that Caddy has loaded the saved Caddyfile.
func (s *Service) LastReconciliationError() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastReconciliationError
}

func (s *Service) setReconciliationResult(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReconciliationError = err
}
