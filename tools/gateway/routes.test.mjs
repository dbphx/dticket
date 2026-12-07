// Gateway route table (plan services-split Task 15, "Final gateway table"). Parses the three nginx configs and
// checks, for every route of every service's chi router (`go run ./backend/cmd/routes -json`), that each
// listener exposing it sends it to exactly one upstream, the one of the service that serves it, and that a
// listener which must not expose it does not proxy it anywhere.
//
//   node --test tools/gateway/routes.test.mjs
//
// The location matcher follows nginx: `=` exact first, then the longest prefix; a `^~` longest prefix stops
// there, else the first matching regex (`~`, `~*`) in file order wins, else the longest prefix.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');

// ---------- nginx config parser (directives and blocks; enough for our configs) ----------

export function parseNginx(text) {
  const tokens = [];
  let i = 0;
  while (i < text.length) {
    const c = text[i];
    if (c === '#') {
      while (i < text.length && text[i] !== '\n') i++;
    } else if (/\s/.test(c)) {
      i++;
    } else if (c === '{' || c === '}' || c === ';') {
      tokens.push(c);
      i++;
    } else if (c === '"' || c === "'") {
      let j = i + 1;
      while (j < text.length && text[j] !== c) j += text[j] === '\\' ? 2 : 1;
      tokens.push(text.slice(i + 1, j));
      i = j + 1;
    } else {
      let j = i;
      while (j < text.length && !/[\s{};]/.test(text[j])) j++;
      tokens.push(text.slice(i, j));
      i = j;
    }
  }
  let p = 0;
  const block = () => {
    const out = [];
    while (p < tokens.length && tokens[p] !== '}') {
      const words = [];
      while (tokens[p] !== ';' && tokens[p] !== '{') words.push(tokens[p++]);
      const d = { name: words[0], args: words.slice(1), children: null };
      if (tokens[p++] === '{') {
        d.children = block();
        p++; // }
      }
      out.push(d);
    }
    return out;
  };
  return block();
}

// The web image's mode pieces (apps/web/Dockerfile BUILD_MODE): `include /etc/nginx/listeners.d/*.conf` (http) and
// `include /etc/nginx/edge.d/*.conf` (the :80 server) load infra/compose/nginx-mode/<mode>/<dir>/*.conf; a dir the
// mode does not have is an empty glob.
function modeFiles(mode, dir) {
  const d = join(root, 'infra/compose/nginx-mode', mode, dir);
  let names = [];
  try {
    names = readdirSync(d).filter((n) => n.endsWith('.conf')).sort();
  } catch {
    // no such dir in this mode
  }
  return names.map((n) => join(d, n));
}
function expandMode(children, mode) {
  return children.flatMap((d) => {
    const m = d.name === 'include' && /^\/etc\/nginx\/(listeners\.d|edge\.d)\/\*\.conf$/.exec(d.args[0]);
    if (m) {
      assert.ok(mode, `${d.args[0]}: a mode-specific include in a config loaded without a mode`);
      return modeFiles(mode, m[1]).flatMap((f) => expandMode(parseNginx(readFileSync(f, 'utf8')), mode));
    }
    return [d.children ? { ...d, children: expandMode(d.children, mode) } : d];
  });
}

function loadConf(rel, mode) {
  const tree = expandMode(parseNginx(readFileSync(join(root, rel), 'utf8')), mode);
  const http = tree.find((d) => d.name === 'http');
  const upstreams = new Map();
  // the compose config keeps its resolver and upstream groups in /etc/nginx/upstreams.conf (infra/compose/upstreams.conf)
  const inc = http.children.some((d) => d.name === 'include' && d.args[0] === '/etc/nginx/upstreams.conf');
  const upstreamDecls = inc
    ? [...http.children, ...parseNginx(`http { ${readFileSync(join(root, 'infra/compose/upstreams.conf'), 'utf8')} }`).find((d) => d.name === 'http').children]
    : http.children;
  for (const d of upstreamDecls.filter((d) => d.name === 'upstream')) {
    upstreams.set(d.args[0], d.children.filter((s) => s.name === 'server').map((s) => s.args));
  }
  const servers = http.children.filter((d) => d.name === 'server').map((s) => ({
    ports: s.children.filter((d) => d.name === 'listen').map((d) => d.args[0].split(':').pop()),
    directives: s.children.filter((d) => d.name !== 'location'),
    locations: s.children.filter((d) => d.name === 'location').map((l) => {
      const [a, b] = l.args;
      const loc = b === undefined ? { mod: '', path: a } : { mod: a, path: b };
      const pass = l.children.filter((d) => d.name === 'proxy_pass');
      loc.proxies = pass.map((d) => new URL(d.args[0]).host);
      loc.ret = l.children.find((d) => d.name === 'return')?.args ?? null;
      loc.children = l.children;
      loc.text = `location ${l.args.join(' ')}`;
      return loc;
    }),
  }));
  return { rel, http, upstreams, servers, server: (port) => servers.find((s) => s.ports.includes(String(port))) };
}


