// Fails fast, with a clear message, when the local stack is not up. The tests never start it.
const checks: [string, string][] = [
  ['nginx → queue-http  GET /wr/v1/status', 'http://localhost:8080/wr/v1/status'],
  ['queue-http          GET :3000/wr/v1/status', 'http://localhost:3000/wr/v1/status'],
  // :4020 is the gateway's api facade (plan services-split Task 8): identity's routes go to the identity service
  ['identity (facade)   GET :4020/v1/auth/.well-known/jwks.json', 'http://127.0.0.1:4020/v1/auth/.well-known/jwks.json'],
  ['dev login (facade)  GET :4020/dev/login (IDENTITY_DEV=1)', 'http://127.0.0.1:4020/dev/login?return=http://localhost:8080/'],
  ['waiting page        GET /waiting', 'http://localhost:8080/waiting'],
  ['web login           GET /login', 'http://localhost:8080/login'],
  ['web events          GET /events', 'http://localhost:8080/events'],
  ['catalog (seeded)    GET /v1/events?status=on_sale', 'http://localhost:8080/v1/events?status=on_sale'],
];

export default async function globalSetup(): Promise<void> {
  const failed: string[] = [];
  for (const [name, url] of checks) {
    try {
      const r = await fetch(url, { signal: AbortSignal.timeout(5_000) });
      if (!r.ok) failed.push(`${name}: HTTP ${r.status}`);
      else if (url.endsWith('/waiting') && !(await r.text()).includes('id="headline"')) {
        failed.push(`${name}: not the waiting page (run \`pnpm pages:build\`)`);
      } else if (url.endsWith('/login') && !(await r.text()).includes('one-time-code')) {
        failed.push(`${name}: not the web login page (run \`pnpm pages:build\`; compose mounts apps/web/dist)`);
      } else if (url.includes('status=on_sale')) {
        const n = ((await r.json()) as { items?: unknown[] }).items?.length ?? 0;
        if (n < 2) failed.push(`${name}: ${n} events on sale, want the 2 seeded ones (run \`pnpm db:seed\`)`);
      }
    } catch (e) {
      failed.push(`${name}: ${(e as Error).message}`);
    }
  }
  if (failed.length) {
    throw new Error(
      'The local stack is not reachable. Start it first with `pnpm dev` (compose + Go queue + Go api with identity),\n'
      + 'then run `pnpm e2e`.\n  - ' + failed.join('\n  - '),
    );
  }
}
