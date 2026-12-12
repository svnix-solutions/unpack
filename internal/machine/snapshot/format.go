// Package snapshot takes snapshots of local Docker volumes and restores them.
//
// A snapshot is one file: a tar of the volume's contents, compressed with zstd and encrypted with age. It's written
// and read in one pass, so nothing is staged on disk, and it can be restored without Unpack:
//
//	age -d -i key.txt FILE | zstd -d | tar -x -C DIR
package snapshot

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

// FormatVersion is the snapshot file format: tar, then zstd, then age.
const FormatVersion = 1

// Extension is the file name extension of a snapshot.
const Extension = ".tar.zst.age"

// packStats counts what pack read.
type packStats struct {
	// Bytes of file contents read from the volume.
	ReadBytes atomic.Uint64
	Files     atomic.Uint64
}

// pack writes the contents of dir to w as a snapshot encrypted to recipient. dir itself isn't in the archive, only
// what's in it. Sockets are skipped; device files are kept as entries. Extended attributes aren't kept.
func pack(ctx context.Context, dir string, recipient age.Recipient, w io.Writer, stats *packStats) error {
	ew, err := age.Encrypt(w, recipient)
	if err != nil {
		return fmt.Errorf("start encryption: %w", err)
	}
	zw, err := zstd.NewWriter(ew, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return fmt.Errorf("start compression: %w", err)
	}
	tw := tar.NewWriter(zw)

	// Hard links: the first path seen for an inode is stored as a file, the others as links to it.
	type inode struct{ dev, ino uint64 }
	seen := map[inode]string{}
	buf := make([]byte, 256<<10)

	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSocket != 0 {
			return nil
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		// The volume's own directory is "./", so its owner and mode are restored too.
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if rel == "." {
			hdr.Name = "./"
		}
		// Numeric owners only: names on this machine mean nothing in the containers.
		hdr.Uname, hdr.Gname = "", ""
		hdr.Format = tar.FormatPAX
		if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() && st.Nlink > 1 {
			key := inode{uint64(st.Dev), uint64(st.Ino)} //nolint:unconvert // types differ between platforms
			if first, ok := seen[key]; ok {
				hdr.Typeflag = tar.TypeLink
				hdr.Linkname = first
				hdr.Size = 0
				return tw.WriteHeader(hdr)
			}
			seen[key] = hdr.Name
		}
		if err = tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		// A file that grows while it's copied (a live snapshot) is cut at the size in its header.
		n, err := io.CopyBuffer(tw, io.LimitReader(f, hdr.Size), buf)
		stats.ReadBytes.Add(uint64(n))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if n < hdr.Size {
			// It shrank: pad with zeros so the archive stays valid.
			if _, err = io.CopyN(tw, zeroReader{}, hdr.Size-n); err != nil {
				return err
			}
		}
		stats.Files.Add(1)
		return nil
	})
	if err != nil {
		return err
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = zw.Close(); err != nil {
		return err
	}
	return ew.Close()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// unpack extracts a snapshot read from r into dir, which should be empty. Nothing is written outside dir, whatever
// the archive's paths and links say.
func unpack(ctx context.Context, r io.Reader, identity age.Identity, dir string, written *atomic.Uint64) error {
	dr, err := age.Decrypt(r, identity)
	if err != nil {
		return fmt.Errorf("decrypt: %w", err)
	}
	zr, err := zstd.NewReader(dr)
	if err != nil {
		return fmt.Errorf("decompress: %w", err)
	}
	defer zr.Close()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	// Directory times are set last, since adding to a directory changes them.
	type dirTimes struct {
		name   string
		mtime  time.Time
		access time.Time
	}
	var dirs []dirTimes
	tr := tar.NewReader(zr)
	buf := make([]byte, 256<<10)
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		name := path.Clean(hdr.Name)
		if name == "." && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("archive entry %q isn't a directory", hdr.Name)
		}
		if name != "." && !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("archive entry %q is outside the volume", hdr.Name)
		}
		name = filepath.FromSlash(name)
		mode := fs.FileMode(hdr.Mode).Perm() | fs.FileMode(hdr.Mode)&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)
		if parent := filepath.Dir(name); parent != "." {
			if err = root.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			// The volume's own directory, ".", exists already.
			if name != "." {
				if err = root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
					return err
				}
			}
			dirs = append(dirs, dirTimes{name, hdr.ModTime, hdr.AccessTime})
		case tar.TypeReg:
			f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			n, err := io.CopyBuffer(f, tr, buf)
			written.Add(uint64(n))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		case tar.TypeSymlink:
			if err = root.Symlink(hdr.Linkname, name); err != nil {
				return err
			}
		case tar.TypeLink:
			target := path.Clean(hdr.Linkname)
			if !filepath.IsLocal(filepath.FromSlash(target)) {
				return fmt.Errorf("hard link %q points outside the volume", hdr.Name)
			}
			if err = root.Link(filepath.FromSlash(target), name); err != nil {
				return err
			}
			continue
		default:
			// Devices and FIFOs can't be created inside a root safely; volumes rarely hold them.
			continue
		}

		if err = root.Lchown(name, hdr.Uid, hdr.Gid); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeSymlink {
			continue
		}
		// After chown, which clears setuid and setgid bits.
		if err = root.Chmod(name, mode); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			if err = root.Chtimes(name, accessTime(hdr), hdr.ModTime); err != nil {
				return err
			}
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		atime := d.access
		if atime.IsZero() {
			atime = d.mtime
		}
		if err = root.Chtimes(d.name, atime, d.mtime); err != nil {
			return err
		}
	}
	return nil
}

func accessTime(hdr *tar.Header) time.Time {
	if hdr.AccessTime.IsZero() {
		return hdr.ModTime
	}
	return hdr.AccessTime
}
