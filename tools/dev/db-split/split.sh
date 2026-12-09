#!/usr/bin/env bash
# split.sh -p <project> [--dry-run] [--compose-override-ok]: the dev cutover of compose project <project> from the legacy monolith database
# (service postgres, database dticket, one schema per service) to one database per service on pg-commerce /
# pg-wrcat / pg-core (GO-API-147, spec docs/superpowers/specs/2026-12-09-db-per-service-design.md §6.1, §6.3).
# Usage and recovery: tools/dev/db-split/README.md.
#
# Steps (each a function below; the first failure aborts: set -euo pipefail):
#   1 preflight     read-only: the legacy container, chain versions == spec §3.2 pins, public.outbox unpublished
#                   = 0 and public.job pending = 0 (spec §3.3: public is not copied), the running services, and
#                   every target database that already exists holds no row
#   1b schema       start pg-commerce pg-wrcat pg-core only, build the migrate image; per service a scratch
#                   database split_check_<svc> at baseline version 1 (migrate -schema-scratch), pg_dump of it and of
#                   the legacy schema inside the service's instance, compared by migrate -verify-schema
#                   (schemadump.Normalize + Facts; allowed: role LOGIN, public's ACL) → schema-check.json
#   2 backup        backup.sh: globals.sql, dticket.dump (pg_restore -l checked), counts-before.json,
#                   legacy-container.txt (its anonymous data volume: never removed)
#   3 quiesce       compose stop (not down) of the Go services, migrate and pgbouncer (the host's path into the
#                   legacy database); Postgres, Redis, Kafka, ClickHouse, s3 and the edge keep running, their state
#                   untouched. Then no client session at all may remain on dticket (idle ones included): the
#                   offenders (application_name, address, user, state) are listed and the run aborts
#   4 databases     migrate -create-databases -service=all (no seed); every target table empty (refuse otherwise)
#   5 copy          per service, inside its instance: pg_dump -Fc --data-only -n <svc> (no goose table) from
#                   postgres:5432 | pg_restore | psql --single-transaction under session_replication_role=replica
#   6 verify        migrate -verify-copy -service=all → verify.json (exit 1 on any mismatch); counts-after.json
#   7 switch        legacy database dticket default_transaction_read_only=on; a final dump of it, now read-only
#                   (dticket-final-readonly.dump, globals-final.sql, pg_restore -l checked); marker
#                   .dev/db-split/<project>.switched; compose stop postgres (never removed); guard.sh <project> must pass
# Step 7 re-checks "no client session" right before its read-only ALTER. On any failure or interrupt, on_exit
# first ends a copy still running inside a new instance (terminates its sessions: it rolls back), then restarts
# the services step 3 stopped if the legacy database is still writable (SHOW default_transaction_read_only = off;
# when it is on, they stay stopped: README "Switch failed"). The legacy database is never written before step 7.
# The new databases may hold a partial copy: README "Re-run".
#
# Compose files: $COMPOSE_FILE (default docker-compose.yml:docker-compose.scale.yml) and $COMPOSE_ENV_FILES are
# printed; any other value is refused unless --compose-override-ok is given (throwaway projects on shifted ports).
#
# --dry-run runs step 1 only (read-only: docker inspect / ps, compose ps, SELECT / SHOW in the running legacy and new
# containers) and prints the plan; it writes no file and starts, stops or builds nothing.
#
# Every docker call is `docker compose -p <project>` or a read-only `docker inspect` / `docker ps --filter
# label=…`. Sourcing this file defines the functions only (the
# Go tests run copy_cmd / schema_dump_cmd from it; backup.sh runs backup_legacy).
set -euo pipefail

