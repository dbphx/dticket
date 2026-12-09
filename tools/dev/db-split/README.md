# db-split: the dev cutover to one database per service

GO-API-147, spec `docs/superpowers/specs/2026-12-09-db-per-service-design.md` §6.1 (steps) and §6.3 (checks). The
step list is in the header of `split.sh`.

| Script | Does |
|---|---|
| `guard.sh <project>` | Refuses to start the new compose stack while the legacy `postgres` of `<project>` still holds the live data. `pnpm full:up` and `pnpm dev` run it first. |
| `split.sh -p <project> [--dry-run] [--compose-override-ok]` | The cutover. `--dry-run` runs only the read-only preflight and prints the plan. It writes no file and starts, stops or builds nothing. |
| `backup.sh -p <project> [-o <dir>]` | Step 2 alone: a backup of the legacy database. `split.sh` runs it too. |

## Run

```sh
tools/dev/db-split/split.sh -p dticket-full --dry-run   # preflight only
tools/dev/db-split/split.sh -p dticket-full             # the cutover
pnpm full:up                                           # or full:up:scale: the new stack (guard.sh passes now)
```

- Run the cutover for `dticket` too, if `docker compose -p dticket ps -a postgres` lists a container.
- The compose files are `docker-compose.yml:docker-compose.scale.yml` with the repo `.env`. The script prints the
  files it uses. A different `COMPOSE_FILE`, or any `COMPOSE_ENV_FILES`, is refused before anything is touched,
  unless `--compose-override-ok` is passed. That flag is for throwaway projects on shifted ports only.
- Step 3 stops the Go services, `migrate` and **`pgbouncer`**. In the compose shape of `main`, pgbouncer routes
  every database to the legacy `postgres`, so it is the way host processes (`pnpm dev` binaries, tools) reach it.
  - After the stop, no client session at all may remain on `dticket`, idle sessions included.
  - The same check runs again right before the read-only switch.
  - Otherwise the run lists each offender (application name, client address, user, state; never the query) and
    aborts. Stop that client, for example a `pnpm dev` binary or a psql, then re-run.
- A run that already switched exits 0 and does nothing.

## Output: `.dev/backups/db-split-<UTC ts>/`

| File | Content |
|---|---|
| `globals.sql`, `dticket.dump` | `pg_dumpall --globals-only` and `pg_dump -Fc dticket` (mode 600). `dticket.toc` is their `pg_restore -l`. |
| `counts-before.json` | Exact row counts per table of the legacy database, and the waiting-room sessions by state. |
| `legacy-container.txt` | The legacy container and its **anonymous data volume**. |
| `schema/`, `schema-check.json` | The step 1b dumps and their comparison. |
| `verify.json` | `migrate -verify-copy`: `"mismatches": []` on success. |
| `counts-after.json` | The same counts as `counts-before.json`, on the new databases. |

The marker `.dev/db-split/<project>.switched` records the switch for `guard.sh`.

## Checks after the run

1. `verify.json` has `"mismatches": []`.
2. In `counts-after.json` the sessions by state (`ENDED` included) and every service table equal `counts-before.json`.
   - Absent from the new side, by design: `public.*` (spec §3.3) and the `goose_db_version` tables.
   - A difference can only come from writes between the backup and the quiesce. `verify.json` compares at copy time.
3. `docker compose -p <project> ps -a postgres` shows the container `exited`, not removed.
4. `bash tools/dev/db-split/guard.sh <project>` exits 0.
5. After `pnpm full:up`: every service is healthy, and the `pnpm e2e` smoke subset passes.

## Rules

- **The legacy `postgres` container and its anonymous volume (`legacy-container.txt`) are never removed.**
  - They are the archive and the rollback source.
  - No `down -v`, no `docker volume rm`, no `docker rm` of it.
  - Its database `dticket` is read-only after the switch (`default_transaction_read_only=on`). Starting it again is safe.
- The script never writes to the legacy database before step 7. It reads it with read-only sessions and `pg_dump`.
- The one delete the copy makes is in `commerce`: `commerce.payment_method_config`.
  - Migration `00003_payment_methods.sql` inserts VNPAY and MOMO into the new database before the copy.
  - The copy of `commerce` deletes those rows **inside its own transaction**, then loads the legacy rows, so the
    legacy fees, labels and `enabled` flags win.
  - `-verify-copy` compares that table's rows (checksum), not only their count.
  - Every other target table must be empty before the copy, or the run refuses. The `goose_db_version` tables are
    never copied.
- Redis, Kafka, ClickHouse and s3 are not touched: no stop, no flush, no topic change.

## Re-run after a failure

