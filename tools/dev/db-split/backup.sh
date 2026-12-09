#!/usr/bin/env bash
# backup.sh -p <project> [-o <dir>]: step 2 of the dev cutover alone (split.sh runs it too): a backup of the legacy
# monolith database dticket of compose project <project> into <dir> (default .dev/backups/db-split-<UTC ts>/):
# globals.sql (pg_dumpall --globals-only), dticket.dump (pg_dump -Fc) checked with pg_restore -l (dticket.toc),
# counts-before.json (exact row counts per table, waiting-room sessions by state) and legacy-container.txt (the
# container and its anonymous data volume: never removed). Reads the legacy database only; the container must run.
# Restore: README.md "Restore the legacy backup".
set -euo pipefail
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/split.sh"

out=""
while [ $# -gt 0 ]; do
  case $1 in
    -p) P=${2:?-p needs a project}; shift 2 ;;
    -o) out=${2:?-o needs a directory}; shift 2 ;;
    *) echo "usage: backup.sh -p <compose project> [-o <dir>]" >&2; exit 2 ;;
  esac
done
[ -n "$P" ] || { echo "usage: backup.sh -p <compose project> [-o <dir>]" >&2; exit 2; }
init_project
[ "$LRUNNING" = true ] || die "$LNAME is not running: the backup reads the running database"
backup_legacy "${out:-$SPLIT_ROOT/.dev/backups/db-split-$(date -u +%Y%m%dT%H%M%SZ)}"
