FROM alpine:3.20
RUN apk add --no-cache pgbouncer postgresql16-client && adduser -S -H -D pgbouncer
COPY pgbouncer.ini /etc/pgbouncer/
COPY --chmod=0755 entrypoint.sh /usr/local/bin/pgbouncer-entrypoint
USER pgbouncer
EXPOSE 6432
# the auth file is written from SVC_DB_PASSWORD / OWNER_DB_PASSWORD at start (entrypoint.sh)
CMD ["pgbouncer-entrypoint"]
