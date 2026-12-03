# wr-stress — waiting-room stress and bot tests against the running compose stack

Unlike `tools/loadtest/wr` (its own bench stack on :8080 / :3000), these run against `pnpm full:up` (project
`dticket-full`) and only touch `[TEST-WR] …` events they create, each with its own queue (qid = eventId); the
shared `main` queue and other sessions are never ended. Report: `docs/superpowers/reports/2026-12-03-waiting-room-stress.md`.

```bash
cd tools/loadtest/wr-stress
node prep.mjs create --capacity=3000 --maxActive=300 --rate=100 [--state=ACTIVE]   # → {eventId, sessionId, qid, showId, ttId}
node gen-tokens.mjs 100000 --out=tokens-100k.json          # /dev/token, fresh id on a phone collision; 15 min tokens
node gen-tokens.mjs --refresh=tokens-100k.json --out=tokens-100k.json   # same customers, new tokens
Q=<qid> SID=<sid> TOKENS_FILE=./tokens-100k.json RATE=1000 ./run.sh storm.js          # pre-queue join storm
Q=<qid> SID=<sid> TOKENS_FILE=./tokens-100k.json ./run.sh open.js -e STATUS_RPS=2000 -e ME_RPS=1500   # opening + CCU
node ordered.mjs <sid> tokens-100k.json ordered.json         # customers in call order (after the opening)
Q=… SID=… SHOW_ID=… TT_ID=… ORDERED=./ordered.json START=<n> BUYERS=600 ./run.sh calling.js   # redeem + order + release
Q=… SID=… SHOW_ID=… TT_ID=… TOKENS_FILE=… REAL=200 SPAM=300 ./run.sh bots-load.js            # bots beside real buyers
node bots-auth.mjs "$(node prep.mjs create --state=ACTIVE …)"   # admission attacks, PASS/FAIL per attack
node invariants-check.mjs                                       # I1–I6 + W1–W5 on the [TEST-WR] events
node slowlog.mjs [--since-id=N]                                 # Redis SLOWLOG with Lua file names
./pg-activity.sh 60                                             # what postgres is busy with, every second
node prep.mjs end <sid>
```

`run.sh` writes `results/<run>.{k6.log,summary.json,json.gz,res.log,stats.log,analysis.txt}`: res.log samples every
2 s the queue's Redis counters (ZCARD active, serving, issued, leader, brakeFactor, the stats second), Redis INFO,
pgbouncer pools and pg_stat_activity; stats.log is `docker stats`; analysis.txt counts answers per route / status /
error code and latency percentiles per request name. Do not edit `run.sh` while a run is in progress (bash reads it
as it goes).