SPLIT_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)
SERVICES="identity catalog commerce waitingroom ticketing notification" # migrations.Services() order
PINS="public:31 identity:3 catalog:3 commerce:13 waitingroom:6 ticketing:8 notification:3" # spec §3.2
NEW_PGUSER=dticket # superuser of pg-commerce / pg-wrcat / pg-core (docker-compose.yml &pg-env)
# Stopped in step 3: every writer, and pgbouncer, the one path into the legacy database from the host (pnpm dev
# binaries, tools). In the compose shape of main its `*` pool routes to postgres:5432; in this branch's shape to the
# new instances. split.sh itself never goes through pgbouncer (pg_dump and migrate use postgres:5432 directly).
APP_SERVICES="queue-http queue-controller commerce catalog identity ticketing notification eventlog migrate pgbouncer"
KEEP_RUNNING="postgres pg-commerce pg-wrcat pg-core redis kafka clickhouse s3 cdn web nginx"
DEFAULT_COMPOSE_FILE="docker-compose.yml:docker-compose.scale.yml"
COPY_APP=db-split-copy # application_name of the copy's sessions and a word of its sh -c line (on_exit kills them)

P=""
DRY=0
OVERRIDE_OK=0
BK=""          # backup directory of this run
LU="" LP=""    # legacy superuser and its password (from the container's env; never printed)
STOPPED=""     # services step 3 stopped (restarted on a failure before the switch)
SWITCHING=0

log() { printf '[split %s] %s\n' "$P" "$*" >&2; }
die() { log "ABORT: $*"; exit 1; }

dc() { docker compose -p "$P" --profile full --profile legacy "$@"; }

# instance_of <svc>: the compose service of its Postgres instance (spec §4.1)
instance_of() {
  case $1 in
    commerce) echo pg-commerce ;;
    catalog | waitingroom) echo pg-wrcat ;;
    *) echo pg-core ;;
  esac
}

# copy_cmd <svc> <legacy user>: the sh script that copies service <svc>'s rows and sequence values from the legacy
# database (host postgres, PGPASSWORD from the environment) into database <svc> of the instance it runs in.
# Data only, goose's table and sequence excluded; one transaction; session_replication_role=replica so no trigger
# (emit_session_state, emit_revocation, ticket_change_xid, outbox key fill) and no FK check fires. commerce only:
# the payment_method_config rows 00003 inserted are deleted in that same transaction, the legacy ones win.
copy_cmd() {
  local svc=$1 lu=$2 pre=""
  [ "$svc" = commerce ] && pre="-c 'DELETE FROM commerce.payment_method_config' "
  printf '%s' "set -euo pipefail; export PGAPPNAME=$COPY_APP; pg_dump -h postgres -U $lu -d dticket -Fc --data-only -n $svc" \
    " --exclude-table=$svc.goose_db_version --exclude-table=$svc.goose_db_version_id_seq" \
    " | pg_restore --data-only -f -" \
    " | PGOPTIONS='-c session_replication_role=replica' psql -X -q -o /dev/null -v ON_ERROR_STOP=1 --single-transaction" \
    " -U $NEW_PGUSER -d $svc ${pre}-f -"
}

# schema_dump_cmd <svc> legacy|scratch <legacy user>: pg_dump --schema-only of schema <svc> of the legacy database
# (host postgres) or of the scratch database split_check_<svc> (local), by the same client.
schema_dump_cmd() {
  local svc=$1 side=$2 lu=$3
  case $side in
    legacy) printf '%s' "pg_dump --schema-only --no-owner -n $svc -h postgres -U $lu -d dticket" ;;
    scratch) printf '%s' "pg_dump --schema-only --no-owner -n $svc -U $NEW_PGUSER -d split_check_$svc" ;;
    *) return 1 ;;
  esac
}

# counts_sql <schema filter> <extra where>: JSON object fragment "schema.table": rows, … (exact count(*))
counts_sql() {
  printf '%s' "SELECT coalesce(string_agg(format('%s: %s', to_json(k)::text, n), ', ' ORDER BY k), '') FROM (
SELECT n.nspname || '.' || c.relname AS k, (xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I',
  n.nspname, c.relname), false, true, '')))[1]::text::bigint AS n
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND n.nspname IN ($1) $2) t"
}