// The compose image renders /etc/nginx/wr/*.conf from infra/compose/nginx-templates/*.conf.template with the
// Dockerfile's ENV defaults (nginx image envsubst); an include of one is replaced by its rendered directives.
const dockerEnv = Object.fromEntries([...readFileSync(join(root, 'apps/web/Dockerfile'), 'utf8').matchAll(/^ENV\s+(\w+)=(\S+)/gm)].map((m) => [m[1], m[2]]));
function expandIncludes(children) {
  return children.flatMap((d) => {
    const m = d.name === 'include' && /^\/etc\/nginx\/wr\/(.+\.conf)$/.exec(d.args[0]);
    if (!m) return [d];
    const tpl = readFileSync(join(root, 'infra/compose/nginx-templates', `${m[1]}.template`), 'utf8');
    return parseNginx(tpl.replace(/\$\{(\w+)\}/g, (all, k) => dockerEnv[k] ?? all));
  });
}

export function match(server, path) {
  const locs = server.locations;
  const exact = locs.find((l) => l.mod === '=' && l.path === path);
  if (exact) return exact;
  let best = null;
  for (const l of locs) {
    if ((l.mod === '' || l.mod === '^~') && path.startsWith(l.path) && (!best || l.path.length > best.path.length)) best = l;
  }
  if (best?.mod === '^~') return best;
  for (const l of locs) {
    if (l.mod === '~' && new RegExp(l.path).test(path)) return l;
    if (l.mod === '~*' && new RegExp(l.path, 'i').test(path)) return l;
  }
  return best;
}

/** The single upstream a path is proxied to on server, null when it is not proxied (404, static, redirect). */
function upstreamOf(server, path) {
  const l = match(server, path);
  if (!l) return { loc: null, upstream: null };
  assert.ok(l.proxies.length <= 1, `${l.text}: more than one proxy_pass`);
  return { loc: l, upstream: l.proxies[0] ?? null };
}

// ---------- the services' routes ----------

const routes = JSON.parse(
  execFileSync('go', ['run', './backend/cmd/routes', '-json'], { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] }),
);

/** A concrete path for a chi pattern: {param} → a sample segment. */
const samplePath = (pattern) => pattern.replace(/\{[^}]+\}/g, 'a1b2c3').replace(/\*$/, 'x');

const isAdminApi = (p) => p.startsWith('/v1/admin/');
const isWrAdmin = (p) => p.startsWith('/admin/v1/waiting-room/');
const isBuyerApi = (p) => (p.startsWith('/v1/') && !isAdminApi(p)) || p.startsWith('/wr/v1/');
const isDev = (p) => p.startsWith('/dev/');
// the MOCK gateway (commerce, dev / test only): closed on a production edge (nginx-mode/prod/edge.d)
const isMockGateway = (p) => /^\/v1\/payments\/mock(\/|$)/i.test(p);

// Which routes each listener exposes (the final table): null = must not be proxied there.
const exposure = {
  80: (p) => isBuyerApi(p),
  8081: (p) => isAdminApi(p) || isWrAdmin(p),
  3000: () => true, // queue-http's whole table (dev tooling port); only queue-http routes are checked there
  4020: (p) => isDev(p) || isBuyerApi(p) || isAdminApi(p) || isWrAdmin(p) || p === '/healthz',
};

const primary = routes.filter((r) => !r.backup);

