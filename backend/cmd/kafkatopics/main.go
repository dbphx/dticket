// Command kafkatopics manages the Kafka topics of the dticket services (plan services-split, "Kafka
// topics"). Brokers: -brokers, else KAFKA_BROKERS, else 127.0.0.1:19092.
//
//	kafkatopics ensure [-env development|production]   create / repair every topic of kafkax.Topics (idempotent;
//	                                                   the compose one-shot kafka-init). -env defaults to APP_ENV.
//	kafkatopics list                                   the topics with partitions and cleanup policy
//	kafkatopics dlq-replay -group <g> [-offset N]      re-publish dticket.dlq.<g>.v1 to the original topics
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/kafkax"
)

const usage = "usage: kafkatopics ensure [-env E] | list | dlq-replay -group G [-offset N]  (common: -brokers host:port,...)"

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "kafkatopics:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	brokersFlag := fs.String("brokers", os.Getenv("KAFKA_BROKERS"), "comma list of host:port (default KAFKA_BROKERS, else 127.0.0.1:19092)")
	env := fs.String("env", os.Getenv("APP_ENV"), "ensure: production gets the prod layout (partitions, RF 3, min.insync.replicas=2)")
	group := fs.String("group", "", "dlq-replay: the consumer group")
	offset := fs.Int64("offset", -1, "dlq-replay: first DLQ offset to replay (each partition; -1 = the start)")
	wait := fs.Duration("wait", 60*time.Second, "how long to wait for a broker to answer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	brokers, err := kafkax.ParseBrokers(*brokersFlag)
	if err != nil {
		return fmt.Errorf("brokers: %w", err)
	}
	sec, err := kafkax.SecurityFromEnv(envMap())
	if err != nil {
		return err
	}
	secOpts, err := sec.Opts()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	switch cmd {
	case "ensure", "list":
	case "dlq-replay":
		if *group == "" {
			return errors.New("dlq-replay needs -group")
		}
	default:
		return errors.New(usage)
	}

	cl, err := kgo.NewClient(append(secOpts, kgo.SeedBrokers(brokers...))...)
	if err != nil {
		return err
	}
	defer cl.Close()
	if err := waitBroker(ctx, cl, *wait); err != nil {
		return err
	}
	adm := kadm.NewClient(cl)

	switch cmd {
	case "ensure":
		changes, err := kafkax.EnsureTopicsReport(ctx, adm, *env, kafkax.Topics)
		for _, c := range changes {
			fmt.Println(c)
		}
		if err != nil {
			return err
		}
		fmt.Printf("topics ensured: %d topics, %d changes (env %q)\n", len(kafkax.Topics), len(changes), *env)
		return nil
	case "list":
		return list(ctx, adm)
	default:
		n, err := kafkax.ReplayDLQ(ctx, brokers, sec, *group, *offset, log)
		if err != nil {
			return err
		}
		fmt.Printf("replayed %d records of %s\n", n, kafkax.DLQTopic(*group))
		return nil
	}
}

// envMap is the KAFKA_* security environment (KAFKA_TLS, KAFKA_CA_FILE, KAFKA_SASL_*).
func envMap() map[string]string {
	m := map[string]string{}
	for _, k := range []string{"KAFKA_TLS", "KAFKA_CA_FILE", "KAFKA_SASL_MECHANISM", "KAFKA_SASL_USERNAME", "KAFKA_SASL_PASSWORD"} {
		m[k] = os.Getenv(k)
	}
	return m
}

// waitBroker pings until a broker answers or d passes (kafka-init starts once the broker is healthy, a host
// run may race it).
func waitBroker(ctx context.Context, cl *kgo.Client, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := cl.Ping(pctx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("no broker answered: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func list(ctx context.Context, adm *kadm.Client) error {
	details, err := adm.ListTopics(ctx)
	if err != nil {
		return err
	}
	names := details.Names()
	sort.Strings(names)
	policy := map[string]string{}
	if len(names) > 0 {
		cfgs, err := adm.DescribeTopicConfigs(ctx, names...)
		if err != nil {
			return err
		}
		for _, rc := range cfgs {
			for _, c := range rc.Configs {
				if c.Key == "cleanup.policy" && c.Value != nil {
					policy[rc.Name] = *c.Value
				}
			}
		}
	}
	for _, n := range names {
		fmt.Printf("%-45s partitions=%-3d %s\n", n, len(details[n].Partitions), policy[n])
	}
	return nil
}