SESSIONS_SQL="SELECT coalesce(string_agg(format('%s: %s', to_json(state)::text, n), ', ' ORDER BY state), '')
FROM (SELECT state, count(*) AS n FROM waitingroom.waiting_room_session GROUP BY 1) s"

urlenc() {
  local s=$1 out="" c i
  for ((i = 0; i < ${#s}; i++)); do
    c=${s:i:1}
    case $c in
      [a-zA-Z0-9._~-]) out+=$c ;;
      *) out+=$(printf '%%%02X' "'$c") ;;
    esac
  done
  printf '%s' "$out"
}

# lsql <sql>: a read-only query on the legacy database (default_transaction_read_only for the session)
lsql() {
  dc exec -T -e PGOPTIONS='-c default_transaction_read_only=on' postgres \
    psql -X -At -v ON_ERROR_STOP=1 -U "$LU" -d dticket -c "$1"
}

# nsql <instance> <database> <sql>: a query on a new instance
nsql() { dc exec -T "$1" psql -X -At -v ON_ERROR_STOP=1 -U "$NEW_PGUSER" -d "$2" -c "$3"; }

# running <service>: a container of the service runs (a failing docker call aborts, never reads as "not running")
running() {
  local ids
  ids=$(dc ps -q --status running "$1") || die "docker compose ps $1 failed"
  [ -n "$ids" ]
}

# project_services: the services of every running container of the project, from the containers' compose labels
# (whatever compose file created them: main's shape on the live stack), one per line, deduplicated
project_services() {
  local out
  out=$(docker ps --filter "label=com.docker.compose.project=$P" --format '{{.Label "com.docker.compose.service"}}') ||
    die "docker ps failed"
  printf '%s\n' "$out" | sed '/^$/d' | sort -u
}

# legacy_clients: one line per client session on database dticket but this one: application_name, client_addr,
# usename, state (never the query text). Empty = no client.
legacy_clients() {
  lsql "SELECT format('app=%s addr=%s user=%s state=%s', coalesce(nullif(application_name, ''), '-'),
  coalesce(client_addr::text, 'local'), usename, coalesce(state, '-')) FROM pg_stat_activity
WHERE datname = 'dticket' AND backend_type = 'client backend' AND pid <> pg_backend_pid() ORDER BY 1"
}

# require_no_legacy_clients <when>: no session at all (idle ones included) on dticket, retried for 30 s; else
# the offenders are listed and the run aborts (on_exit restarts what step 3 stopped)
require_no_legacy_clients() {
  local i clients=""
  for i in 1 2 3 4 5 6 7 8 9 10; do
    clients=$(legacy_clients) || die "cannot list the sessions of the legacy database"
    [ -z "$clients" ] && { log "  no client session on dticket ($1)"; return 0; }
    sleep 3
  done
  log "  client sessions still on dticket ($1):"
  printf '%s\n' "$clients" | sed 's/^/    /' >&2
  die "a client outside split.sh is connected to the legacy database (a writer the stop did not reach): stop it and re-run"
}

# mrun [run options…] migrate <flags…>: a one-off container of the migrate image (this branch's cmd/migrate) on
# the project network, its owner URLs from docker-compose.yml, LEGACY_DATABASE_URL passed by name only (the
# password stays out of every argv).
mrun() {
  LEGACY_DATABASE_URL="postgres://$(urlenc "$LU"):$(urlenc "$LP")@postgres:5432/dticket?sslmode=disable" \
    dc run --rm --no-deps -T -e LEGACY_DATABASE_URL "$@"
}

# ---- 0: the legacy container ----

