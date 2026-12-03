// pnpm dev:failover [--flush]: simulate an ElastiCache failover (§9.1). --flush first wipes Redis (data
// loss), then the FAILOVER event goes to queue-http's POST /internal/redis-events like the SNS hook would.
// The controller recovers from PG on its next tick.
import { readFileSync } from 'node:fs';
import { connect } from 'node:net';
import { connect as tlsConnect } from 'node:tls';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:failover refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const base = process.env.QUEUE_HTTP_URL ?? `http://localhost:${process.env.QUEUE_HTTP_PORT ?? 3000}`;
const token = process.env.INTERNAL_TOKEN;
const caFile = process.env.REDIS_CA_FILE;
if (!token) {
  console.error('INTERNAL_TOKEN is not set (see .env.example)');
  process.exit(1);
}

/** One Redis command over a bare RESP connection (AUTH first when the URL has a password); the last reply. */
function redisCommand(url: string, ...args: string[]): Promise<string> {
  const u = new URL(url);
  const enc = (a: string[]) => `*${a.length}\r\n${a.map((x) => `$${Buffer.byteLength(x)}\r\n${x}\r\n`).join('')}`;
  const user = decodeURIComponent(u.username);
  const pass = decodeURIComponent(u.password);
  const auth = pass ? enc(user ? ['AUTH', user, pass] : ['AUTH', pass]) : '';
  const want = pass ? 2 : 1;
  return new Promise((resolve, reject) => {
    const host = u.hostname || 'localhost';
    const port = Number(u.port || 6379);
    const onConnect = () => {
      sock.write(auth + enc(args));
    };
    // rediss:// = TLS, verified against REDIS_CA_FILE (the dev CA from `devtls`, .dev/tls/ca.pem)
    const sock =
      u.protocol === 'rediss:'
        ? tlsConnect({ host, port, servername: host, ...(caFile ? { ca: readFileSync(caFile) } : {}) }, onConnect)
        : connect({ host, port }, onConnect);
    let buf = '';
    sock.setTimeout(10_000, () => sock.destroy(new Error('redis: timeout')));
    sock.on('data', (d) => {
      buf += d.toString();
      const lines = buf.split('\r\n').filter(Boolean); // simple-string / error replies only
      if (lines.length < want) return;
      sock.end();
      const bad = lines.find((l) => l.startsWith('-'));
      if (bad) reject(new Error(`redis: ${bad.slice(1)}`));
      else resolve(lines[want - 1]!.replace(/^\+/, ''));
    });
    sock.on('error', reject);
  });
}

if (process.argv.includes('--flush')) {
  console.log(`redis: FLUSHALL → ${await redisCommand(process.env.REDIS_URL ?? 'rediss://:dticket-redis-dev@localhost:6379/0', 'FLUSHALL')}`);
}
const res = await fetch(`${base}/internal/redis-events`, {
  method: 'POST',
  headers: { 'content-type': 'application/json', 'x-internal-token': token },
  body: JSON.stringify({ type: 'FAILOVER' }),
});
console.log(`POST /internal/redis-events → ${res.status} ${await res.text()}`);
if (!res.ok) process.exitCode = 1;
