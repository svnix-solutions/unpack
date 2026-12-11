package stats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// RetentionNamespace and RetentionKey locate the cluster-wide retention setting in the cluster store.
const (
	RetentionNamespace = "metrics"
	RetentionKey       = "retention"
)

const (
	day = 24 * time.Hour

	MinSamplesRetention = time.Hour
	MaxSamplesRetention = day
	MinMinutesRetention = day
	MaxMinutesRetention = 30 * day
)

// DefaultRetention keeps 6 hours of samples and 7 days of minutes.
var DefaultRetention = Retention{Samples: 6 * time.Hour, Minutes: 7 * day}

// Retention is how long machines keep metrics.
type Retention struct {
	Samples time.Duration
	Minutes time.Duration
}

// Validate checks the bounds: samples 1 to 24 hours, minutes 1 to 30 days and not shorter than samples.
func (r Retention) Validate() error {
	if r.Samples < MinSamplesRetention || r.Samples > MaxSamplesRetention {
		return fmt.Errorf("samples retention must be between 1 and 24 hours, got %s", r.Samples)
	}
	if r.Minutes < MinMinutesRetention || r.Minutes > MaxMinutesRetention {
		return fmt.Errorf("minutes retention must be between 1 and 30 days, got %s", r.Minutes)
	}
	if r.Minutes < r.Samples {
		return errors.New("minutes retention must not be shorter than samples retention")
	}
	return nil
}

type retentionJSON struct {
	SamplesSeconds int64 `json:"samples_seconds"`
	MinutesSeconds int64 `json:"minutes_seconds"`
}

// SettingsStore is where the retention setting is kept: the cluster store, so every machine sees the same value.
type SettingsStore interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
}

// loadRetention reads the retention setting, or the default if it isn't set.
func loadRetention(ctx context.Context, s SettingsStore) (Retention, error) {
	rec, err := s.Get(ctx, RetentionKey)
	if errors.Is(err, store.ErrKeyNotFound) {
		return DefaultRetention, nil
	}
	if err != nil {
		return Retention{}, err
	}
	var j retentionJSON
	if err = json.Unmarshal(rec.Value, &j); err != nil {
		return Retention{}, fmt.Errorf("parse metrics retention: %w", err)
	}
	r := Retention{
		Samples: time.Duration(j.SamplesSeconds) * time.Second,
		Minutes: time.Duration(j.MinutesSeconds) * time.Second,
	}
	if err = r.Validate(); err != nil {
		return Retention{}, fmt.Errorf("stored metrics retention: %w", err)
	}
	return r, nil
}

func saveRetention(ctx context.Context, s SettingsStore, r Retention) error {
	b, err := json.Marshal(retentionJSON{
		SamplesSeconds: int64(r.Samples / time.Second),
		MinutesSeconds: int64(r.Minutes / time.Second),
	})
	if err != nil {
		return err
	}
	return s.Put(ctx, RetentionKey, b)
}