init_project() {
  cd "$SPLIT_ROOT"
  if { [ -n "${COMPOSE_FILE:-}" ] && [ "$COMPOSE_FILE" != "$DEFAULT_COMPOSE_FILE" ]; } || [ -n "${COMPOSE_ENV_FILES:-}" ]; then
    [ $OVERRIDE_OK = 1 ] || die "COMPOSE_FILE=${COMPOSE_FILE:-} COMPOSE_ENV_FILES=${COMPOSE_ENV_FILES:-} is not the default" \
      "($DEFAULT_COMPOSE_FILE, the repo .env): unset them, or pass --compose-override-ok (throwaway projects only)"
  fi
  export COMPOSE_FILE=${COMPOSE_FILE:-$DEFAULT_COMPOSE_FILE}
  log "compose files: $COMPOSE_FILE; env files: ${COMPOSE_ENV_FILES:-.env (default)}"
  LID=$(dc ps -a -q postgres) || die "docker compose ps postgres failed"
  [ -n "$LID" ] || { log "no legacy postgres container in project $P: nothing to split"; exit 0; }
  LNAME=$(docker inspect -f '{{.Name}}' "$LID"); LNAME=${LNAME#/}
  LRUNNING=$(docker inspect -f '{{.State.Running}}' "$LID")
  LVOLUME=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/lib/postgresql/data"}}{{.Name}}{{end}}{{end}}' "$LID")
  local envs
  envs=$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$LID")
  LU=$(printf '%s\n' "$envs" | sed -n 's/^POSTGRES_USER=//p')
  LP=$(printf '%s\n' "$envs" | sed -n 's/^POSTGRES_PASSWORD=//p')
  LU=${LU:-postgres}
  MARKER="$SPLIT_ROOT/.dev/db-split/$P.switched"
  log "legacy: $LNAME (id ${LID:0:12}, running=$LRUNNING, superuser $LU, data volume ${LVOLUME:-?})"
}

# already_switched: the cutover of this project is done (read-only legacy, or stopped with the marker)
already_switched() {
  if [ "$LRUNNING" = true ]; then
    local ro
    ro=$(dc exec -T postgres psql -X -At -U "$LU" -d dticket -c 'SHOW default_transaction_read_only') ||
      die "cannot read default_transaction_read_only of the legacy database"
    [ "$ro" = on ]
  else
    [ -f "$MARKER" ] || die "$LNAME is stopped and $MARKER is absent: start it (docker compose -p $P start postgres) and re-run"
  fi
}

# ---- 1: preflight (read-only) ----

preflight_legacy() {
  log "1 preflight: legacy chain versions (spec §3.2 pins)"
  local pin schema want got bad=0
  for pin in $PINS; do
    schema=${pin%%:*} want=${pin#*:}
    got=$(lsql "SELECT coalesce(max(version_id), 0) FROM $schema.goose_db_version WHERE is_applied")
    if [ "$got" != "$want" ]; then
      log "  $schema: version $got, want $want"
      bad=1
    fi
  done
  [ $bad = 0 ] || die "legacy chain versions differ from the pins: run the legacy migrate first"
  local outbox job
  outbox=$(lsql "SELECT count(*) FROM public.outbox WHERE published_at IS NULL")
  job=$(lsql "SELECT count(*) FROM public.job WHERE done_at IS NULL")
  log "  public.outbox unpublished=$outbox, public.job pending=$job (public is not copied: both must be 0)"
  [ "$outbox" = 0 ] && [ "$job" = 0 ] || die "public still holds unpublished outbox rows or pending jobs (spec §3.3)"
  log "  legacy database size: $(lsql "SELECT pg_size_pretty(pg_database_size('dticket'))"); sessions by state:" \
    "{$(lsql "$SESSIONS_SQL")}"
}

# target_rows <svc>: "<table>=<rows>" lines of the tables of database <svc> that hold rows, but goose's table and
# commerce.payment_method_config (00003's rows: replaced by the copy). Empty when the database does not exist.
# A failing query returns non-zero (the caller dies), never "empty".
target_rows() {
  local svc=$1 inst exists
  inst=$(instance_of "$svc")
  exists=$(nsql "$inst" postgres "SELECT 1 FROM pg_database WHERE datname = '$svc'") || return 1
  [ -n "$exists" ] || return 0
  nsql "$inst" "$svc" "SELECT k || '=' || n FROM (SELECT n.nspname || '.' || c.relname AS k,
  (xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I', n.nspname, c.relname), false, true, '')))[1]::text::bigint AS n
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition AND n.nspname = '$svc' AND c.relname <> 'goose_db_version'
    AND (n.nspname, c.relname) <> ('commerce', 'payment_method_config')) t WHERE n > 0 ORDER BY 1"
}

# preflight_targets [required]: every existing target database is empty; "required": the instances must run
preflight_targets() {
  log "1 preflight: target databases hold no row (goose tables and commerce.payment_method_config excepted)"
  local svc inst rows bad=0
  for svc in $SERVICES; do
    inst=$(instance_of "$svc")
    if ! running "$inst"; then
      [ "${1:-}" = required ] && die "$inst is not running"
      log "  $svc: $inst not running yet (created in step 1b)"
      continue
    fi
    rows=$(target_rows "$svc") || die "cannot count the rows of database $svc on $inst"
    if [ -n "$rows" ]; then
      log "  $svc on $inst holds rows: $(printf '%s' "$rows" | tr '\n' ' ')"
      bad=1
    fi
  done
  [ $bad = 0 ] || die "a target database is not empty: the copy needs empty tables (README \"Re-run\")"
}

preflight_services() {
  log "1 preflight: running services of $P"
  local s svcs unknown=""
  RUNNING_APP=""
  svcs=$(project_services)
  for s in $svcs; do
    case " $APP_SERVICES " in *" $s "*) RUNNING_APP="$RUNNING_APP $s"; continue ;; esac
    case " $KEEP_RUNNING " in *" $s "*) continue ;; esac
    unknown="$unknown $s"
  done
  log "  to stop in step 3:${RUNNING_APP:- none}"
  [ -z "$unknown" ] || die "running services split.sh does not know (a writer?):$unknown"
}

