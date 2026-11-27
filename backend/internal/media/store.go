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

// Store is the object store as the media flow uses it (S3 API: SeaweedFS in dev, AWS S3 in production). Two
// buckets: the upload bucket (private; the browser's presigned PUT lands there, the job reads and deletes it)
// and the media bucket (processed objects only; read by the CDN). Nothing depends on a particular S3 server.
type Store interface {
	// PresignUpload signs a PUT of exactly size bytes of contentType to key in the upload bucket, valid for ttl.
	// The URL is for the browser (the public endpoint); headers are the ones the browser must send as signed
	// (Content-Length is signed too and set by the browser from the body).
	PresignUpload(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (string, map[string]string, error)
	// StatUpload is the size of an uploaded object (ErrNoObject when missing).
	StatUpload(ctx context.Context, key string) (int64, error)
	// GetUpload reads an uploaded object; more than max bytes is an error.
	GetUpload(ctx context.Context, key string, max int64) ([]byte, error)
	// DeleteUpload removes an uploaded object (missing is fine).
	DeleteUpload(ctx context.Context, key string) error
	// PutMedia stores a processed object in the media bucket.
	PutMedia(ctx context.Context, key string, data []byte, contentType, cacheControl string) error
	// DeleteMedia removes a processed object from the media bucket (missing is fine).
	DeleteMedia(ctx context.Context, key string) error
}

// StoreConfig is the S3 configuration (api.Config S3_*).
type StoreConfig struct {
	Endpoint       string // api → store, host:port (dev s3:8333 / localhost:9000; s3.<region>.amazonaws.com)
	PublicEndpoint string // browser → store, an http(s) origin (presigned PUT URLs); default: Endpoint
	Region         string
	AccessKey      string
	SecretKey      string
	UseSSL         bool
	Bucket         string // media bucket (S3_BUCKET): processed objects, public through the CDN
	UploadBucket   string // upload bucket (S3_UPLOAD_BUCKET): raw uploads, private
}

// S3Store implements Store with minio-go. Two clients: one talks to the store, the other only signs URLs for
// the browser's host (a SigV4 signature covers the Host header). Region is fixed, so signing makes no request.
type S3Store struct {
	api, signer          *minio.Client
	bucket, uploadBucket string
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
	if c.Bucket == "" || c.UploadBucket == "" || c.Bucket == c.UploadBucket {
		return nil, fmt.Errorf("s3: media bucket %q and upload bucket %q must be set and differ", c.Bucket, c.UploadBucket)
	}
	return &S3Store{api: api, signer: signer, bucket: c.Bucket, uploadBucket: c.UploadBucket}, nil
}

func (s *S3Store) PresignUpload(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (string, map[string]string, error) {
	h := http.Header{}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	u, err := s.signer.PresignHeader(ctx, http.MethodPut, s.uploadBucket, key, ttl, nil, h)
	if err != nil {
		return "", nil, err
	}
	return u.String(), map[string]string{"Content-Type": contentType}, nil
}

func noObject(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return code == "NoSuchKey" || code == "NotFound"
}

func (s *S3Store) StatUpload(ctx context.Context, key string) (int64, error) {
	info, err := s.api.StatObject(ctx, s.uploadBucket, key, minio.StatObjectOptions{})
	if err != nil {
		if noObject(err) {
			return 0, ErrNoObject
		}
		return 0, err
	}
	return info.Size, nil
}

func (s *S3Store) GetUpload(ctx context.Context, key string, max int64) ([]byte, error) {
	o, err := s.api.GetObject(ctx, s.uploadBucket, key, minio.GetObjectOptions{})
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

func (s *S3Store) PutMedia(ctx context.Context, key string, data []byte, contentType, cacheControl string) error {
	_, err := s.api.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: contentType, CacheControl: cacheControl})
	return err
}

func (s *S3Store) DeleteUpload(ctx context.Context, key string) error {
	err := s.api.RemoveObject(ctx, s.uploadBucket, key, minio.RemoveObjectOptions{})
	if err != nil && noObject(err) {
		return nil
	}
	return err
}

func (s *S3Store) DeleteMedia(ctx context.Context, key string) error {
	err := s.api.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if err != nil && noObject(err) {
		return nil
	}
	return err
}

// trimSlash drops a trailing slash of a base URL.
func trimSlash(s string) string { return strings.TrimRight(s, "/") }
