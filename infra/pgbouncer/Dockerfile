FROM alpine:3.20
RUN apk add --no-cache pgbouncer postgresql16-client && adduser -S -H -D pgbouncer
COPY pgbouncer.ini userlist.txt /etc/pgbouncer/
USER pgbouncer
EXPOSE 6432
CMD ["pgbouncer", "/etc/pgbouncer/pgbouncer.ini"]
