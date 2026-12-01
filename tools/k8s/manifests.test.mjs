// deploy/k8s/base (plan services-split Task 15): builds the manifests with `kubectl kustomize` (no cluster needed)
// and checks the rules every workload must keep. `pnpm k8s:validate`; kubectl must be installed.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const out = execFileSync('kubectl', ['kustomize', 'deploy/k8s/base'], { cwd: root, encoding: 'utf8' });
const docs = out.split(/^---$/m).map((d) => d.trim()).filter(Boolean).map((text) => ({
  text,
  kind: /^kind: (\S+)$/m.exec(text)?.[1],
  name: /^metadata:\n(?:  .*\n)*?  name: (\S+)$/m.exec(text)?.[1],
}));
const of = (kind) => docs.filter((d) => d.kind === kind);

const SERVICES = ['identity', 'catalog', 'commerce', 'ticketing', 'notification', 'queue-http', 'queue-controller'];
const GRPC = ['identity', 'catalog', 'commerce'];
// the services with public routes (the edge sends them traffic on their port named http): every one but the controller
const HTTP = { identity: 4021, catalog: 4022, commerce: 4023, ticketing: 4024, notification: 4025, 'queue-http': 3000 };

test('one Deployment, Service, PodDisruptionBudget and ConfigMap per service', () => {
  for (const kind of ['Deployment', 'Service', 'PodDisruptionBudget']) {
    assert.deepEqual(of(kind).map((d) => d.name).sort(), [...SERVICES].sort(), kind);
  }
  for (const s of SERVICES) assert.ok(of('ConfigMap').some((d) => d.name === `dticket-${s}`), `ConfigMap dticket-${s}`);
  assert.ok(of('ConfigMap').some((d) => d.name === 'dticket-common'));
  assert.deepEqual(of('Job').map((d) => d.name).sort(), ['kafkatopics', 'migrate']);
  // Deploy step 3 (operations.md): the migrations, then the event state backfill (as compose's migrate does)
  const migrate = of('Job').find((d) => d.name === 'migrate').text;
  assert.match(migrate, /args:\n\s+- -service=all\n\s+- -backfill-event-state\n/, 'migrate Job args');
  for (const d of docs.filter((x) => x.kind !== 'Namespace')) assert.match(d.text, /^  namespace: dticket$/m, `${d.kind}/${d.name} namespace`);
});

for (const d of of('Deployment')) {
  test(`Deployment ${d.name}: probes, grace period, non-root, read-only root fs, config, resources`, () => {
    const t = d.text;
    for (const re of [
      /livenessProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/healthz\n\s+port: internal/,
      /readinessProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/readyz\n\s+port: internal/,
      /startupProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/healthz\n\s+port: internal/,
      /terminationGracePeriodSeconds: 30$/m,
      /runAsNonRoot: true$/m,
      /runAsUser: 65532$/m,
      /readOnlyRootFilesystem: true$/m,
      /allowPrivilegeEscalation: false$/m,
      /drop:\n\s+- ALL/,
      /configMapRef:\n\s+name: dticket-common/,
      new RegExp(`configMapRef:\\n\\s+name: dticket-${d.name}\\n`),
      new RegExp(`secretRef:\\n\\s+name: dticket-${d.name}\\n`),
      /resources:\n\s+limits:\n\s+cpu: .+\n\s+memory: .+\n\s+requests:\n\s+cpu: .+\n\s+memory: .+/,
      /image: dticket\/(identity|catalog|commerce|ticketing|notification|queue):\S+/,
      /maxUnavailable: 0$/m,
    ]) assert.match(t, re);
    // the probes hit the internal listener, the port named `internal`
    assert.equal((t.match(/port: internal$/gm) ?? []).length, 3, 'three probes on port internal');
    assert.match(t, /- containerPort: \d+\n\s+name: internal/);
  });
}

for (const d of of('Service')) {
  test(`Service ${d.name}: ClusterIP${GRPC.includes(d.name) ? ', gRPC port named grpc' : ''}`, () => {
    assert.match(d.text, /type: ClusterIP$/m);
    if (GRPC.includes(d.name)) assert.match(d.text, /- appProtocol: grpc\n\s+name: grpc\n\s+port: 90\d\d/);
    else assert.doesNotMatch(d.text, /name: grpc$/m);
  });
}

test('the services with public routes expose their http port, apart from the internal one', () => {
  for (const [name, port] of Object.entries(HTTP)) {
    const svc = of('Service').find((d) => d.name === name).text;
    const dep = of('Deployment').find((d) => d.name === name).text;
    assert.match(svc, new RegExp(`- name: http\\n\\s+port: ${port}\\n`), `Service ${name} http ${port}`);
    assert.match(dep, new RegExp(`- containerPort: ${port}\\n\\s+name: http\\n`), `Deployment ${name} http ${port}`);
    const internal = /- containerPort: (\d+)\n\s+name: internal/.exec(dep)?.[1];
    assert.notEqual(Number(internal), port, `${name}: probes and metrics off the routed port`);
  }
  assert.match(of('ConfigMap').find((d) => d.name === 'dticket-ticketing').text, /TICKETING_INTERNAL_ADDR: :9124$/m);
});

test('the gRPC servers and clients mount their mTLS secret', () => {
  for (const d of of('Deployment').filter((x) => x.name !== 'ticketing')) {
    assert.match(d.text, new RegExp(`secretName: dticket-${d.name}-grpc-tls`), d.name);
  }
});
