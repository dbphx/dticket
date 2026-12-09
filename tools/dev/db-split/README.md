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
| `globals-final.sql`, `dticket-final-readonly.dump` | Step 7: the same dumps again, taken after the read-only switch and before the stop, so they hold exactly what was copied (mode 600; `dticket-final-readonly.toc` is the `pg_restore -l`). |
| `schema/`, `schema-check.json` | The step 1b dumps and their comparison. |
| `verify.json` | `migrate -verify-copy`: `"mismatches": []` on success. |
| `counts-after.json` | The same counts as `counts-before.json`, on the new databases. |

The marker `.dev/db-split/<project>.switched` records the switch for `guard.sh`, the backup directory, the final dump
and the legacy volume.

**`.dev/` is git-ignored**: `git clean -fdx` deletes the marker and every backup. Copy the backup directory out of
the repo if it must outlive the checkout.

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
  - No `docker compose down` on the project at all (with or without `-v`): without `-f` it removes the stopped
    legacy container; with `-f` it still removes the network `<project>_default` that the stopped container
    references, and `docker start` of it then fails. `pnpm full:down` and `pnpm load:stop` only stop.
  - No `docker volume rm`, no `docker rm` of it.
  - **No `docker container prune`, `docker system prune` or `docker volume prune` on a machine that holds the
    archive.** The first two remove the stopped container; the volume prunes then delete its anonymous volume.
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
- If the final dump failed (the database is read-only, the container still runs, no marker): take it by hand
  ("Take a final dump" below), write the marker, then `docker compose -p <project> stop postgres`.

## Roll back (dev, spec §6.1 step 8)

- **Before the new stack took writes** (ordered; nothing here removes a container, a network or a volume):
  1. Stop the new stack. Never `down`: it removes the network the legacy container needs (see Rules).
     - `dticket-full`: `pnpm full:down`, which is
       `docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full stop`.
     - `dticket` (`pnpm dev`): Ctrl-C the `pnpm dev` binaries, then `docker compose --profile dev stop` (no `-p`: the
       project is the repo directory, `dticket`).

     This stops the three `pg-*` instances and `pgbouncer` of the new compose; containers, network and volumes stay.
  2. Start the legacy container, and wait until it accepts connections:

     ```sh
     docker start <project>-postgres-1
     until docker exec <project>-postgres-1 pg_isready -U dticket -d postgres; do sleep 1; done
     ```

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
  5. Run the previous compose: `git checkout` of the commit before GO-API-147, then its `pnpm full:up` (`dticket`:
     its `pnpm dev`). Compose recreates the `postgres` container there (its definition differs) and keeps its
     anonymous volume. On that commit, stop with `docker compose -p dticket-full --profile full stop`, never its
     `pnpm full:down`: that one is a `down`, which removes the container and leaves the data in a dangling volume.
- **Data written to the three new instances since the cutover is not in the legacy database and is lost by this rollback.**
- **After the new stack took writes:** roll forward only, or reset and copy again.
- **A later re-cutover after a rollback:** `split.sh` refuses non-empty targets. Reset the new `pg-*` databases first
  (README "Re-run after a failure", "Reset by hand"); the legacy database must be read-only again, which `split.sh` does
  itself at step 7.

## Take a final dump (by hand)

`split.sh` takes it at step 7. For a cutover run before that, or to refresh it: start the read-only legacy
container, dump, stop it again (it stays read-only throughout).

```sh
B=.dev/backups/db-split-<ts>   # the run's backup directory (marker: backup=)
docker start <project>-postgres-1
until docker exec <project>-postgres-1 pg_isready -U dticket -d postgres; do sleep 1; done
(umask 077
 docker exec <project>-postgres-1 pg_dump -U dticket -d dticket -Fc >"$B/dticket-final-readonly.dump"
 docker exec <project>-postgres-1 pg_dumpall -U dticket --globals-only >"$B/globals-final.sql")
docker exec -i <project>-postgres-1 pg_restore -l <"$B/dticket-final-readonly.dump" | grep -c ' TABLE DATA '
docker stop <project>-postgres-1
```

## Recover the legacy database if its container is gone

The container was removed (a `compose down`, a prune), but its data may still be there.

- **(a) From the anonymous volume** recorded in `<backup>/legacy-container.txt` (`data_volume=`), if it still
  exists (`docker volume inspect <volume>`). Run the same image as the compose service on it, under a new name:

  ```sh
  docker run --rm -d --name legacy-recover -v <volume>:/var/lib/postgresql/data postgres:16-alpine postgres -c max_connections=200
  until docker exec legacy-recover pg_isready -U dticket -d postgres; do sleep 1; done
  ```

  - No environment is needed: the data directory exists, so the entrypoint skips its init and the
    `POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB` of the compose service (`dticket`, `dticket`, `dticket`)
    are not read. The role `dticket` and the database `dticket` (still read-only) come from the data.
  - No host port: reach it with `docker exec legacy-recover psql -U dticket -d dticket`, or dump it (as in "Take a
    final dump", with `legacy-recover` as the container).
  - `--rm` removes only the `legacy-recover` container on stop. A volume given by name with `-v` is never removed by it.
- **(b) From the dump files** (`globals-final.sql` + `dticket-final-readonly.dump`, else `globals.sql` +
  `dticket.dump`), into a fresh container:

  ```sh
  B=.dev/backups/db-split-<ts>
  docker run -d --name legacy-restore -e POSTGRES_USER=dticket -e POSTGRES_PASSWORD=dticket -e POSTGRES_DB=postgres postgres:16-alpine
  until docker exec legacy-restore pg_isready -U dticket -d postgres; do sleep 1; done
  docker exec -i legacy-restore psql -U dticket -d postgres <"$B/globals-final.sql"   # "role dticket already exists" is expected
  docker exec legacy-restore createdb -U dticket dticket
  docker exec -i legacy-restore pg_restore -U dticket -d dticket <"$B/dticket-final-readonly.dump"
  ```

  The restored `dticket` is writable (`pg_dump -Fc` without `pg_restore -C` does not carry the read-only setting).

## Restore the legacy backup (last resort)

Restore into a **new** database next to `dticket`, never over it:

```sh
docker compose -p <project> exec -T postgres psql -U dticket -d postgres -c 'CREATE DATABASE dticket_restore'
docker compose -p <project> exec -T postgres pg_restore -U dticket -d dticket_restore --no-owner < .dev/backups/db-split-<ts>/dticket.dump
```