# ---- 1b: schema preflight ----

start_instances() {
  log "1b start pg-commerce pg-wrcat pg-core (only), build the migrate image"
  dc up -d --no-deps --wait pg-commerce pg-wrcat pg-core
  dc build migrate
}

schema_check() {
  log "1b schema: legacy schema == baseline version 1, per service"
  mkdir -p "$BK/schema"
  mrun migrate -schema-scratch -service=all >&2
  local svc inst
  for svc in $SERVICES; do
    inst=$(instance_of "$svc")
    PGPASSWORD="$LP" dc exec -T -e PGPASSWORD "$inst" sh -c "$(schema_dump_cmd "$svc" legacy "$LU")" >"$BK/schema/$svc.legacy.sql"
    dc exec -T "$inst" sh -c "$(schema_dump_cmd "$svc" scratch "$LU")" >"$BK/schema/$svc.baseline.sql"
  done
  if ! mrun -v "$BK/schema:/schema:ro" migrate -verify-schema=/schema -service=all >"$BK/schema-check.json"; then
    die "the legacy schema differs from the baselines: $BK/schema-check.json"
  fi
  log "  no difference ($BK/schema-check.json)"
}

# ---- 2: backup ----

# backup_legacy <dir>: globals + custom-format dump of database dticket, checked with pg_restore -l; per-table
# row counts; the legacy container and its data volume. Reads the legacy database only.
backup_legacy() {
  local dir=$1
  log "2 backup → $dir"
  mkdir -p "$dir"
  ( umask 077
    dc exec -T postgres pg_dumpall -U "$LU" --globals-only >"$dir/globals.sql"
    dc exec -T postgres pg_dump -U "$LU" -d dticket -Fc >"$dir/dticket.dump" )
  [ -s "$dir/globals.sql" ] && [ -s "$dir/dticket.dump" ] || die "empty backup file in $dir"
  dc exec -T postgres pg_restore -l <"$dir/dticket.dump" >"$dir/dticket.toc" || die "pg_restore -l failed on $dir/dticket.dump"
  grep -q ' TABLE DATA ' "$dir/dticket.toc" || die "$dir/dticket.dump lists no table data"
  local schemas="'public'" s
  for s in $SERVICES; do schemas="$schemas, '$s'"; done
  printf '{"tables": {%s}, "waiting_room_session_by_state": {%s}}\n' \
    "$(lsql "$(counts_sql "$schemas" "")")" "$(lsql "$SESSIONS_SQL")" >"$dir/counts-before.json"
  { echo "container=$LNAME"
    echo "id=$LID"
    echo "image=$(docker inspect -f '{{.Config.Image}}' "$LID")"
    echo "data_volume=$LVOLUME"
    echo "note=the legacy archive and rollback source: never remove this container or its volume"; } >"$dir/legacy-container.txt"
  log "  $(wc -c <"$dir/dticket.dump" | tr -d ' ') bytes, $(grep -c ' TABLE DATA ' "$dir/dticket.toc") table data entries; legacy volume $LVOLUME recorded"
}