test('cmd/routes lists every service with a public router', () => {
  const services = new Set(routes.map((r) => r.service));
  assert.deepEqual([...services].sort(), ['catalog', 'commerce', 'eventlog', 'identity', 'notification', 'queue-http', 'ticketing']);
});

test('no route (method + pattern) is served by two services, but /healthz and backups', () => {
  const seen = new Map();
  for (const r of primary) {
    if (r.pattern === '/healthz') continue;
    const k = `${r.method} ${r.pattern}`;
    assert.ok(!seen.has(k), `${k}: served by ${seen.get(k)} and ${r.service}`);
    seen.set(k, r.service);
  }
  for (const r of routes.filter((r) => r.backup)) {
    assert.ok(seen.has(`${r.method} ${r.pattern}`), `backup ${r.service} ${r.method} ${r.pattern} backs no primary route`);
  }
});

const confs = [
  // the web image: BUILD_MODE=dev (compose `full`) has the :3000 / :4020 tooling listeners, prod has neither
  { rel: 'infra/compose/nginx.conf', mode: 'dev', ports: [80, 8081, 3000, 4020] },
  { rel: 'infra/compose/nginx.conf', mode: 'prod', ports: [80, 8081] },
  { rel: 'infra/local/nginx.conf', ports: [80, 8081, 4020] },
  // the bench stack serves the buyer edge only (k6 and the browsable web pages on :8080)
  { rel: 'tools/loadtest/wr/nginx.bench.conf', ports: [80] },
];

