package testkit

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/twmb/franz-go/pkg/kgo"
)

// KafkaImage is the broker of the tests; the same tag and digest as the kafka service of docker-compose.yml:
// change both together.
const KafkaImage = "apache/kafka:4.4.0@sha256:833b867a9585a141da455dc2b57431c65cbccb27f11c91f694444cca9f777e0f"

// kafkaStart is where the container waits for its start script: the advertised listener needs the host
// port, which is known only once the container runs.
const kafkaStart = "/tmp/dticket-start.sh"

// StartKafka starts a single KRaft node (broker + controller, auto topic creation off, RF 1 internal
// topics, no initial rebalance delay) and returns its bootstrap address (host:port).
func StartKafka(t testing.TB) (brokers string) {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        KafkaImage,
			ExposedPorts: []string{"9092/tcp"},
			Entrypoint:   []string{"bash", "-c", "while [ ! -f " + kafkaStart + " ]; do sleep 0.1; done; . " + kafkaStart},
			Env: map[string]string{
				"KAFKA_NODE_ID":                                          "1",
				"KAFKA_PROCESS_ROLES":                                    "broker,controller",
				"KAFKA_LISTENERS":                                        "EXTERNAL://:9092,PLAINTEXT://:19092,CONTROLLER://:9093",
				"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":                   "EXTERNAL:PLAINTEXT,PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT",
				"KAFKA_INTER_BROKER_LISTENER_NAME":                       "PLAINTEXT",
				"KAFKA_CONTROLLER_LISTENER_NAMES":                        "CONTROLLER",
				"KAFKA_CONTROLLER_QUORUM_VOTERS":                         "1@localhost:9093",
				"KAFKA_AUTO_CREATE_TOPICS_ENABLE":                        "false",
				"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR":                 "1",
				"KAFKA_TRANSACTION_STATE_LOG_REPLICATION_FACTOR":         "1",
				"KAFKA_TRANSACTION_STATE_LOG_MIN_ISR":                    "1",
				"KAFKA_SHARE_COORDINATOR_STATE_TOPIC_REPLICATION_FACTOR": "1",
				"KAFKA_SHARE_COORDINATOR_STATE_TOPIC_MIN_ISR":            "1",
				"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS":                 "0",
				"KAFKA_NUM_PARTITIONS":                                   "1",
			},
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start kafka: %v", err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatalf("kafka host: %v", err)
	}
	port, err := c.MappedPort(ctx, "9092/tcp")
	if err != nil {
		t.Fatalf("kafka port: %v", err)
	}
	brokers = fmt.Sprintf("%s:%s", host, port.Port())
	script := fmt.Sprintf("export KAFKA_ADVERTISED_LISTENERS=EXTERNAL://%s,PLAINTEXT://localhost:19092\n"+
		"exec /__cacert_entrypoint.sh /etc/kafka/docker/run\n", brokers)
	if err := c.CopyToContainer(ctx, []byte(script), kafkaStart, 0o755); err != nil {
		t.Fatalf("kafka start script: %v", err)
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	if err != nil {
		t.Fatalf("kafka client: %v", err)
	}
	defer cl.Close()
	deadline := time.Now().Add(90 * time.Second)
	for {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = cl.Ping(pctx)
		cancel()
		if err == nil {
			return brokers
		}
		if time.Now().After(deadline) {
			t.Fatalf("kafka not ready: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
