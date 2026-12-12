package snapshot

import (
	"archive/tar"
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	require.NoError(t, err)
	return id
}

func TestPackUnpackRoundTrip(t *testing.T) {
	src := t.TempDir()
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	write := func(name, content string, mode fs.FileMode) {
		p := filepath.Join(src, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), mode))
		require.NoError(t, os.Chmod(p, mode))
		require.NoError(t, os.Chtimes(p, mtime, mtime))
	}
	write("a.txt", "hello", 0o644)
	write("dir/b.bin", string(bytes.Repeat([]byte{1, 2, 3}, 100_000)), 0o600)
	write("dir/sub/exec.sh", "#!/bin/sh\n", 0o755)
	require.NoError(t, os.Mkdir(filepath.Join(src, "empty"), 0o750))
	require.NoError(t, os.Symlink("../a.txt", filepath.Join(src, "dir/link")))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(src, "abs-link")))
	require.NoError(t, os.Link(filepath.Join(src, "a.txt"), filepath.Join(src, "dir/hard.txt")))
	require.NoError(t, os.Chmod(src, 0o711))

	key := newKey(t)
	var out bytes.Buffer
	var stats packStats
	require.NoError(t, pack(context.Background(), src, key.Recipient(), &out, &stats))
	assert.Equal(t, uint64(5+300_000+10), stats.ReadBytes.Load(), "hard links are read once")
	assert.Less(t, out.Len(), 10_000, "repetitive content compresses")

	dst := t.TempDir()
	var written atomic.Uint64
	require.NoError(t, unpack(context.Background(), &out, key, dst, &written))
	assert.Equal(t, stats.ReadBytes.Load(), written.Load())

	for _, name := range []string{"a.txt", "dir/b.bin", "dir/sub/exec.sh"} {
		want, err := os.ReadFile(filepath.Join(src, name))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dst, name))
		require.NoError(t, err)
		assert.Equal(t, want, got, name)
		wi, _ := os.Stat(filepath.Join(src, name))
		gi, _ := os.Stat(filepath.Join(dst, name))
		assert.Equal(t, wi.Mode(), gi.Mode(), name)
		assert.True(t, gi.ModTime().Equal(mtime), "%s mtime %s", name, gi.ModTime())
	}
	link, err := os.Readlink(filepath.Join(dst, "dir/link"))
	require.NoError(t, err)
	assert.Equal(t, "../a.txt", link)
	link, err = os.Readlink(filepath.Join(dst, "abs-link"))
	require.NoError(t, err)
	assert.Equal(t, "/etc/passwd", link, "symlinks are kept as they are, even pointing outside")

	a, _ := os.Stat(filepath.Join(dst, "a.txt"))
	h, _ := os.Stat(filepath.Join(dst, "dir/hard.txt"))
	assert.True(t, os.SameFile(a, h), "hard links stay linked")

	e, err := os.Stat(filepath.Join(dst, "empty"))
	require.NoError(t, err)
	assert.Equal(t, fs.ModeDir|0o750, e.Mode())
	root, err := os.Stat(dst)
	require.NoError(t, err)
	assert.Equal(t, fs.ModeDir|0o711, root.Mode(), "the volume's own directory keeps its mode")
	if st, ok := root.Sys().(*syscall.Stat_t); ok {
		assert.Equal(t, uint32(os.Getuid()), st.Uid)
	}
}

func TestUnpackWrongKey(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "f"), []byte("x"), 0o644))
	var out bytes.Buffer
	require.NoError(t, pack(context.Background(), src, newKey(t).Recipient(), &out, &packStats{}))
	err := unpack(context.Background(), &out, newKey(t), t.TempDir(), &atomic.Uint64{})
	assert.ErrorContains(t, err, "decrypt")
}

// sealed encrypts and compresses a hand-made tar, as pack would.
func sealed(t *testing.T, key *age.X25519Identity, entries func(*tar.Writer)) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	ew, err := age.Encrypt(&out, key.Recipient())
	require.NoError(t, err)
	zw, err := zstd.NewWriter(ew)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	entries(tw)
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	require.NoError(t, ew.Close())
	return &out
}

func file(tw *tar.Writer, name, content string) {
	_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(content))
}

func TestUnpackStaysInside(t *testing.T) {
	key := newKey(t)
	cases := map[string]func(*tar.Writer){
		"dot-dot":  func(tw *tar.Writer) { file(tw, "../escaped", "x") },
		"absolute": func(tw *tar.Writer) { file(tw, "/tmp/escaped", "x") },
		"through a symlink": func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "out", Linkname: "..", Typeflag: tar.TypeSymlink})
			file(tw, "out/escaped", "x")
		},
		"hard link outside": func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "h", Linkname: "../secret", Typeflag: tar.TypeLink})
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dst := filepath.Join(parent, "vol")
			require.NoError(t, os.Mkdir(dst, 0o755))
			err := unpack(context.Background(), sealed(t, key, entries), key, dst, &atomic.Uint64{})
			require.Error(t, err)
			_, statErr := os.Stat(filepath.Join(parent, "escaped"))
			assert.ErrorIs(t, statErr, fs.ErrNotExist, "nothing is written outside the volume")
		})
	}
}
