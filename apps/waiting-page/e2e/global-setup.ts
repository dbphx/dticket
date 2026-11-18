// Fails fast, with a clear message, when the local stack is not up. The tests never start it.
const checks: [string, string][] = [
  ['nginx → queue-http  GET /wr/v1/status', 'http://localhost:8080/wr/v1/status'],
  ['queue-http          GET :3000/wr/v1/status', 'http://localhost:3000/wr/v1/status'],
  ['api identity        GET :4020/v1/auth/.well-known/jwks.json', 'http://127.0.0.1:4020/v1/auth/.well-known/jwks.json'],
  ['api dev login       GET :4020/dev/login (IDENTITY_DEV=1)', 'http://127.0.0.1:4020/dev/login?return=http://localhost:8080/waiting'],
  ['waiting page        GET /waiting', 'http://localhost:8080/waiting'],
];

export default async function globalSetup(): Promise<void> {
  const failed: string[] = [];
  for (const [name, url] of checks) {
    try {
      const r = await fetch(url, { signal: AbortSignal.timeout(5_000) });
      if (!r.ok) failed.push(`${name}: HTTP ${r.status}`);
      else if (url.endsWith('/waiting') && !(await r.text()).includes('id="headline"')) {
        failed.push(`${name}: not the waiting page (run \`pnpm -F @dticket/waiting-page build\`)`);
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