for (const { rel: file, mode, ports } of confs) {
  const rel = mode ? `${file} [${mode}]` : file;
  const conf = loadConf(file, mode);

  test(`${rel}: listeners ${ports.join(', ')}`, () => {
    for (const port of ports) assert.ok(conf.server(port), `no server listens on ${port}`);
  });

  test(`${rel}: every proxy_pass names a declared upstream`, () => {
    for (const s of conf.servers) {
      for (const l of s.locations) {
        for (const u of l.proxies) assert.ok(conf.upstreams.has(u), `${l.text}: unknown upstream ${u}`);
      }
    }
  });

  for (const port of ports) {
    const server = conf.server(port);
    test(`${rel} :${port}: each route reaches exactly the upstream of its service, or none`, () => {
      const errors = [];
      for (const r of primary) {
        if (port === 3000 && r.service !== 'queue-http') continue;
        const path = samplePath(r.pattern);
        const { loc, upstream } = upstreamOf(server, path);
        const want = exposure[port](r.pattern) && !(mode === 'prod' && isMockGateway(r.pattern)) ? r.upstream : null;
        if (r.pattern === '/healthz' && want) {
          // every Go service answers /healthz on its router: any one of them is fine on the facade
          if (!upstream) errors.push(`${r.method} ${path}: not proxied`);
          continue;
        }
        if (upstream !== want) {
          errors.push(`${r.service} ${r.method} ${r.pattern} → ${loc?.text ?? 'no location'} → ${upstream ?? 'not proxied'}, want ${want ?? 'not proxied'}`);
        }
      }
      assert.deepEqual(errors, []);
    });
  }

  test(`${rel}: /readyz and /metrics are never routed`, () => {
    for (const port of ports) {
      for (const p of ['/readyz', '/metrics']) {
        assert.equal(upstreamOf(conf.server(port), p).upstream, null, `:${port} ${p}`);
      }
    }
  });

  test(`${rel}: POST /v1/checkin/enroll is rate-limited per IP (10 r/min, burst 5) wherever it is routed`, () => {
    const zone = conf.http.children.find((d) => d.name === 'limit_req_zone' && d.args.includes('zone=checkin_enroll:1m'));
    assert.ok(zone, 'limit_req_zone checkin_enroll');
    assert.deepEqual(zone.args, ['$binary_remote_addr', 'zone=checkin_enroll:1m', 'rate=10r/m']);
    for (const port of ports.filter((p) => p !== 3000)) {
      const l = match(conf.server(port), '/v1/checkin/enroll');
      if (!l.proxies.length) continue; // not routed on this listener
      assert.equal(l.mod, '=', `:${port}`);
      const lr = l.children.find((d) => d.name === 'limit_req');
      assert.deepEqual(lr?.args, ['zone=checkin_enroll', 'burst=5', 'nodelay'], `:${port} limit_req`);
      assert.deepEqual(l.children.find((d) => d.name === 'limit_req_status')?.args, ['429'], `:${port} 429`);
      const named = conf.server(port).locations.find((x) => x.path === '@checkin_rate_limited');
      assert.ok(named?.ret?.[0] === '429' && named.ret[1].includes('"RATE_LIMITED"'), `:${port} JSON 429`);
      assert.notEqual(match(conf.server(port), '/v1/checkin/heartbeat'), l, `:${port} other device routes are not limited`);
    }
  });

  // GO-API-124 F6 + review round 1 (item 7): the buyer edge limits POST /wr/v1/join and /wr/v1/redeem twice:
  //   * per device: the client IP plus its X-Device-Hash (the IP alone when the header is absent): join 5 r/s
  //     burst 20, redeem 10 r/s burst 40, so buyers behind one carrier NAT IP do not share one bucket;
  //   * per IP, a cap no header can dodge: join 50 r/s burst 500, redeem 100 r/s burst 1000 (sized for a hot
  //     opening where ~1 000 buyers share one carrier IP, each joining once with a retry or two in a minute).
  // Over either: 429 RATE_LIMITED (JSON) with Retry-After. The compose image renders the values from env
  // (WR_EDGE_*; Dockerfile ENV defaults); the local dev config writes the defaults. The bench stack has none.
  if (rel !== 'tools/loadtest/wr/nginx.bench.conf') {
    test(`${rel}: /wr/v1/join and /wr/v1/redeem are rate-limited per device and per client IP on the buyer edge`, () => {
      const want = {
        join: [['wr_join', '$wr_client_key', '5r/s', '20'], ['wr_join_ip', '$binary_remote_addr', '50r/s', '500']],
        redeem: [['wr_redeem', '$wr_client_key', '10r/s', '40'], ['wr_redeem_ip', '$binary_remote_addr', '100r/s', '1000']],
      };
      const http = expandIncludes(conf.http.children);
      const key = http.find((d) => d.name === 'map' && d.args[0] === '$http_x_device_hash' && d.args[1] === '$wr_client_key');
      assert.ok(key, 'map $http_x_device_hash $wr_client_key');
      assert.deepEqual(key.children.map((d) => [d.name, ...d.args]), [['', '$binary_remote_addr'], ['default', '$binary_remote_addr$http_x_device_hash']]);
      for (const [route, zones] of Object.entries(want)) {
        for (const [zone, k, rate] of zones) {
          const z = http.find((d) => d.name === 'limit_req_zone' && d.args.includes(`zone=${zone}:10m`));
          assert.deepEqual(z?.args, [k, `zone=${zone}:10m`, `rate=${rate}`], `${zone} zone`);
        }
        for (const port of ports.filter((p) => p === 80)) {
          const l = match(conf.server(port), `/wr/v1/${route}`);
          assert.equal(l.mod, '=', `:${port} ${route}`);
          assert.deepEqual(l.proxies, ['queue_http'], `:${port} ${route} proxied`);
          const body = expandIncludes(l.children);
          assert.deepEqual(body.filter((d) => d.name === 'limit_req').map((d) => d.args),
            zones.map(([zone, , , burst]) => [`zone=${zone}`, `burst=${burst}`, 'nodelay']), `:${port} ${route} limit_req`);
          assert.deepEqual(body.find((d) => d.name === 'limit_req_status')?.args, ['429'], `:${port} ${route} 429`);
          assert.deepEqual(body.find((d) => d.name === 'error_page')?.args, ['429', '=', '@wr_rate_limited'], `:${port} ${route} JSON`);
        }
      }
      for (const port of ports.filter((p) => p === 80)) {
        const named = conf.server(port).locations.find((x) => x.path === '@wr_rate_limited');
        assert.ok(named?.ret?.[0] === '429' && named.ret[1].includes('"RATE_LIMITED"'), `:${port} JSON 429`);
        assert.ok(named.children.some((d) => d.name === 'add_header' && d.args[0] === 'Retry-After'), `:${port} Retry-After`);
        for (const p of ['/wr/v1/me', '/wr/v1/release', '/wr/v1/status']) {
          const l = match(conf.server(port), p);
          assert.ok(!expandIncludes(l.children).some((d) => d.name === 'limit_req'), `:${port} ${p} not edge-limited`);
        }
      }
    });
  }

  if (ports.includes(80)) {
    test(`${rel} :80: the check-in PWA is static under /checkin/; its shell and service worker are no-cache`, () => {
      const edge = conf.server(80);
      for (const p of ['/checkin/', '/checkin/sw.js', '/checkin/manifest.webmanifest']) {
        const l = match(edge, p);
        assert.equal(l.mod, '=', p);
        assert.equal(l.proxies.length, 0, `${p} is static`);
        assert.deepEqual(l.children.find((d) => d.name === 'add_header')?.args, ['Cache-Control', 'no-cache', 'always'], `${p} no-cache`);
      }
      const assets = match(edge, '/checkin/assets/index-abc.js');
      assert.equal(assets.proxies.length, 0);
      assert.deepEqual(assets.children.find((d) => d.name === 'root')?.args, ['/usr/share/nginx']); // → /usr/share/nginx/checkin/assets/…
      assert.deepEqual(match(edge, '/checkin/').children.find((d) => d.name === 'try_files')?.args, ['/checkin/index.html', '=404']);
      assert.equal(upstreamOf(conf.server(80), '/checkin/sw.js').upstream, null);
    });
  }

  if (ports.includes(80)) {
    const edge = conf.server(80);
    test(`${rel} :80: the final table`, () => {
      const table = [
        ['/wr/v1/status', 'queue_http'],
        ['/wr/v1/join', 'queue_http'],
        ['/v1/auth/otp/request', 'identity'],
        ['/v1/me', 'identity'],
        ['/v1/me/account', 'identity'],
        ['/v1/me/password', 'identity'],
        ['/v1/me/orders', 'commerce'],
        ['/v1/me/orders/a1/payments', 'commerce'],
        ['/v1/me/tickets', 'ticketing'],
        ['/v1/me/tickets/a1', 'ticketing'],
        ['/v1/checkin/enroll', 'ticketing'],
        ['/v1/checkin/heartbeat', 'ticketing'],
        ['/v1/checkin/sync', 'ticketing'],
        ['/v1/admin/shows/a1/checkin/gates', null], // the check-in staff routes: backoffice only
        ['/v1/admin/checkin/devices/a1/revoke', null],
        ['/v1/payments/vnpay/ipn', 'commerce'],
        ['/v1/shows/a1/seats', 'commerce'],
        ['/v1/events', 'catalog'],
        ['/v1/events/some-slug', 'catalog'],
        ['/v1/admin/events', null],
        ['/v1/admin/emails', null],
        ['/v1/admin/trace', null], // the event trace: backoffice only
        ['/v1/admin/risk-flags', null],
        ['/v1/admin/sales', null],
        ['/dev/token', null],
        ['/dev/login', null],
        ['/admin/v1/waiting-room/sessions', null],
        ['/internal/redis-events', null],
        ['/v1/shows/a1', null], // only the seat map is a /v1/shows route
        ['/v1/unknown', null], // no catch-all: an unknown /v1/ path is a 404, never a guess at a service
      ];
      for (const [path, want] of table) assert.equal(upstreamOf(edge, path).upstream, want, path);
      assert.deepEqual(match(edge, '/v1/admin/events').ret?.[0], '404');
      assert.ok(match(edge, '/v1/unknown').ret?.[0] === '404', '/v1/unknown answers 404');
    });

    test(`${rel} :80: /wr/v1/status is cached`, () => {
      const l = match(edge, '/wr/v1/status');
      assert.equal(l.mod, '=');
      assert.ok(l.children.some((d) => d.name === 'proxy_cache'), 'proxy_cache on /wr/v1/status');
    });

    test(`${rel} :80: the waiting page is served at /waiting only, never for /login, /signup or an unknown path`, () => {
      for (const p of ['/login', '/signup']) {
        const l = match(edge, p);
        assert.equal(l.mod, '=', p);
        assert.ok(l.children.some((d) => d.name === 'try_files' && d.args.includes('/login.html')), `${p} serves login.html`);
      }
      const fallback = match(edge, '/no-such-page');
      const tf = fallback.children.find((d) => d.name === 'try_files');
      assert.ok(tf && tf.args.at(-1) === '=404' && !tf.args.some((a) => a.includes('index.html')), 'unknown path → 404');
    });
  }

  if (ports.includes(8081)) {
    const bo = conf.server(8081);
    test(`${rel} :8081: the final table`, () => {
      const table = [
        ['/v1/admin/emails', 'notification'],
        ['/v1/admin/emails/a1/resend', 'notification'],
        ['/v1/admin/trace', 'eventlog'],
        ['/v1/admin/risk-flags', 'commerce'],
        ['/v1/admin/risk-flags/a1/dismiss', 'commerce'],
        ['/v1/admin/sales', 'commerce'],
        ['/v1/admin/sales/summary', 'commerce'],
        ['/v1/admin/sales/export.csv', 'commerce'],
        ['/v1/admin/events', 'catalog'],
        ['/v1/admin/venues/a1/seatmap', 'catalog'],
        ['/v1/admin/shows/a1', 'catalog'],
        ['/v1/admin/shows/a1/cancel', 'catalog'],
        ['/v1/admin/shows/a1/checkin/gates', 'ticketing'],
        ['/v1/admin/shows/a1/checkin/devices', 'ticketing'],
        ['/v1/admin/shows/a1/attendees.csv', 'ticketing'],
        ['/v1/admin/checkin/devices/a1', 'ticketing'],
        ['/v1/admin/checkin/devices/a1/revoke', 'ticketing'],
        ['/v1/admin/checkinx', 'catalog'], // only /v1/admin/checkin/… is ticketing's
        ['/v1/checkin/enroll', null], // the device routes: buyer edge only
        ['/admin/v1/waiting-room/sessions', 'queue_http'],
        ['/dev/token', null],
        ['/v1/me/orders', null],
        ['/wr/v1/join', null],
      ];
      for (const [path, want] of table) assert.equal(upstreamOf(bo, path).upstream, want, path);
      const seatmap = match(bo, '/v1/admin/venues/a1/seatmap');
      assert.ok(seatmap.children.some((d) => d.name === 'client_max_body_size' && d.args[0] === '3m'), 'seat map upload 3 MB');
    });
    test(`${rel}: notification's upstream falls back to commerce`, () => {
      const servers = conf.upstreams.get('notification');
      assert.ok(servers.some((a) => a.includes('backup')), 'a backup server');
    });
  }

  if (ports.includes(4020)) {
    const facade = conf.server(4020);
    test(`${rel} :4020: /dev/ and the :80 + :8081 tables`, () => {
      const table = [
        ['/dev/token', 'identity'],
        ['/dev/customers/a1/status', 'identity'],
        ['/healthz', 'identity'],
        ['/wr/v1/join', 'queue_http'],
        ['/v1/me', 'identity'],
        ['/v1/me/orders', 'commerce'],
        ['/v1/payments/mock/pay', 'commerce'],
        ['/v1/shows/a1/seats', 'commerce'],
        ['/v1/events', 'catalog'],
        ['/v1/admin/events', 'catalog'],
        ['/v1/admin/emails', 'notification'],
        ['/v1/admin/trace', 'eventlog'],
        ['/v1/admin/risk-flags', 'commerce'],
        ['/v1/admin/sales/export.csv', 'commerce'],
        ['/v1/admin/shows/a1/cancel', 'catalog'],
        ['/v1/admin/shows/a1/checkin/gates', 'ticketing'],
        ['/v1/admin/checkin/devices/a1/revoke', 'ticketing'],
        ['/v1/checkin/enroll', 'ticketing'],
        ['/v1/checkin/heartbeat', 'ticketing'],
        ['/admin/v1/waiting-room/sessions', 'queue_http'],
        ['/v1/unknown', null],
      ];
      for (const [path, want] of table) assert.equal(upstreamOf(facade, path).upstream, want, path);
    });
    test(`${rel} :4020: bound to loopback by the stack (dev / compose only)`, () => {
      const text = mode ? modeFiles(mode, 'listeners.d').map((f) => readFileSync(f, 'utf8')).join('\n') : readFileSync(join(root, file), 'utf8');
      assert.match(text, /dev \/ compose only/);
    });
  }

  if (ports.includes(3000)) {
    test(`${rel} :3000: queue-http only`, () => {
      assert.equal(upstreamOf(conf.server(3000), '/admin/v1/waiting-room/sessions').upstream, 'queue_http');
      assert.equal(upstreamOf(conf.server(3000), '/v1/me/orders').upstream, 'queue_http');
    });
  }

  if (file === 'infra/compose/nginx.conf') {
    // the Vite build record (packages/config/vite-build-meta.mjs) stays in a dev dist on disk; nginx never serves it
    test(`${rel}: .build-meta.json is 404 on every path of :80 and :8081`, () => {
      const paths = ['/.build-meta.json', '/checkin/.build-meta.json', '/backoffice/.build-meta.json', '/_web/.build-meta.json', '/x/y/.build-meta.json'];
      for (const port of [80, 8081]) {
        for (const p of paths) {
          const l = match(conf.server(port), p);
          assert.equal(l?.ret?.[0], '404', `:${port} ${p} → ${l?.text}`);
          assert.equal(l.proxies.length, 0, `:${port} ${p}`);
        }
        assert.notEqual(match(conf.server(port), '/checkin/build-meta.json')?.path, '/\\.build-meta\\.json$', 'only that file name');
      }
    });
  }

  if (mode === 'prod') {
    test(`${rel}: no dev listener or /dev/ location; the MOCK gateway is closed; the shared pieces stay`, () => {
      assert.deepEqual(conf.servers.flatMap((s) => s.ports).sort(), ['80', '8081']);
      for (const s of conf.servers) {
        for (const l of s.locations) assert.ok(!l.path.includes('/dev/'), `:${s.ports} ${l.text}`);
        for (const p of ['/dev/token', '/dev/login', '/healthz', '/admin/v1/waiting-room/sessions']) {
          assert.equal(upstreamOf(s, p).upstream, s.ports.includes('8081') && p.startsWith('/admin/') ? 'queue_http' : null, `:${s.ports} ${p}`);
        }
      }
      const edge = conf.server(80);
      for (const p of ['/v1/payments/mock/pay', '/v1/payments/mock/ipn', '/v1/payments/MOCK/ipn', '/v1/payments/Mock/return', '/v1/payments/mock']) {
        assert.equal(upstreamOf(edge, p).upstream, null, p);
        assert.equal(match(edge, p).ret?.[0], '404', p);
      }
      assert.equal(upstreamOf(edge, '/v1/payments/vnpay/ipn').upstream, 'commerce');
      assert.equal(upstreamOf(edge, '/v1/payments/mockery/ipn').upstream, 'commerce'); // only the mock segment
      assert.equal(upstreamOf(edge, '/v1/shows/a1/seats').upstream, 'commerce'); // the other regex still wins its path
      const incs = (s) => s.directives.filter((d) => d.name === 'include').map((d) => d.args[0]);
      assert.ok(incs(edge).includes('/etc/nginx/real_ip.conf'), ':80 real_ip');
      assert.ok(incs(conf.server(8081)).includes('/etc/nginx/real_ip.conf'), ':8081 real_ip');
      assert.ok(incs(conf.server(8081)).includes('/etc/nginx/wr/admin_csp.conf'), ':8081 CSP');
      assert.ok(conf.http.children.some((d) => d.name === 'include' && d.args[0] === '/etc/nginx/wr/wr_limit_zones.conf'), 'wr limit zones');
    });
  }
}

