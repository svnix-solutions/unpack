// Package sealing decides when values written to the cluster store are sealed with the cluster key, and opens them.
//
// A value can only be sealed once every machine in the cluster holds the same key: a machine without it couldn't read
// the value. Each machine records the ID of the key it holds in the cluster store. Until every machine has done so,
// for example while a cluster is upgraded one machine at a time, credentials are written as they were before, and
// secrets can't be stored.
package sealing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/internal/clusterkey"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

const (
	// Namespace is the cluster store namespace that records which key each machine holds.
	Namespace = "clusterkey"
	// holderPrefix starts the key of each machine's record: holder/<machine ID> holds the key ID.
	holderPrefix = "holder/"
	// statusTTL is how long a computed status is reused.
	statusTTL = 10 * time.Second
)

// ErrNotReady is returned by SealRequired when some machines don't hold the cluster key yet.
var ErrNotReady = errors.New("not every machine holds the cluster key yet")

// Member is a machine in the cluster.
type Member struct {
	ID   string
	Name string
}

// Store is the part of the cluster store keyspace that sealing uses.
type Store interface {
	Put(ctx context.Context, key string, value []byte) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Status is whether values can be sealed.
type Status struct {
	// Ready is true when every machine holds this machine's key.
	Ready bool
	// KeyID is the ID of this machine's key, or empty if it has none.
	KeyID string
	// Waiting lists the machines that don't hold the key, by name.
	Waiting []string
}

// Sealer seals and opens values in the cluster store.
type Sealer interface {
	// Seal seals plaintext for the record once every machine holds the cluster key. Until then, it returns plaintext
	// as it is.
	Seal(ctx context.Context, record string, plaintext []byte) ([]byte, error)
	// Open returns the plaintext of a sealed value, or the value as it is if it isn't sealed.
	Open(record string, value []byte) ([]byte, error)
}

// Plain is a Sealer that never seals, for tests and for components that run without a cluster.
var Plain Sealer = plain{}

type plain struct{}

func (plain) Seal(_ context.Context, _ string, p []byte) ([]byte, error) { return p, nil }
func (plain) Open(_ string, v []byte) ([]byte, error) {
	if clusterkey.IsSealed(v) {
		return nil, clusterkey.ErrNoKey
	}
	return v, nil
}

// Sealing is the Sealer for a machine.
type Sealing struct {
	key       *clusterkey.Holder
	store     Store
	members   func(ctx context.Context) ([]Member, error)
	machineID func() string
	now       func() time.Time

	mu     sync.Mutex
	status Status
	at     time.Time
}

var _ Sealer = (*Sealing)(nil)

// New returns the sealing for a machine. members lists every machine in the cluster, whatever its state.
func New(key *clusterkey.Holder, s Store, members func(ctx context.Context) ([]Member, error),
	machineID func() string,
) *Sealing {
	return &Sealing{key: key, store: s, members: members, machineID: machineID, now: time.Now}
}

// Key returns the machine's key holder.
func (s *Sealing) Key() *clusterkey.Holder {
	return s.key
}

// Publish records that this machine holds its key.
func (s *Sealing) Publish(ctx context.Context) error {
	k, err := s.key.Get()
	if err != nil {
		return err
	}
	id := s.machineID()
	if id == "" {
		return errors.New("the machine is not in a cluster")
	}
	if err = s.store.Put(ctx, holderPrefix+id, []byte(k.ID)); err != nil {
		return fmt.Errorf("record the cluster key holder: %w", err)
	}
	s.Invalidate()
	return nil
}

// Holders returns the key ID each machine recorded, by machine ID.
func (s *Sealing) Holders(ctx context.Context) (map[string]string, error) {
	recs, err := s.store.List(ctx, holderPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(recs))
	for _, r := range recs {
		out[r.Key[len(holderPrefix):]] = string(r.Value)
	}
	return out, nil
}

// Invalidate drops the cached status.
func (s *Sealing) Invalidate() {
	s.mu.Lock()
	s.at = time.Time{}
	s.mu.Unlock()
}

// Status reports whether every machine holds this machine's key.
func (s *Sealing) Status(ctx context.Context) (Status, error) {
	s.mu.Lock()
	if !s.at.IsZero() && s.now().Sub(s.at) < statusTTL {
		st := s.status
		s.mu.Unlock()
		return st, nil
	}
	s.mu.Unlock()

	st := Status{}
	k, err := s.key.Get()
	if err == nil {
		st.KeyID = k.ID
	}
	members, err := s.members(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("list machines: %w", err)
	}
	holders, err := s.Holders(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("list cluster key holders: %w", err)
	}
	for _, m := range members {
		if st.KeyID == "" || holders[m.ID] != st.KeyID {
			st.Waiting = append(st.Waiting, m.Name)
		}
	}
	slices.Sort(st.Waiting)
	st.Ready = st.KeyID != "" && len(members) > 0 && len(st.Waiting) == 0

	s.mu.Lock()
	s.status, s.at = st, s.now()
	s.mu.Unlock()
	return st, nil
}

// Seal seals plaintext once every machine holds the key, and returns it as it is until then.
func (s *Sealing) Seal(ctx context.Context, record string, plaintext []byte) ([]byte, error) {
	st, err := s.Status(ctx)
	if err != nil || !st.Ready {
		// Without a full view of the cluster, write the value so every machine can still read it.
		return plaintext, nil //nolint:nilerr
	}
	return s.key.Seal(record, plaintext)
}

// SealRequired seals plaintext, or fails with ErrNotReady while some machines don't hold the key.
func (s *Sealing) SealRequired(ctx context.Context, record string, plaintext []byte) ([]byte, error) {
	st, err := s.Status(ctx)
	if err != nil {
		return nil, err
	}
	if !st.Ready {
		if st.KeyID == "" {
			return nil, fmt.Errorf("%w: this machine doesn't have it", ErrNotReady)
		}
		return nil, fmt.Errorf("%w: waiting for %v", ErrNotReady, st.Waiting)
	}
	return s.key.Seal(record, plaintext)
}

// Open returns the plaintext of value.
func (s *Sealing) Open(record string, value []byte) ([]byte, error) {
	return s.key.Open(record, value)
}
