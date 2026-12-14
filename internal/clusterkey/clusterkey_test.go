package clusterkey

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSealOpen(t *testing.T) {
	t.Parallel()
	k, err := Generate()
	require.NoError(t, err)
	require.NoError(t, k.Validate())

	sealed, err := k.Seal("secrets/value/db", []byte("hunter2"))
	require.NoError(t, err)
	assert.True(t, IsSealed(sealed))
	assert.NotContains(t, string(sealed), "hunter2")
	id, ok := SealedKeyID(sealed)
	assert.True(t, ok)
	assert.Equal(t, k.ID, id)

	plain, err := k.Open("secrets/value/db", sealed)
	require.NoError(t, err)
	assert.Equal(t, "hunter2", string(plain))

	// A sealed value moved to another record doesn't open.
	_, err = k.Open("secrets/value/other", sealed)
	assert.Error(t, err)

	// Another key doesn't open it.
	other, err := Generate()
	require.NoError(t, err)
	_, err = other.Open("secrets/value/db", sealed)
	assert.ErrorContains(t, err, "was sealed with cluster key "+k.ID)

	// Tampering is detected.
	tampered := append([]byte{}, sealed...)
	tampered[len(tampered)-2] ^= 1
	_, err = k.Open("secrets/value/db", tampered)
	assert.Error(t, err)

	_, err = k.Open("x", []byte("plain"))
	assert.ErrorIs(t, err, ErrNotSealed)
}

func TestSaveLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := Load(dir)
	assert.ErrorIs(t, err, ErrNoKey)

	k, err := Generate()
	require.NoError(t, err)
	require.NoError(t, Save(dir, k))

	fi, err := os.Stat(filepath.Join(dir, FileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	got, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, k, got)

	require.NoError(t, Remove(dir))
	_, err = Load(dir)
	assert.ErrorIs(t, err, ErrNoKey)
}

func TestHolder(t *testing.T) {
	t.Parallel()
	h := NewHolder()
	_, err := h.Get()
	assert.ErrorIs(t, err, ErrNoKey)
	_, err = h.Seal("r", []byte("v"))
	assert.ErrorIs(t, err, ErrNoKey)

	// Plain values read as they are, even without a key.
	v, err := h.Open("r", []byte("plain"))
	require.NoError(t, err)
	assert.Equal(t, "plain", string(v))

	k, err := Generate()
	require.NoError(t, err)
	h.Set(k)
	select {
	case <-h.Ready():
	default:
		t.Fatal("Ready isn't closed after Set")
	}
	sealed, err := h.Seal("r", []byte("v"))
	require.NoError(t, err)
	v, err = h.Open("r", sealed)
	require.NoError(t, err)
	assert.Equal(t, "v", string(v))
}
