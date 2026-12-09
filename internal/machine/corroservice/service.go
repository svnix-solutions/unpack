package corroservice

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/cenkalti/backoff/v4"
	"github.com/svnix-solutions/unpack/internal/corrosion"
)

type Service interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error
	// Cleanup tears down the underlying service resources.
	Cleanup(ctx context.Context) error
	Running() bool
}

// NewAPIClient creates a client for the API of the Corrosion service configured in dataDir.
func NewAPIClient(dataDir string) (*corrosion.APIClient, error) {
	configData, err := os.ReadFile(filepath.Join(dataDir, "config.toml"))
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}

	var config Config
	if err = toml.Unmarshal(configData, &config); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}

	corro, err := corrosion.NewAPIClient(config.API.Addr, config.API.Authz.BearerToken)
	if err != nil {
		return nil, fmt.Errorf("create corrosion API client: %w", err)
	}
	return corro, nil
}

// readyTimeout is how long WaitReady waits. It is generous because a fresh Corrosion container on a busy machine
// can take longer than 15s to start serving its API. readyAttemptTimeout bounds each check, so a Corrosion that
// accepts connections but doesn't answer can't stall the wait.
const (
	readyTimeout        = 60 * time.Second
	readyAttemptTimeout = 5 * time.Second
)

// WaitReady waits for the Corrosion service to be ready with the unpack schema applied.
func WaitReady(ctx context.Context, corro *corrosion.APIClient) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	// Corrosion starts serving the API before applying the schema. Query the cluster table with exponential backoff
	// to check if the unpack schema has been applied.
	var lastErr error
	checkReady := func() error {
		actx, cancel := context.WithTimeout(ctx, readyAttemptTimeout)
		defer cancel()
		rows, err := corro.QueryContext(actx, "SELECT 1 FROM cluster LIMIT 1")
		if err != nil {
			lastErr = fmt.Errorf("query cluster table: %w", err)
			return lastErr
		}
		defer rows.Close()

		return nil
	}

	b := backoff.NewExponentialBackOff(
		backoff.WithInitialInterval(50*time.Millisecond),
		backoff.WithMaxInterval(1*time.Second),
		backoff.WithMaxElapsedTime(0), // ctx ends the wait
	)
	if err := backoff.Retry(checkReady, backoff.WithContext(b, ctx)); err != nil {
		// On timeout the backoff returns only the context error: report why the last check failed instead.
		if lastErr != nil {
			err = lastErr
		}
		return fmt.Errorf("corrosion service did not become ready in %s: %w", readyTimeout, err)
	}
	return nil
}
