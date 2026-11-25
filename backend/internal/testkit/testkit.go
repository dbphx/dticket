// Package testkit starts throwaway Postgres, Redis and MinIO containers for integration tests.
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
	tcminio "github.com/testcontainers/testcontainers-go/modules/minio"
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

// defaultMinioImage is the S3 server of the tests unless MINIO_IMAGE is set; the same default is written in
// docker-compose.yml (${MINIO_IMAGE:-…}): change both together. The upstream minio/minio images are no longer
// published; pgsty/minio is the maintained build of the same (AGPL) source, same CLI and environment.
const defaultMinioImage = "pgsty/minio:RELEASE.2026-08-04T00-00-00Z"

// MinioImage is MINIO_IMAGE, else defaultMinioImage.
func MinioImage() string {
	if v := strings.TrimSpace(os.Getenv("MINIO_IMAGE")); v != "" {
		return v
	}
	return defaultMinioImage
}

// MinioBucket is the bucket StartMinio creates.
const MinioBucket = "dticket-media-test"

// StartMinio starts MinIO, creates MinioBucket and returns its endpoint (host:port, plain http) and root keys.
func StartMinio(t testing.TB) (endpoint, accessKey, secretKey string) {
	t.Helper()
	ctx := context.Background()
	accessKey, secretKey = "dticket-test", "dticket-test-secret"
	c, err := tcminio.Run(ctx, MinioImage(), tcminio.WithUsername(accessKey), tcminio.WithPassword(secretKey))
	if err != nil {
		t.Fatalf("start minio: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	if endpoint, err = c.ConnectionString(ctx); err != nil {
		t.Fatalf("minio endpoint: %v", err)
	}
	cl, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatalf("minio client: %v", err)
	}
	if err := cl.MakeBucket(ctx, MinioBucket, minio.MakeBucketOptions{}); err != nil {
		t.Fatalf("minio bucket: %v", err)
	}
	return endpoint, accessKey, secretKey
}
