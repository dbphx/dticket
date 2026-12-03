#!/usr/bin/env bash
# pg-activity.sh <seconds> : every second, the non-idle backends of the compose postgres grouped by role, state,
# wait event and the first 90 chars of the query (what PG is busy with during a run). Output on stdout.
n="${1:-60}"
for _ in $(seq "$n"); do
  docker exec dticket-full-postgres-1 psql -U dticket -d dticket -X -A -t -F' | ' -c "
    select to_char(now(),'HH24:MI:SS'), usename, state, coalesce(wait_event_type,'-')||':'||coalesce(wait_event,'-'), count(*),
           regexp_replace(left(query, 90), '\s+', ' ', 'g')
    from pg_stat_activity where datname='dticket' and state <> 'idle' and pid <> pg_backend_pid()
    group by 1,2,3,4,6 order by 5 desc limit 12" </dev/null 2>/dev/null
  sleep 1
done