# ---- 3: quiesce ----

quiesce() {
  log "3 quiesce: compose stop${RUNNING_APP:- (nothing running)}"
  if [ -n "$RUNNING_APP" ]; then
    STOPPED=$RUNNING_APP
    # shellcheck disable=SC2086 # a list of service names
    dc stop $RUNNING_APP
  fi
  local s svcs
  svcs=$(project_services)
  for s in $svcs; do
    case " $KEEP_RUNNING " in *" $s "*) ;; *) die "$s still runs after the stop" ;; esac
  done
  require_no_legacy_clients "after the stop"
}

# ---- 4: databases ----

create_databases() {
  log "4 migrate -create-databases -service=all (no seed)"
  mrun migrate -create-databases -service=all >&2
  preflight_targets required
}

# ---- 5: copy ----

copy_all() {
  local svc inst
  for svc in $SERVICES; do
    inst=$(instance_of "$svc")
    log "5 copy $svc → $inst/$svc"
    PGPASSWORD="$LP" dc exec -T -e PGPASSWORD "$inst" sh -c "$(copy_cmd "$svc" "$LU")"
  done
}

# ---- 6: verify ----

verify() {
  log "6 migrate -verify-copy -service=all → $BK/verify.json"
  if ! mrun migrate -verify-copy -service=all >"$BK/verify.json"; then
    die "the copy differs from the legacy database: $BK/verify.json"
  fi
  local svc parts=""
  for svc in $SERVICES; do
    parts="$parts${parts:+, }$(nsql "$(instance_of "$svc")" "$svc" "$(counts_sql "'$svc'" "AND c.relname <> 'goose_db_version'")")"
  done
  printf '{"tables": {%s}, "waiting_room_session_by_state": {%s}}\n' \
    "$parts" "$(nsql pg-wrcat waitingroom "$SESSIONS_SQL")" >"$BK/counts-after.json"
  log "  no mismatch; sessions by state: legacy {$(lsql "$SESSIONS_SQL")}, new {$(nsql pg-wrcat waitingroom "$SESSIONS_SQL")}"
}

# ---- 7: switch ----

# legacy_ro: default_transaction_read_only of a new session on dticket (on / off), "unknown" when unreadable
legacy_ro() {
  dc exec -T postgres psql -X -At -U "$LU" -d dticket -c 'SHOW default_transaction_read_only' 2>/dev/null || echo unknown
}

