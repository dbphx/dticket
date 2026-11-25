package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// ErrNoObject: the key does not exist in the bucket.
var ErrNoObject = errors.New("media: no such object")

// Store is the object store as the media flow uses it (S3 API: MinIO in dev, AWS S3 in production).
type Store interface {
	// PresignPut signs a PUT of exactly size bytes of contentType to key, valid for ttl. The URL is for the
	// browser (the public endpoint); headers are the ones the browser must send as signed (Content-Length is
	// signed too and set by the browser from the body).
	PresignPut(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (string, map[string]string, error)
	Stat(ctx context.Context, key string) (int64, error)
	// Get reads the object; more than max bytes is an error.
	Get(ctx context.Context, key string, max int64) ([]byte, error)
	Put(ctx context.Context, key string, data []byte, contentType, cacheControl string) error
	Delete(ctx context.Context, key string) error
}

// StoreConfig is the S3 configuration (api.Config S3_*).
type StoreConfig struct {
	Endpoint       string // api → store, host:port (dev minio:9000 / localhost:9000; s3.<region>.amazonaws.com)
	PublicEndpoint string // browser → store, an http(s) origin (presigned PUT URLs); default: Endpoint
	Region         string
	AccessKey      string
	SecretKey      string
	UseSSL         bool
	Bucket         string
}

// S3Store implements Store with minio-go. Two clients: one talks to the store, the other only signs URLs for
// the browser's host (a SigV4 signature covers the Host header). Region is fixed, so signing makes no request.
type S3Store struct {
	api, signer *minio.Client
	bucket      string
}

var _ Store = (*S3Store)(nil)

func NewS3Store(c StoreConfig) (*S3Store, error) {
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	creds := credentials.NewStaticV4(c.AccessKey, c.SecretKey, "")
	api, err := minio.New(c.Endpoint, &minio.Options{Creds: creds, Secure: c.UseSSL, Region: c.Region})
	if err != nil {
		return nil, fmt.Errorf("s3 client: %w", err)
	}
	signer := api
	if c.PublicEndpoint != "" {
		u, err := url.Parse(c.PublicEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("S3_PUBLIC_ENDPOINT: %q is not an http(s) origin", c.PublicEndpoint)
		}
		if signer, err = minio.New(u.Host, &minio.Options{Creds: creds, Secure: u.Scheme == "https", Region: c.Region}); err != nil {
			return nil, fmt.Errorf("s3 signer: %w", err)
		}
	}
	return &S3Store{api: api, signer: signer, bucket: c.Bucket}, nil
}

func (s *S3Store) PresignPut(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (string, map[string]string, error) {
	h := http.Header{}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	u, err := s.signer.PresignHeader(ctx, http.MethodPut, s.bucket, key, ttl, nil, h)
	if err != nil {
		return "", nil, err
	}
	return u.String(), map[string]string{"Content-Type": contentType}, nil
}

func noObject(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return code == "NoSuchKey" || code == "NotFound"
}

func (s *S3Store) Stat(ctx context.Context, key string) (int64, error) {
	info, err := s.api.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if noObject(err) {
			return 0, ErrNoObject
		}
		return 0, err
	}
	return info.Size, nil
}

func (s *S3Store) Get(ctx context.Context, key string, max int64) ([]byte, error) {
	o, err := s.api.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer o.Close()
	b, err := io.ReadAll(io.LimitReader(o, max+1))
	if err != nil {
		if noObject(err) {
			return nil, ErrNoObject
		}
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errTooLarge
	}
	return b, nil
}

func (s *S3Store) Put(ctx context.Context, key string, data []byte, contentType, cacheControl string) error {
	_, err := s.api.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType, CacheControl: cacheControl})
	return err
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	err := s.api.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if err != nil && noObject(err) {
		return nil
	}
	return err
}

// EnsureBucket creates the bucket when missing (tests; dev uses infra/minio/init.sh).
func (s *S3Store) EnsureBucket(ctx context.Context) error {
	ok, err := s.api.BucketExists(ctx, s.bucket)
	if err != nil || ok {
		return err
	}
	return s.api.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
}

// trimSlash drops a trailing slash of a base URL.
func trimSlash(s string) string { return strings.TrimRight(s, "/") }
