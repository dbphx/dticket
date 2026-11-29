// node --test tools/loadtest/wr/stack-lib.test.mjs
// run-stack.sh refuses to start when a port its host processes need is already taken. A foreign process on
// :3001 (a juice-shop container) once answered half of nginx's round-robin /wr/v1/* with 200 text/html: the
// replica that should have listened there had died on "address already in use" and the stack came "up" anyway.
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:http';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const LIB = fileURLToPath(new URL('./stack-lib.sh', import.meta.url));
const sh = (script) => spawnSync('bash', ['-c', `source "${LIB}"; ${script}`], { encoding: 'utf8' });

function listen() {
  return new Promise((resolve) => {
    const srv = createServer((_, res) => res.writeHead(200, { 'content-type': 'text/html' }).end('<html></html>'));
    srv.listen(0, '0.0.0.0', () => resolve(srv));
  });
}

test('ports_free fails on a port something else listens on, naming it', async () => {
  const srv = await listen();
  const { port } = srv.address();
  try {
    const r = await new Promise((resolve) => setImmediate(() => resolve(sh(`ports_free ${port}`))));
    assert.notEqual(r.status, 0, 'a taken port must fail the preflight');
    assert.match(r.stderr, new RegExp(`:${port}`));
  } finally {
    srv.close();
  }
});

test('ports_free passes on free ports', async () => {
  const srv = await listen();
  const { port } = srv.address();
  await new Promise((resolve) => srv.close(resolve));
  const r = sh(`ports_free ${port}`);
  assert.equal(r.status, 0, r.stderr);
});

test('pids_alive fails when a started process has died, naming it', () => {
  const r = sh(`f=$(mktemp); sh -c 'exit 0' & dead=$!; wait $dead; echo "$$ self" >"$f"; echo "$dead queue-http-3001" >>"$f"; pids_alive "$f"`);
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /queue-http-3001/);
});

test('upstream_conf: the queue_http upstream lists exactly the given replica ports', () => {
  const conf = fileURLToPath(new URL('./nginx.bench.conf', import.meta.url));
  const r = sh(`upstream_conf "${conf}" 3000 3002`);
  assert.equal(r.status, 0, r.stderr);
  const up = r.stdout.match(/upstream queue_http \{([\s\S]*?)\}/)[1];
  assert.deepEqual([...up.matchAll(/server host\.docker\.internal:(\d+)/g)].map((m) => m[1]), ['3000', '3002']);
  assert.match(up, /keepalive 256;/);
  assert.match(r.stdout, /upstream api_stub \{\s*server host\.docker\.internal:4020;/);
});
