#!/usr/bin/env bash
# pg-activity.sh <seconds> : every second, the non-idle backends of the three compose Postgres instances (database per
# service, GO-API-147: pg-commerce, pg-wrcat, pg-core of COMPOSE_PROJECT, default dticket-full) grouped by database,
# role, state, wait event and the first 90 chars of the query (what PG is busy with during a run). Output on stdout.
n="${1:-60}"
project="${COMPOSE_PROJECT:-dticket-full}"
for _ in $(seq "$n"); do
  for inst in pg-commerce pg-wrcat pg-core; do
    docker exec "$project-$inst-1" psql -U dticket -d postgres -X -A -t -F' | ' -c "
      select to_char(now(),'HH24:MI:SS'), '$inst', datname, usename, state, coalesce(wait_event_type,'-')||':'||coalesce(wait_event,'-'), count(*),
             regexp_replace(left(query, 90), '\s+', ' ', 'g')
      from pg_stat_activity where datname is not null and datname <> 'postgres' and state <> 'idle' and pid <> pg_backend_pid()
      group by 1,2,3,4,5,6,8 order by 7 desc limit 12" </dev/null 2>/dev/null
  done
  sleep 1
done