- **What a failure leaves**
  - On a failure or a Ctrl-C, the script first ends any copy still running inside a new instance.
    - It terminates the copy's server sessions (application name `db-split-copy`), so that copy's transaction rolls
      back and cannot commit later.
    - It then waits until none of the copy's processes is left. An interrupted `docker compose exec` client alone
      would not stop them.
    - It never sends a signal to a process inside a Postgres container. There the postmaster is PID 1 and adopts
      orphans; an adopted process that dies by a signal makes it crash-restart the whole instance.
  - It then restarts the services step 3 stopped, **only if** the legacy database is still writable
    (`SHOW default_transaction_read_only` = `off`).
  - The legacy database is then as before: writable, with the services writing to it.
  - Each service is copied in one transaction. Services copied before the failure keep their rows.
  - The next run refuses with `a target database is not empty` and lists the tables that hold rows.
- **Reset by hand** (no script does it):
  1. Drop each **new** service database the refusal names, on its own instance:

     ```sh
     docker compose -p <project> exec pg-core   psql -U dticket -d postgres -c 'DROP DATABASE identity'
     docker compose -p <project> exec pg-wrcat  psql -U dticket -d postgres -c 'DROP DATABASE catalog'
     docker compose -p <project> exec pg-commerce psql -U dticket -d postgres -c 'DROP DATABASE commerce'
     # waitingroom: pg-wrcat; ticketing, notification: pg-core
     ```

  2. Run `split.sh` again. It re-creates and re-migrates the dropped databases.
- **Never** drop anything on the legacy `postgres` service, and never remove a volume.
- The scratch databases `split_check_<svc>` are dropped by the run itself. A failed run may leave them; the next
  run re-creates them.

## Switch failed (step 7)

- If the `ALTER DATABASE … read_only` itself failed, the database is still writable. The script restarts the
  stopped services, no marker is written, and a re-run starts over (README "Re-run").
- If the database is read-only (or its state cannot be read), the stopped services stay stopped: they would fail
  on it. Finish by hand as below, or roll back (below).
- If the read-only `ALTER` worked but the stop did not, `guard.sh` already passes: the database is read-only.
  Stop the container by hand: `docker compose -p <project> stop postgres`.
- If the marker is missing for a stopped container, write it again from `split.sh` `switch()`, or start the
  container: it is read-only, so `guard.sh` passes.

## Roll back (dev, spec §6.1 step 8)

- **Before the new stack took writes** (ordered; nothing here removes a container or a volume):
  1. Stop the new stack, without `-v`: `pnpm full:down` (for `<project>` = `dticket`: `docker compose --profile dev down`). This stops the three `pg-*` instances and `pgbouncer` of the new compose; their volumes stay.
  2. Start the legacy container: `docker start <project>-postgres-1`. It must run before the next step.
  3. Make the legacy database writable again, **connected to the maintenance database `postgres`**, not to `dticket`:

     ```sh
     docker exec <project>-postgres-1 psql -U dticket -d postgres -c 'ALTER DATABASE dticket RESET default_transaction_read_only'
     docker exec <project>-postgres-1 psql -U dticket -d dticket -Atc 'SHOW default_transaction_read_only'   # off
     ```

     A session connected to `dticket` starts read-only transactions, and PostgreSQL refuses there with
     `ERROR:  cannot execute ALTER DATABASE in a read-only transaction` (checked on postgres:16-alpine, for `RESET`
     and for `SET … = off` alike). `dticket` is the container's `POSTGRES_USER` (set in `docker-compose.yml`).
  4. Remove the marker: `rm .dev/db-split/<project>.switched`. A stale marker would let `guard.sh` pass later while the
     container is stopped again, and the new stack would start on stale databases.
  5. Run the previous compose: `git checkout` of the commit before GO-API-147, then its `pnpm full:up`.
- **Data written to the three new instances since the cutover is not in the legacy database and is lost by this rollback.**
- **After the new stack took writes:** roll forward only, or reset and copy again.
- **A later re-cutover after a rollback:** `split.sh` refuses non-empty targets. Reset the new `pg-*` databases first
  (README "Re-run after a failure", "Reset by hand"); the legacy database must be read-only again, which `split.sh` does
  itself at step 7.

## Restore the legacy backup (last resort)

Restore into a **new** database next to `dticket`, never over it:

```sh
docker compose -p <project> exec -T postgres psql -U dticket -d postgres -c 'CREATE DATABASE dticket_restore'
docker compose -p <project> exec -T postgres pg_restore -U dticket -d dticket_restore --no-owner < .dev/backups/db-split-<ts>/dticket.dump
```
