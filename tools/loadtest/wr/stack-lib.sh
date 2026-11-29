# Helpers for run-stack.sh (sourced; tested by stack-lib.test.mjs).

# ports_free PORT...: fails, naming each one, when something already accepts connections on 127.0.0.1:PORT.
# A Go service that cannot bind its port exits at once, and whatever holds the port answers in its place:
# nginx round-robins /wr/v1/* onto it (a foreign web app answers 200 text/html, which k6 sees as a join
# with no JSON body).
ports_free() {
  local p taken=0
  for p in "$@"; do
    if (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then
      echo "!! port :$p is already in use (lsof -nP -iTCP:$p -sTCP:LISTEN); free it before starting the bench stack" >&2
      taken=1
    fi
  done
  return "$taken"
}

# pids_alive FILE: fails, naming each one, when a "pid name" line of FILE is no longer running.
pids_alive() {
  local pid name dead=0
  while read -r pid name; do
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "!! $name ($pid) is not running" >&2
      dead=1
    fi
  done <"$1"
  return "$dead"
}

# upstream_conf CONF PORT...: CONF with the server lines of `upstream queue_http { ... }` replaced by one
# `server host.docker.internal:PORT` per PORT (the queue-http replicas run-stack.sh actually starts).
upstream_conf() {
  local conf="$1"; shift
  awk -v ports="$*" '
    /upstream queue_http \{/ { print; inq = 1; n = split(ports, ps, " ")
      for (i = 1; i <= n; i++) printf "    server host.docker.internal:%s max_fails=3 fail_timeout=5s;\n", ps[i]
      next }
    inq && /^[[:space:]]*server / { next }
    inq && /\}/ { inq = 0 }
    { print }
  ' "$conf"
}
