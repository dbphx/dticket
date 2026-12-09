//go:build int

package migrations_test

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
	"github.com/dticket/backend/migrations/legacy"
)

// splitScript is the cutover script; the tests run the shell commands it builds (copy_cmd, schema_dump_cmd), so
// what is tested is what split.sh runs.
var splitScript = filepath.Join("..", "..", "tools", "dev", "db-split", "split.sh")

// splitCmd sources split.sh (its main does not run when sourced) and prints what fn args… prints.
func splitCmd(t *testing.T, fn string, args ...string) string {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"-c", `. "$1"; shift; "$@"`, "bash", splitScript, fn}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "%s %v: %s", fn, args, stderr.String())
	return string(out)
}

// shIn runs `sh -c script` inside c with PGPASSWORD set (the legacy owner's password, as split.sh passes it) and
// returns stdout; a non-zero exit fails the test.
func shIn(t *testing.T, c testcontainers.Container, script string) string {
	t.Helper()
	code, out := shCode(t, c, script)
	require.Equal(t, 0, code, "sh -c %s:\n%s", script, out)
	return out
}

// shCode is shIn returning the exit code instead of failing on it.
func shCode(t *testing.T, c testcontainers.Container, script string) (int, string) {
	t.Helper()
	code, r, err := c.Exec(context.Background(), []string{"sh", "-c", script},
		tcexec.Multiplexed(), tcexec.WithEnv([]string{"PGPASSWORD=dticket"}))
	require.NoError(t, err)
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return code, string(out)
}

// splitEnv is the cutover topology in miniature: the legacy monolith (database dticket, every legacy chain, the
// dev seed, LOGIN service roles: the live dev database) reachable as host "postgres" from the per-service
// instance (testkit.StartServiceDBs: every database at its head), both on one docker network.
type splitEnv struct {
	legacyURL string
	legacy    *pgx.Conn
	dbs       *testkit.ServiceDBs
	dsns      migrations.ServiceDSNs
	services  []string
}

func newSplitEnv(t *testing.T) *splitEnv {
	t.Helper()
	ctx := context.Background()
	nw, err := network.New(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nw.Remove(context.Background()) })

	lc, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies(), network.WithNetwork([]string{"postgres"}, nw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(lc) })
	legacyURL, err := lc.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, legacy.UpAll(ctx, legacyURL))
	require.NoError(t, migrations.Seed(ctx, legacyURL))
	require.NoError(t, migrations.SeedRoles(ctx, legacyURL, "legacy-svc"))
	conn, err := pgx.Connect(ctx, legacyURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	dbs := testkit.StartServiceDBs(t, network.WithNetwork([]string{"pg-new"}, nw))
	env := &splitEnv{legacyURL: legacyURL, legacy: conn, dbs: dbs, dsns: migrations.ServiceDSNs{}}
	for _, d := range migrations.Services() {
		env.dsns[d.Name] = dbs.Owner(d.Name)
		env.services = append(env.services, d.Name)
	}
	return env
}

func (e *splitEnv) exec(t *testing.T, sql string) {
	t.Helper()
	_, err := e.legacy.Exec(context.Background(), sql)
	require.NoError(t, err, sql)
}

// newConn connects to service database svc as its owner.
func (e *splitEnv) newConn(t *testing.T, svc string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), e.dsns[svc])
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func scalar(t *testing.T, conn *pgx.Conn, sql string) string {
	t.Helper()
	var s string
	require.NoError(t, conn.QueryRow(context.Background(), sql).Scan(&s), sql)
	return s
}

// seedLegacy writes the rows the cutover must carry exactly: an ENDED and an ACTIVE waiting-room session (their
// triggers write waitingroom.outbox rows here, in the legacy database), orders, an unpublished commerce.outbox
// row on an advanced sequence, a customer, and an operator's change to a payment_method_config row that the new
// database's 00003 also inserts.
func seedLegacy(t *testing.T, e *splitEnv) {
	t.Helper()
	e.exec(t, `INSERT INTO waitingroom.waiting_room_session (id, epoch, state, prequeue_at, opens_at, rate, created_by) VALUES
  ('01900000-0000-7000-8000-00000000e001', 901, 'ENDED',  now() - interval '2 days', now() - interval '2 days', 10, gen_random_uuid()),
  ('01900000-0000-7000-8000-00000000e002', 902, 'ACTIVE', now() - interval '1 hour', now() - interval '1 hour', 10, gen_random_uuid())`)
	e.exec(t, `INSERT INTO commerce.orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot) VALUES
  ('SPLIT-1', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'PAID', 1000, 1000, '{}'),
  ('SPLIT-2', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'PENDING_PAYMENT', 500, 500, '{}')`)
	e.exec(t, `SELECT setval('commerce.outbox_seq', 1234567)`)
	e.exec(t, `INSERT INTO commerce.outbox (id, aggregate, type, payload, seq, key) VALUES
  (gen_random_uuid(), 'order', 'order.paid', '{}', nextval('commerce.outbox_seq'), 'SPLIT-1')`)
	e.exec(t, `INSERT INTO identity.customer (email, status) VALUES ('split@example.test', 'active'), ('gone@example.test', 'locked')`)
	e.exec(t, `UPDATE commerce.payment_method_config SET fee_bps = 150, label = 'VNPay (legacy fee)' WHERE method = 'VNPAY'`)
}

