// Redis SLOWLOG of the compose redis, entries newer than --since-id, with EVALSHA resolved to the waiting room's
// Lua file names (sha1 of common.lua + "\n" + <file>.lua, as backend/internal/wr/store/scripts.go builds them).
//   node slowlog.mjs [--since-id=N] [--top=20]
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync, readdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const args = process.argv.slice(2);
const opt = (n, d) => args.find((a) => a.startsWith(`--${n}=`))?.split('=')[1] ?? d;
const since = Number(opt('since-id', -1));
const top = Number(opt('top', 20));
const luaDir = fileURLToPath(new URL('../../../backend/internal/wr/store/lua/', import.meta.url));
const common = readFileSync(luaDir + 'common.lua', 'utf8');
const names = {};
for (const f of readdirSync(luaDir)) {
  if (!f.endsWith('.lua') || f === 'common.lua') continue;
  names[createHash('sha1').update(`${common}\n${readFileSync(luaDir + f, 'utf8')}`).digest('hex')] = f.slice(0, -4);
}
const contractDir = fileURLToPath(new URL('../../../backend/internal/contracts/wrredis/lua/', import.meta.url));
try {
  for (const f of readdirSync(contractDir)) {
    if (f.endsWith('.lua')) names[createHash('sha1').update(readFileSync(contractDir + f, 'utf8')).digest('hex')] = `contract:${f.slice(0, -4)}`;
  }
} catch {}
const raw = execFileSync('docker', ['exec', 'dticket-full-redis-1', 'redis-cli', '--tls', '--cacert', '/tls/ca.pem', '-a',
  process.env.REDIS_PASSWORD ?? 'dticket-redis-dev', '--no-auth-warning', '--json', 'slowlog', 'get', '128'], { maxBuffer: 64 << 20 }).toString();
const rows = JSON.parse(raw).filter((r) => r[0] > since);
const agg = new Map();
for (const [id, ts, us, argv] of rows) {
  const cmd = String(argv[0]).toLowerCase();
  const name = cmd === 'evalsha' ? names[argv[1]] ?? `sha:${String(argv[1]).slice(0, 8)}` : cmd;
  const a = agg.get(name) ?? { n: 0, max: 0, sum: 0, lastTs: 0 };
  a.n++;
  a.sum += us;
  a.max = Math.max(a.max, us);
  a.lastTs = Math.max(a.lastTs, ts);
  agg.set(name, a);
}
console.log(`slowlog entries > id ${since}: ${rows.length} (ids ${rows.at(-1)?.[0]}..${rows[0]?.[0]})`);
for (const [k, a] of [...agg].sort((x, y) => y[1].max - x[1].max).slice(0, top)) {
  console.log(`  ${k}: n=${a.n} max=${(a.max / 1000).toFixed(1)}ms avg=${(a.sum / a.n / 1000).toFixed(1)}ms last=${new Date(a.lastTs * 1000).toISOString()}`);
}
