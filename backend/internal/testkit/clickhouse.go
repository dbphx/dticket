package testkit

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// ClickHouseImage is the ClickHouse of the tests: the same tag and digest as the clickhouse service of
// docker-compose.yml (the 26.8 LTS line): change both together.
const ClickHouseImage = "clickhouse/clickhouse-server:26.8.54.12-alpine@sha256:08372f83b493d1405bd3d39e7a4881f38c27b11e581b41bbfc8ad606ec6e4818"

// ClickHouse is a started test server. Stop and Start keep its data and its address, so a test can take the
// store away and give it back: Addr is a local forwarder to the container's native port (Docker gives a
// restarted container another host port).
type ClickHouse struct {
	Addr     string // host:port of the native protocol
	Username string
	Password string
	c        testcontainers.Container
}

// StartClickHouse starts one ClickHouse node with a user that may create databases.
func StartClickHouse(t testing.TB) *ClickHouse {
	t.Helper()
	ctx := context.Background()
	ch := &ClickHouse{Username: "eventlog", Password: "eventlog-test"}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        ClickHouseImage,
			ExposedPorts: []string{"9000/tcp"},
			Env: map[string]string{"CLICKHOUSE_USER": ch.Username, "CLICKHOUSE_PASSWORD": ch.Password,
				"CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "0"},
			WaitingFor: wait.ForListeningPort("9000/tcp").WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
	ch.c = c
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("forwarder: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	ch.Addr = l.Addr().String()
	go ch.forward(l)
	return ch
}

// forward pipes every connection of l to the container's native port as it is mapped right now; with the
// container stopped the connection is closed at once.
func (ch *ClickHouse) forward(l net.Listener) {
	for {
		in, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer in.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			endpoint, err := ch.c.PortEndpoint(ctx, "9000/tcp", "")
			if err != nil {
				return
			}
			out, err := (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
			if err != nil {
				return
			}
			defer out.Close()
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			_, _ = io.Copy(in, out)
		}()
	}
}

// Stop stops the server (its connections break, new ones are closed at once); its data stays.
func (ch *ClickHouse) Stop(t testing.TB) {
	t.Helper()
	d := 10 * time.Second
	if err := ch.c.Stop(context.Background(), &d); err != nil {
		t.Fatalf("stop clickhouse: %v", err)
	}
}

// Start starts the stopped server again; Addr reaches it as before.
func (ch *ClickHouse) Start(t testing.TB) {
	t.Helper()
	if err := ch.c.Start(context.Background()); err != nil {
		t.Fatalf("start clickhouse: %v", err)
	}
}
