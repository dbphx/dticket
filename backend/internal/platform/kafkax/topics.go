package kafkax

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
)

// Topic is one row of the topic table (plan services-split, Global Constraints "Kafka topics").
type Topic struct {
	Name           string
	PartitionsDev  int32
	PartitionsProd int32
	// Config is the topic config both environments share (cleanup.policy, retention.ms, …). Prod adds
	// min.insync.replicas=2 (RF 3).
	Config map[string]string
}

const (
	retention7d = "604800000"  // 7 d
	retention30 = "2592000000" // 30 d
)

var (
	deleteWeek = map[string]string{"cleanup.policy": "delete", "retention.ms": retention7d}
	compact    = map[string]string{"cleanup.policy": "compact"}
)

// AuditTopic carries the audit records of platform/auditlog (key = the trace key: order id, else customer id,
// else request id). Its only consumer is the event log (group eventlog).
const AuditTopic = "dticket.log.audit.v1"

// DLQGroups are the consumer groups that move a failing record to their DLQ topic (Consumer groups table);
// the blocking groups (commerce.*-projection) have none.
var DLQGroups = []string{"ticketing", "notification", "waitingroom.orders", "waitingroom.availability", "catalog.availability", "commerce.saga-replies"}

// DLQTopic is the dead-letter topic of group.
func DLQTopic(group string) string { return "dticket.dlq." + group + ".v1" }

// DLQTopicConfig is the config of every DLQ topic (1 / 3 partitions, 30 d, delete).
func DLQTopicConfig(group string) Topic {
	return Topic{Name: DLQTopic(group), PartitionsDev: 1, PartitionsProd: 3,
		Config: map[string]string{"cleanup.policy": "delete", "retention.ms": retention30}}
}