# final_dump: step 2's backup taken before the quiesce may miss the last writes; this one, of the database already
# read-only, holds exactly what the copy saw. Same checks as backup_legacy. Before the stop: it needs the container.
final_dump() {
  log "  final dump of the read-only legacy database → $BK/dticket-final-readonly.dump, globals-final.sql"
  ( umask 077
    dc exec -T postgres pg_dumpall -U "$LU" --globals-only >"$BK/globals-final.sql"
    dc exec -T postgres pg_dump -U "$LU" -d dticket -Fc >"$BK/dticket-final-readonly.dump" )
  [ -s "$BK/globals-final.sql" ] && [ -s "$BK/dticket-final-readonly.dump" ] || die "empty final dump file in $BK"
  dc exec -T postgres pg_restore -l <"$BK/dticket-final-readonly.dump" >"$BK/dticket-final-readonly.toc" ||
    die "pg_restore -l failed on $BK/dticket-final-readonly.dump"
  grep -q ' TABLE DATA ' "$BK/dticket-final-readonly.toc" || die "$BK/dticket-final-readonly.dump lists no table data"
  log "  $(grep -c ' TABLE DATA ' "$BK/dticket-final-readonly.toc") table data entries"
}

switch() {
  log "7 switch: legacy dticket read-only, final dump, marker, stop postgres (not removed)"
  require_no_legacy_clients "before the read-only switch"
  dc exec -T postgres psql -X -q -v ON_ERROR_STOP=1 -U "$LU" -d postgres \
    -c 'ALTER DATABASE dticket SET default_transaction_read_only = on'
  [ "$(legacy_ro)" = on ] || die "database dticket is not read-only after the ALTER"
  SWITCHING=1
  final_dump
  mkdir -p "$(dirname "$MARKER")"
  printf 'switched=%s\nbackup=%s\nfinal_dump=%s\nlegacy_container=%s\nlegacy_volume=%s\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$BK" "$BK/dticket-final-readonly.dump" "$LNAME" "$LVOLUME" >"$MARKER"
  dc stop postgres
  [ "$(docker inspect -f '{{.State.Status}}' "$LID")" = exited ] || die "$LNAME is not stopped"
  bash "$SPLIT_ROOT/tools/dev/db-split/guard.sh" "$P" || die "guard.sh $P refuses after the switch"
  log "  guard.sh $P passes"
}

# COPY_PIDS (run by sh inside a new instance, read-only) prints the pids of the copy's client processes: the sh -c
# of copy_cmd and its pg_dump -h postgres | pg_restore --data-only | psql … --single-transaction. Matched on the
# program name (argv[0]) and fixed argument positions, so neither a server process ("postgres: …") nor the sh
# running this list can match.
COPY_PIDS="ps -o pid,args | awk '(\$2 == \"sh\" && \$4 == \"set\" && \$5 == \"-euo\" && \$8 == \"PGAPPNAME=$COPY_APP;\") || (\$2 == \"pg_dump\" && \$3 == \"-h\" && \$4 == \"postgres\") || (\$2 == \"pg_restore\" && \$3 == \"--data-only\") || (\$2 == \"psql\" && index(\$0, \"--single-transaction\")) { print \$1 }'"

# stop_copies: end every copy still running in a new instance. An interrupted `docker compose exec` client does not
# stop it. Its server sessions (application_name db-split-copy) are terminated with pg_terminate_backend: its
# transaction rolls back and can no longer COMMIT; psql then fails, pg_restore and pg_dump follow, and the copy's
# sh reaps them all. Then it waits (≤ 30 s) until no copy process is left. No signal is ever sent to a process in a
# Postgres container: there the postmaster is PID 1 and adopts orphans, and an adopted process that dies by a
# signal (or exits ≥ 2) makes it crash-restart the whole instance.
stop_copies() {
  local inst n i left ids
  for inst in pg-commerce pg-wrcat pg-core; do
    ids=$(dc ps -q --status running "$inst" 2>/dev/null) || ids=""
    [ -n "$ids" ] || continue # (not running(): its die would end on_exit early)
    for i in 1 2 3 4 5 6 7 8 9 10; do
      n=$(nsql "$inst" postgres "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE application_name = '$COPY_APP'") || n=?
      left=$(dc exec -T "$inst" sh -c "$COPY_PIDS | wc -l" | tr -d ' ') || left=?
      [ "$n" = 0 ] && [ "$left" = 0 ] && break
      log "  $inst: terminated $n copy session(s); $left copy process(es) still ending"
      sleep 3
    done
    if [ "$n" = 0 ] && [ "$left" = 0 ]; then
      log "  $inst: no copy running"
    else
      log "  $inst: a copy may still run: check pg_stat_activity (application_name $COPY_APP) before re-running"
    fi
  done
}