// The backoffice CSP renders from the image env: with the Dockerfile's ENV defaults (what compose runs) it is the dev
// stack's exactly as before the origins became env; the prod values (05-dticket-prod-origins.envsh) leave no local origin.
test('admin_csp.conf.template: dev defaults unchanged, prod origins only from env', () => {
  const tpl = readFileSync(join(root, 'infra/compose/nginx-templates/admin_csp.conf.template'), 'utf8');
  const render = (env) => {
    const d = parseNginx(tpl.replace(/\$\{(\w+)\}/g, (all, k) => env[k] ?? all)).find((x) => x.name === 'add_header');
    return d.args[1].replace(/\s+/g, ' ');
  };
  assert.equal(
    render(dockerEnv),
    "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: http://localhost:8090 http://localhost:8090; connect-src 'self' http://localhost:9000; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'",
  );
  const prod = render({ ...dockerEnv, ADMIN_DEV_CDN_ORIGIN: '', ADMIN_MEDIA_ORIGIN: 'https://media.example.invalid', ADMIN_UPLOAD_ORIGIN: 'https://storage.googleapis.com' });
  assert.doesNotMatch(prod, /localhost|127\.0\.0\.1|http:\/\//);
  assert.match(prod, /img-src 'self' data: https:\/\/media\.example\.invalid;/);
  assert.match(prod, /connect-src 'self' https:\/\/storage\.googleapis\.com;/);
  const guard = readFileSync(join(root, 'infra/compose/nginx-mode/prod/docker-entrypoint.d/05-dticket-prod-origins.envsh'), 'utf8');
  for (const k of ['ADMIN_MEDIA_ORIGIN', 'ADMIN_UPLOAD_ORIGIN']) assert.match(guard, new RegExp(`dticket_origin_ok ${k} `));
  assert.match(guard, /export ADMIN_DEV_CDN_ORIGIN=""/);
});

// The prod origin guard (sourced by the entrypoint and by dticket-nginx-check): one https origin, host[:port] only.
test('05-dticket-prod-origins.envsh: only an https://host[:port] origin, never a local one', () => {
  const guard = join(root, 'infra/compose/nginx-mode/prod/docker-entrypoint.d/05-dticket-prod-origins.envsh');
  const run = (media, upload = 'https://storage.googleapis.com') => {
    try {
      const out = execFileSync('sh', ['-c', `. "${guard}"; printf '%s' "$ADMIN_DEV_CDN_ORIGIN"`], {
        env: { PATH: process.env.PATH, ADMIN_MEDIA_ORIGIN: media, ADMIN_UPLOAD_ORIGIN: upload, ADMIN_DEV_CDN_ORIGIN: 'http://localhost:8090' },
        encoding: 'utf8',
        stdio: ['ignore', 'pipe', 'pipe'],
      });
      return { ok: true, out };
    } catch {
      return { ok: false };
    }
  };
  for (const ok of ['https://media.example.invalid', 'https://media.dticket.vn:8443', 'https://cdn-1.dticket.vn']) {
    assert.deepEqual(run(ok), { ok: true, out: '' }, ok);
  }
  const bad = [
    '', 'http://media.dticket.vn', 'https://', 'https://localhost', 'https://localhost:8090', 'https://127.0.0.1',
    'https://0.0.0.0', 'https://[::1]', 'https://media.dticket.vn/path', 'https://media.dticket.vn/',
    'https://media.dticket.vn; script-src *', 'https://a.vn https://b.vn', "https://media.dticket.vn'", 'https://media.dticket.vn"',
    'https://user@media.dticket.vn', 'https://media.dticket.vn:port', 'https://media.dticket.vn\nhttps://x.vn', ' https://media.dticket.vn',
  ];
  for (const b of bad) assert.equal(run(b).ok, false, JSON.stringify(b));
  assert.equal(run('https://media.dticket.vn', 'https://s3.local host').ok, false, 'upload checked too');
});

test('the matcher follows nginx precedence', () => {
  const s = {
    locations: [
      { mod: '', path: '/v1/', proxies: ['a'] },
      { mod: '^~', path: '/v1/me/orders', proxies: ['b'] },
      { mod: '~', path: '^/v1/me/orders/x$', proxies: ['c'] },
      { mod: '~', path: '^/v1/shows/[^/]+/seats$', proxies: ['d'] },
      { mod: '=', path: '/v1/me', proxies: ['e'] },
      { mod: '', path: '/v1/me', proxies: ['f'] },
    ],
  };
  assert.equal(match(s, '/v1/me/orders/x').proxies[0], 'b'); // ^~ beats the regex
  assert.equal(match(s, '/v1/shows/1/seats').proxies[0], 'd'); // regex beats a plain prefix
  assert.equal(match(s, '/v1/me').proxies[0], 'e'); // = first
  assert.equal(match(s, '/v1/mex').proxies[0], 'f'); // longest prefix
  assert.equal(match(s, '/v1/other').proxies[0], 'a');
});