// Topics is the topic table as data: every topic the services use, the DLQ topics included.
var Topics = func() []Topic {
	t := []Topic{
		{Name: "dticket.commerce.order.v1", PartitionsDev: 6, PartitionsProd: 12, Config: deleteWeek},
		{Name: "dticket.commerce.payment.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		{Name: "dticket.commerce.fulfilment.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		{Name: "dticket.commerce.availability.v1", PartitionsDev: 3, PartitionsProd: 6, Config: compact},
		{Name: "dticket.catalog.event-state.v1", PartitionsDev: 3, PartitionsProd: 6,
			Config: map[string]string{"cleanup.policy": "compact", "min.compaction.lag.ms": "3600000"}},
		{Name: "dticket.catalog.event.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		{Name: "dticket.identity.customer-state.v1", PartitionsDev: 3, PartitionsProd: 6, Config: compact},
		{Name: "dticket.ticketing.ticket.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		{Name: "dticket.notification.email.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		{Name: "dticket.waitingroom.session-state.v1", PartitionsDev: 3, PartitionsProd: 6, Config: compact},
		{Name: "dticket.waitingroom.revocation.v1", PartitionsDev: 3, PartitionsProd: 6, Config: deleteWeek},
		// the audit records of platform/auditlog (http, gateway, limit): produced directly, acks=1, lossy
		{Name: AuditTopic, PartitionsDev: 6, PartitionsProd: 12, Config: deleteWeek},
	}
	for _, g := range DLQGroups {
		t = append(t, DLQTopicConfig(g))
	}
	return t
}()

// IsProd reports whether env (APP_ENV) gets the prod layout: prod partition counts, RF 3,
// min.insync.replicas=2.
func IsProd(env string) bool {
	e := strings.ToLower(strings.TrimSpace(env))
	return e == "production" || e == "prod"
}

// layout is the partitions, RF and config of t in env.
func (t Topic) layout(env string) (partitions int32, rf int16, cfg map[string]string) {
	cfg = make(map[string]string, len(t.Config)+1)
	for k, v := range t.Config {
		cfg[k] = v
	}
	if IsProd(env) {
		cfg["min.insync.replicas"] = "2"
		return t.PartitionsProd, 3, cfg
	}
	return t.PartitionsDev, 1, cfg
}

// EnsureTopics creates the missing topics of Topics, raises partition counts that are below the table
// and sets drifted configs. It never deletes a topic, never lowers partitions (Kafka cannot) and never
// touches a config key outside the table. Running it twice changes nothing the second time.
func EnsureTopics(ctx context.Context, adm *kadm.Client, env string) error {
	_, err := EnsureTopicsReport(ctx, adm, env, Topics)
	return err
}

// EnsureTopicsReport is EnsureTopics over topics; changes lists what it did ("create t (p=6 rf=1)",
// "partitions t 3→6", "config t k=v"), empty when everything already matched.
func EnsureTopicsReport(ctx context.Context, adm *kadm.Client, env string, topics []Topic) (changes []string, err error) {
	names := make([]string, len(topics))
	for i, t := range topics {
		names[i] = t.Name
	}
	existing, err := adm.ListTopics(ctx, names...)
	if err != nil {
		return nil, fmt.Errorf("list topics: %w", err)
	}
	var present []string
	for _, t := range topics {
		p, rf, cfg := t.layout(env)
		d, ok := existing[t.Name]
		if ok && d.Err == nil {
			present = append(present, t.Name)
			if have := int32(len(d.Partitions)); have < p {
				resp, err := adm.UpdatePartitions(ctx, int(p), t.Name)
				if err == nil {
					err = resp.Error()
				}
				if err != nil {
					return changes, fmt.Errorf("partitions %s: %w", t.Name, err)
				}
				changes = append(changes, fmt.Sprintf("partitions %s %d→%d", t.Name, have, p))
			}
			continue
		}
		if ok && !errors.Is(d.Err, kerr.UnknownTopicOrPartition) {
			return changes, fmt.Errorf("describe %s: %w", t.Name, d.Err)
		}
		cp := make(map[string]*string, len(cfg))
		for k, v := range cfg {
			cp[k] = &v
		}
		resp, err := adm.CreateTopic(ctx, p, rf, cp, t.Name)
		if err == nil {
			err = resp.Err
		}
		if errors.Is(err, kerr.TopicAlreadyExists) { // created by a concurrent run since ListTopics
			continue
		}
		if err != nil {
			return changes, fmt.Errorf("create %s: %w", t.Name, err)
		}
		changes = append(changes, fmt.Sprintf("create %s (p=%d rf=%d)", t.Name, p, rf))
	}
	if len(present) == 0 {
		return changes, nil
	}
	// configs of the topics that already existed
	described, err := adm.DescribeTopicConfigs(ctx, present...)
	if err != nil {
		return changes, fmt.Errorf("describe configs: %w", err)
	}
	byName := make(map[string]map[string]string, len(described))
	for _, rc := range described {
		if rc.Err != nil {
			return changes, fmt.Errorf("describe configs %s: %w", rc.Name, rc.Err)
		}
		m := make(map[string]string, len(rc.Configs))
		for _, c := range rc.Configs {
			if c.Value != nil {
				m[c.Key] = *c.Value
			}
		}
		byName[rc.Name] = m
	}
	for _, t := range topics {
		have, ok := byName[t.Name]
		if !ok {
			continue
		}
		_, _, cfg := t.layout(env)
		keys := make([]string, 0, len(cfg))
		for k := range cfg {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var alter []kadm.AlterConfig
		for _, k := range keys {
			if have[k] != cfg[k] {
				v := cfg[k]
				alter = append(alter, kadm.AlterConfig{Op: kadm.SetConfig, Name: k, Value: &v})
				changes = append(changes, fmt.Sprintf("config %s %s=%s (was %q)", t.Name, k, v, have[k]))
			}
		}
		if len(alter) == 0 {
			continue
		}
		resps, err := adm.AlterTopicConfigs(ctx, alter, t.Name)
		if err == nil {
			for _, r := range resps {
				if r.Err != nil {
					err = r.Err
				}
			}
		}
		if err != nil {
			return changes, fmt.Errorf("alter configs %s: %w", t.Name, err)
		}
	}
	return changes, nil
}
