// Package testkit starts throwaway Postgres, Redis and S3 (SeaweedFS) containers for integration tests.
package testkit

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/dticket/backend/migrations"
)

// StartPG starts postgres:16-alpine, applies migrations and returns its URL.
func StartPG(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("pg url: %v", err)
	}
	if err := migrations.Up(ctx, url); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return url
}

// StartRedis starts redis:7-alpine with noeviction and returns its URL.
func StartRedis(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcredis.Run(ctx, "redis:7-alpine",
		testcontainers.WithCmdArgs("--maxmemory-policy", "noeviction"),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start redis: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	url, err := c.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("redis url: %v", err)
	}
	return url
}

// StartRedisStoppable is StartRedis plus a stop func that stops the container (Redis goes away; its
// port no longer accepts connections). The container is still terminated at cleanup.
func StartRedisStoppable(t testing.TB) (url string, stop func()) {
	t.Helper()
	ctx := context.Background()
	c, err := tcredis.Run(ctx, "redis:7-alpine",
		testcontainers.WithCmdArgs("--maxmemory-policy", "noeviction"),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start redis: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	url, err = c.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("redis url: %v", err)
	}
	return url, func() {
		if err := c.Stop(ctx, nil); err != nil {
			t.Fatalf("stop redis: %v", err)
		}
	}
}

// defaultS3Image is the S3 server of the tests unless S3_IMAGE is set; the same default is written in
// docker-compose.yml (${S3_IMAGE:-…}): change both together. SeaweedFS (Apache-2.0), tag and digest pinned.
const defaultS3Image = "chrislusf/seaweedfs:3.97@sha256:bb05d66d2963b1cc48073190781c3dd29e2c4c88a2ae2986bf58e38c86d89c6e"

// S3Image is S3_IMAGE, else defaultS3Image.
func S3Image() string {
	if v := strings.TrimSpace(os.Getenv("S3_IMAGE")); v != "" {
		return v
	}
	return defaultS3Image
}

// The buckets StartS3 creates: S3Bucket (media; anonymous GetObject, like the dev store) and S3UploadBucket
// (raw uploads; private).
const (
	S3Bucket       = "dticket-media-test"
	S3UploadBucket = "dticket-uploads-test"
)

// s3Identities is the SeaweedFS -s3.config of StartS3 (same shape as infra/s3/s3.json): the keys of the
// tests, and an anonymous identity that may only read objects of the media bucket.
const s3Identities = `{"identities":[
 {"name":"dticket-test","credentials":[{"accessKey":"dticket-test","secretKey":"dticket-test-secret"}],
  "actions":["Admin","Read","List","Tagging","Write"]},
 {"name":"anonymous","actions":["Read:` + S3Bucket + `"]}]}`

// StartS3 starts SeaweedFS (master, volume, filer and the S3 gateway in one container), creates S3Bucket and
// S3UploadBucket and returns its endpoint (host:port, plain http) and keys.
func StartS3(t testing.TB) (endpoint, accessKey, secretKey string) {
	t.Helper()
	ctx := context.Background()
	accessKey, secretKey = "dticket-test", "dticket-test-secret"
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        S3Image(),
			ExposedPorts: []string{"8333/tcp"},
			// not the image's entrypoint: it preallocates 1 GB volumes
			Entrypoint: []string{"weed"},
			Cmd: []string{"-logtostderr=true", "server", "-dir=/data", "-ip=127.0.0.1", "-ip.bind=0.0.0.0",
				"-volume.max=0", "-master.volumeSizeLimitMB=64", "-s3", "-s3.config=/etc/seaweedfs/s3.json"},
			Files: []testcontainers.ContainerFile{{Reader: strings.NewReader(s3Identities),
				ContainerFilePath: "/etc/seaweedfs/s3.json", FileMode: 0o644}},
			WaitingFor: wait.ForHTTP("/").WithPort("8333/tcp").WithStatusCodeMatcher(func(s int) bool { return s == 200 }).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start s3: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	if endpoint, err = c.PortEndpoint(ctx, "8333/tcp", ""); err != nil {
		t.Fatalf("s3 endpoint: %v", err)
	}
	cl, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatalf("s3 client: %v", err)
	}
	for _, b := range []string{S3Bucket, S3UploadBucket} {
		// the gateway answers before the filer is ready for writes: retry for a while
		var err error
		for i := 0; i < 60; i++ {
			if err = cl.MakeBucket(ctx, b, minio.MakeBucketOptions{}); err == nil {
				break
			}
			if code := minio.ToErrorResponse(err).Code; code == "BucketAlreadyOwnedByYou" || code == "BucketAlreadyExists" {
				err = nil
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("s3 bucket %s: %v", b, err)
		}
	}
	return endpoint, accessKey, secretKey
}