// TestSplitCopy (spec 2026-12-09-db-per-service §6.1 step 5, §6.3): split.sh's copy command, run inside the new
// instance against host postgres, carries every row and sequence of each service schema with no trigger firing,
// legacy payment_method_config rows replace the ones 00003 inserted, and VerifyCopy finds no mismatch; one row
// changed afterwards is reported.
func TestSplitCopy(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t)
	seedLegacy(t, e)
	legacyWROutbox := scalar(t, e.legacy, `SELECT count(*)::text FROM waitingroom.outbox`)
	require.NotEqual(t, "0", legacyWROutbox, "the legacy session inserts fired their triggers")
	require.Equal(t, "MOMO,VNPAY", scalar(t, e.newConn(t, "commerce"),
		`SELECT string_agg(method, ',' ORDER BY method) FROM commerce.payment_method_config`), "00003's rows")

	for _, svc := range e.services {
		shIn(t, e.dbs.Container(), splitCmd(t, "copy_cmd", svc, "dticket"))
	}

	rep, err := migrations.VerifyCopy(ctx, e.legacyURL, e.dsns, e.services)
	require.NoError(t, err)
	require.Empty(t, rep.Mismatches)
	require.Greater(t, rep.Tables, 60)
	require.GreaterOrEqual(t, rep.Sequences, 13)

	wr, cm := e.newConn(t, "waitingroom"), e.newConn(t, "commerce")
	require.Equal(t, legacyWROutbox, scalar(t, wr, `SELECT count(*)::text FROM waitingroom.outbox`),
		"session_replication_role=replica: the copied sessions fired no emit_session_state")
	require.Equal(t, "ACTIVE=1,ENDED=1", scalar(t, wr,
		`SELECT string_agg(state || '=' || n, ',' ORDER BY state) FROM (SELECT state, count(*) n FROM waitingroom.waiting_room_session GROUP BY 1) s`))
	// SEQUENCE SET entries of the data-only dump: the sequence carries over, not only the rows
	require.Equal(t, "1234568 true", scalar(t, cm, `SELECT last_value || ' ' || is_called FROM commerce.outbox_seq`))
	require.Equal(t, "1", scalar(t, cm, `SELECT count(*)::text FROM commerce.outbox WHERE published_at IS NULL`))
	require.Equal(t, "MOCK,MOMO,VNPAY:150:VNPay (legacy fee)", scalar(t, cm,
		`SELECT string_agg(method, ',' ORDER BY method) || ':' || (SELECT fee_bps || ':' || label FROM commerce.payment_method_config WHERE method = 'VNPAY') FROM commerce.payment_method_config`),
		"the legacy rows, not 00003's")
	require.Equal(t, "0", scalar(t, cm, `SELECT count(*)::text FROM pg_tables WHERE schemaname = 'public'`),
		"legacy public is not copied (spec §3.3)")

	// one copied row changed: same counts, so only the content checks see it
	_, err = cm.Exec(ctx, `UPDATE commerce.orders SET status = 'EXPIRED' WHERE code = 'SPLIT-2'`)
	require.NoError(t, err)
	_, err = wr.Exec(ctx, `SET session_replication_role = replica; UPDATE waitingroom.waiting_room_session SET state = 'ENDED' WHERE id = '01900000-0000-7000-8000-00000000e002'`)
	require.NoError(t, err)
	rep, err = migrations.VerifyCopy(ctx, e.legacyURL, e.dsns, e.services)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, m := range rep.Mismatches {
		got[m.Service+" "+m.Object+" "+m.Check] = true
	}
	for _, want := range []string{
		"commerce commerce.orders checksum",
		"commerce commerce.orders status=EXPIRED",
		"commerce commerce.orders status=PENDING_PAYMENT",
		"waitingroom waitingroom.waiting_room_session checksum",
		"waitingroom waitingroom.waiting_room_session state=ACTIVE",
		"waitingroom waitingroom.waiting_room_session state=ENDED",
	} {
		require.True(t, got[want], "missing mismatch %q in %+v", want, rep.Mismatches)
	}

	// -service narrowing: only the named service is compared
	rep, err = migrations.VerifyCopy(ctx, e.legacyURL, e.dsns, []string{"identity"})
	require.NoError(t, err)
	require.Empty(t, rep.Mismatches)
}

