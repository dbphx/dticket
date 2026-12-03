#!/bin/sh
# Writes PgBouncer's auth file from the environment, then runs PgBouncer. The passwords follow the compose
# file (SVC_DB_PASSWORD for every svc_<schema> role, OWNER_DB_PASSWORD for the owner dticket), so overriding
# them needs no edit here. A " in a password is doubled, as PgBouncer's auth file format requires.
set -eu
dir=/tmp/pgbouncer
mkdir -p "$dir"
umask 077
q() { printf '"%s"' "$(printf '%s' "$1" | sed 's/"/""/g')"; }
svc=${SVC_DB_PASSWORD:-dticket-svc-dev}
{
	printf '%s %s\n' "$(q dticket)" "$(q "${OWNER_DB_PASSWORD:-dticket}")"
	for schema in commerce catalog identity ticketing notification waitingroom; do
		printf '%s %s\n' "$(q "svc_$schema")" "$(q "$svc")"
	done
} >"$dir/userlist.txt"
exec pgbouncer /etc/pgbouncer/pgbouncer.ini
