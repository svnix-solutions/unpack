package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// partSize is the size of each part of a multipart upload. A stream of unknown length is held in memory one part at
// a time, and S3 allows 10,000 parts, so the largest snapshot is about 320 GB.
const partSize = 32 << 20

// objectStore is where snapshot files and their manifests are kept.
type objectStore interface {
	put(ctx context.Context, key string, r io.Reader, contentType string) error
	get(ctx context.Context, key string) (io.ReadCloser, error)
	// list returns the keys that start with prefix.
	list(ctx context.Context, prefix string) ([]string, error)
	remove(ctx context.Context, key string) error
	// key returns the full object key for a path under the target's prefix.
	key(p string) string
}

type s3Store struct {
	c      *minio.Client
	bucket string
	prefix string
}

func newS3Store(cfg *S3Config) (*s3Store, error) {
	c, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure: !cfg.Insecure,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, fmt.Errorf("S3 client: %w", err)
	}
	return &s3Store{c: c, bucket: cfg.Bucket, prefix: strings.Trim(cfg.Prefix, "/")}, nil
}

func (s *s3Store) key(p string) string {
	if s.prefix == "" {
		return p
	}
	return path.Join(s.prefix, p)
}

func (s *s3Store) put(ctx context.Context, key string, r io.Reader, contentType string) error {
	// NumThreads 1: one part buffer in memory at a time.
	_, err := s.c.PutObject(ctx, s.bucket, key, r, -1, minio.PutObjectOptions{
		ContentType: contentType, PartSize: partSize, NumThreads: 1,
	})
	if err != nil {
		return fmt.Errorf("upload %s: %w", key, err)
	}
	return nil
}

func (s *s3Store) get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.c.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", key, err)
	}
	// GetObject is lazy: Stat finds a missing object now rather than on the first read.
	if _, err = obj.Stat(); err != nil {
		obj.Close()
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil, fmt.Errorf("%s: %w", key, errNotFound)
		}
		return nil, fmt.Errorf("download %s: %w", key, err)
	}
	return obj, nil
}

func (s *s3Store) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	for obj := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("list %s: %w", prefix, obj.Err)
		}
		keys = append(keys, obj.Key)
	}
	return keys, nil
}

func (s *s3Store) remove(ctx context.Context, key string) error {
	if err := s.c.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("delete %s: %w", key, err)
	}
	return nil
}

var errNotFound = errors.New("not found")