// TestSplitCopyRefusesSequenceBehind: a new sequence behind the legacy one (rows copied without their SEQUENCE
// SET) is a mismatch: nextval would hand out a seq the legacy database already used.
func TestSplitCopyRefusesSequenceBehind(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t)
	seedLegacy(t, e)
	for _, svc := range e.services {
		shIn(t, e.dbs.Container(), splitCmd(t, "copy_cmd", svc, "dticket"))
	}
	_, err := e.newConn(t, "commerce").Exec(ctx, `SELECT setval('commerce.outbox_seq', 5)`)
	require.NoError(t, err)
	rep, err := migrations.VerifyCopy(ctx, e.legacyURL, e.dsns, []string{"commerce"})
	require.NoError(t, err)
	require.Len(t, rep.Mismatches, 1)
	m := rep.Mismatches[0]
	require.Equal(t, []string{"commerce", "commerce.outbox_seq", "last_value"}, []string{m.Service, m.Object, m.Check})
	require.Equal(t, "1234568 (called)", m.Legacy)
	require.Equal(t, "5 (called)", m.New)
}

// TestSplitSchemaPreflight (spec §6.1 step 1): the live legacy schema of each service equals its baseline at
// version 1, built in a scratch database of the service's instance; pg_dump of both runs inside that instance
// (split.sh's schema_dump_cmd). Expected differences only: the service role's LOGIN and public's ACL. A column
// or a role setting added on the legacy side is reported.
func TestSplitSchemaPreflight(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t)
	c := e.dbs.Container()
	check := func() migrations.Report {
		require.NoError(t, migrations.BuildSchemaScratch(ctx, e.dsns, e.services))
		dumps := map[string][2]string{}
		for _, svc := range e.services {
			dumps[svc] = [2]string{
				shIn(t, c, splitCmd(t, "schema_dump_cmd", svc, "legacy", "dticket")),
				shIn(t, c, splitCmd(t, "schema_dump_cmd", svc, "scratch", "dticket")),
			}
		}
		rep, err := migrations.VerifySchema(ctx, e.legacyURL, e.dsns, e.services,
			func(svc string) (string, string, error) { return dumps[svc][0], dumps[svc][1], nil })
		require.NoError(t, err)
		require.NoError(t, migrations.DropSchemaScratch(ctx, e.dsns, e.services))
		return rep
	}

	rep := check()
	require.Empty(t, rep.Mismatches)

	e.exec(t, `ALTER TABLE catalog.venue ADD COLUMN drift integer`)
	e.exec(t, `ALTER ROLE svc_ticketing SET work_mem = '8MB'`)
	rep = check()
	got := map[string]string{}
	for _, m := range rep.Mismatches {
		got[m.Service+" "+m.Check] = m.Legacy
	}
	require.Len(t, got, 2, "%+v", rep.Mismatches)
	require.Contains(t, got["catalog schema"], "drift integer")
	require.Contains(t, got["ticketing facts"], "work_mem=8MB")

	// the scratch databases are gone, the service databases untouched
	admin := e.newConn(t, "commerce")
	require.Equal(t, "0", scalar(t, admin, `SELECT count(*)::text FROM pg_database WHERE datname LIKE 'split_check_%'`))
}

// TestSplitCopyFailureRollsBack: a commerce copy that fails (here a primary key already taken in the target) rolls
// back as a whole, its DELETE of commerce.payment_method_config included: 00003's rows stay, no legacy row lands,
// and the copy's sh exits non-zero (split.sh aborts on it).
func TestSplitCopyFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	e := newSplitEnv(t)
	seedLegacy(t, e)
	cm := e.newConn(t, "commerce")
	before := scalar(t, cm, `SELECT string_agg(method || ':' || fee_bps || ':' || label, ',' ORDER BY method) FROM commerce.payment_method_config`)
	require.Equal(t, "MOMO:0:Ví MoMo,VNPAY:0:VNPay", before, "00003's rows")
	// the target already holds the id of a legacy order: the copy's COPY into commerce.orders fails
	id := scalar(t, e.legacy, `SELECT id::text FROM commerce.orders WHERE code = 'SPLIT-1'`)
	_, err := cm.Exec(ctx, `INSERT INTO commerce.orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot)
VALUES ($1, 'TARGET-1', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 'PAID', 1, 1, '{}')`, id)
	require.NoError(t, err)

	code, out := shCode(t, e.dbs.Container(), splitCmd(t, "copy_cmd", "commerce", "dticket"))
	require.NotEqual(t, 0, code, "the copy must fail")
	require.Contains(t, out, "duplicate key value")
	require.Equal(t, before, scalar(t, cm, `SELECT string_agg(method || ':' || fee_bps || ':' || label, ',' ORDER BY method) FROM commerce.payment_method_config`),
		"the DELETE rolled back with the copy")
	require.Equal(t, "TARGET-1", scalar(t, cm, `SELECT string_agg(code, ',') FROM commerce.orders`), "no legacy row landed")
	require.Equal(t, "0", scalar(t, cm, `SELECT count(*)::text FROM commerce.outbox`))
}