on_exit() {
  local rc=$? ro
  trap - INT TERM HUP
  [ $rc = 0 ] && return
  set +e
  stop_copies
  if [ -n "$STOPPED" ]; then
    # restart the writers only while the legacy database is still writable (the switch never happened)
    ro=$(legacy_ro)
    if [ "$ro" = off ]; then
      log "failed before the switch: restarting what step 3 stopped:$STOPPED (the legacy database was not written)"
      # shellcheck disable=SC2086
      dc start $STOPPED || log "restart failed: docker compose -p $P start$STOPPED"
    else
      log "the legacy database is read-only=$ro: the services step 3 stopped ($STOPPED) are left stopped: README \"Switch failed\""
    fi
  fi
  [ $SWITCHING = 1 ] && log "failed during the switch: see README \"Switch failed\""
  [ -n "$BK" ] && log "backup / reports: $BK"
  log "the new databases may hold a partial copy: README \"Re-run\""
}

print_plan() {
  cat >&2 <<EOF
[split $P] plan (--dry-run: nothing below was run):
  1b docker compose -p $P up -d --no-deps --wait pg-commerce pg-wrcat pg-core; build migrate
     migrate -schema-scratch; pg_dump --schema-only per service (legacy + split_check_<svc>); migrate -verify-schema
  2  backup → .dev/backups/db-split-<UTC ts>/ {globals.sql, dticket.dump, dticket.toc, counts-before.json, legacy-container.txt}
  3  docker compose -p $P stop${RUNNING_APP:- (nothing running)}; then no client session on dticket
  4  migrate -create-databases -service=all; every target table empty
  5  copy per service: $(copy_cmd '<svc>' "$LU")
  6  migrate -verify-copy -service=all → verify.json; counts-after.json
  7  no client session on dticket; ALTER DATABASE dticket SET default_transaction_read_only = on;
     final dump of the read-only database → dticket-final-readonly.dump, globals-final.sql (pg_restore -l checked);
     write .dev/db-split/$P.switched; docker compose -p $P stop postgres; guard.sh $P
  then: pnpm full:up (or full:up:scale)
EOF
}

main() {
  while [ $# -gt 0 ]; do
    case $1 in
      -p) P=${2:?-p needs a project}; shift 2 ;;
      --dry-run) DRY=1; shift ;;
      --compose-override-ok) OVERRIDE_OK=1; shift ;;
      *) echo "usage: split.sh -p <compose project> [--dry-run] [--compose-override-ok]" >&2; exit 2 ;;
    esac
  done
  [ -n "$P" ] || { echo "usage: split.sh -p <compose project> [--dry-run] [--compose-override-ok]" >&2; exit 2; }
  init_project
  if already_switched; then
    log "already switched (database dticket read-only, or stopped with $MARKER): nothing to do"
    exit 0
  fi
  preflight_legacy
  preflight_services
  preflight_targets
  if [ $DRY = 1 ]; then
    print_plan
    log "dry run: preflight passed"
    exit 0
  fi
  trap on_exit EXIT
  trap 'exit 130' INT TERM HUP # an interrupted run goes through on_exit too
  BK="$SPLIT_ROOT/.dev/backups/db-split-$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$BK"
  start_instances
  preflight_targets required
  schema_check
  backup_legacy "$BK"
  quiesce
  create_databases
  copy_all
  verify
  switch
  log "done. Backup and reports: $BK. Next: pnpm full:up (or full:up:scale), then the smoke checks (README)."
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
