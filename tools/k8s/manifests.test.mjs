// deploy/k8s (plan services-split Task 15, scalable-deploy Tasks 9, 11): builds base and the overlays dev, dev-hpa and prod-gcp with
// `kubectl kustomize` (no cluster needed) and checks the rules every workload must keep. `pnpm k8s:validate`;
// kubectl must be installed.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const render = (path) => execFileSync('kubectl', ['kustomize', path], { cwd: root, encoding: 'utf8' })
  .split(/^---$/m).map((d) => d.trim()).filter(Boolean).map((text) => ({
    text,
    kind: /^kind: (\S+)$/m.exec(text)?.[1],
    name: /^metadata:\n(?:  .*\n)*?  name: (\S+)$/m.exec(text)?.[1],
  }));
const docs = render('deploy/k8s/base');

// ---- database per service (GO-API-147, spec 2026-12-09-db-per-service-design §1, §4.1) ----
// the instance (compose service) of each of the eight databases
const INSTANCE = {
  commerce: 'pg-commerce', waitingroom: 'pg-wrcat', catalog: 'pg-wrcat',
  identity: 'pg-core', ticketing: 'pg-core', notification: 'pg-core', kratos_customer: 'pg-core', kratos_staff: 'pg-core',
};
// a service's own DSN key → its database (= its schema, its role svc_<db>)
const SERVICE_DSN = Object.fromEntries(['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification']
  .map((s) => [`${s.toUpperCase()}_DATABASE_URL`, s]));
const OWNER_DSN = Object.fromEntries(Object.keys(INSTANCE).map((db) => [`${db.toUpperCase()}_OWNER_DATABASE_URL`, db]));
// user, host:port and /path of a DSN (compose interpolations such as ${SVC_DB_PASSWORD:-…} sit in the password)
const parseDSN = (dsn) => {
  const m = /^postgres(?:ql)?:\/\/([^:@]+)(?::[^@]*)?@([^/]+)(\/[^?}\s"']*)/.exec(dsn);
  assert.ok(m, `not a DSN: ${dsn}`);
  return { user: m[1], host: m[2], path: m[3] };
};
// the legacy monolith database: only the legacy profile's postgres may still hold it, never a DSN
const LEGACY_DSN = /postgres(?:ql)?:\/\/\S*\/dticket(?:[?"'}\s]|$)/m;
// compose `KEY: value` (or `KEY=value` in a shell script) pairs whose value holds a DSN, also inside ${KEY:-dsn}
const dsnsIn = (text) => [...text.matchAll(/([A-Z_]*DATABASE_URL)["']?\s*[:=]\s*["']?(?:\$\{[A-Z_]+:-)?(postgres(?:ql)?:\/\/[^\s"']+)/g)]
  .map((m) => [m[1], m[2]]);
// a top-level service block of a compose file (two-space key up to the next one)
const composeService = (text, name) => new RegExp(`^  ${name}:.*\\n((?:(?:    .*|\\s*)\\n)*)`, 'm').exec(text)?.[1] ?? '';
const of = (kind, set = docs) => set.filter((d) => d.kind === kind);

const GO_SERVICES = ['identity', 'catalog', 'commerce', 'ticketing', 'notification', 'queue-http', 'queue-controller'];
// web = the nginx gateway (apps/web/Dockerfile, infra/compose/nginx.conf): the edge, no Secret, probes on its own port
const SERVICES = [...GO_SERVICES, 'web'];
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
  assert.match(migrate, /args:\n\s+- -create-databases\n\s+- -service=all\n\s+- -backfill-event-state\n/, 'migrate Job args');
  // the kafkatopics Job authenticates to Managed Kafka (SASL) with an optional Secret; beyond the dev case it must stay
  const kt = of('Job').find((d) => d.name === 'kafkatopics').text;
  assert.match(kt, /- secretRef:[^\n]*\n\s+name: dticket-kafkatopics\n\s+optional: true\n/, 'kafkatopics Job envFrom secretRef dticket-kafkatopics (optional)');
  for (const d of docs.filter((x) => x.kind !== 'Namespace')) assert.match(d.text, /^  namespace: dticket$/m, `${d.kind}/${d.name} namespace`);
});

for (const d of of('Deployment').filter((x) => x.name !== 'web')) {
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
  for (const d of of('Deployment').filter((x) => x.name !== 'ticketing' && x.name !== 'web')) {
    assert.match(d.text, new RegExp(`secretName: dticket-${d.name}-grpc-tls`), d.name);
  }
});

test('base: no Deployment pins spec.replicas (an overlay or an HPA owns the count)', () => {
  for (const d of of('Deployment')) assert.doesNotMatch(d.text, /^  replicas:/m, d.name);
});

test('Deployment web: the nginx gateway keeps the workload rules (probes on http, non-root, read-only fs, no Secret)', () => {
  const t = of('Deployment').find((d) => d.name === 'web').text;
  for (const re of [
    /image: dticket\/web:\S+/,
    /startupProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/\n\s+port: http/,
    /livenessProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/\n\s+port: http/,
    /readinessProbe:\n(?:\s+\w+: \S+\n)*?\s+httpGet:\n\s+path: \/\n\s+port: http/,
    /terminationGracePeriodSeconds: 30$/m,
    /runAsNonRoot: true$/m,
    /runAsUser: 65532$/m,
    /readOnlyRootFilesystem: true$/m,
    /allowPrivilegeEscalation: false$/m,
    /drop:\n\s+- ALL/,
    /configMapRef:\n\s+name: dticket-web\n/,
    /maxUnavailable: 0$/m,
    /resources:\n\s+limits:\n\s+cpu: .+\n\s+memory: .+\n\s+requests:\n\s+cpu: .+\n\s+memory: .+/,
    /- containerPort: 80\n\s+name: http/,
    /- containerPort: 8081\n\s+name: backoffice/,
    /mountPath: \/var\/cache\/nginx/,
    // GO-API-124 F6: the image renders its edge limits into /etc/nginx/wr at start (read-only root fs)
    /mountPath: \/etc\/nginx\/wr\n\s+name: nginx-wr/,
    // the GCLB / kube-proxy keep sending to a terminating pod until its endpoint is removed: nginx keeps serving 15 s
    /lifecycle:\n\s+preStop:\n\s+exec:\n\s+command:\n\s+- sleep\n\s+- "15"/,
  ]) assert.match(t, re);
  assert.doesNotMatch(t, /secretRef:/);
  const svc = of('Service').find((d) => d.name === 'web').text;
  assert.match(svc, /- name: http\n\s+port: 80\n/);
  assert.match(svc, /- name: backoffice\n\s+port: 8081\n/);
});

// ---- overlays ----
const HPA = { web: [2, 6], 'queue-http': [2, 10], commerce: [2, 10], identity: [2, 6], catalog: [2, 6], ticketing: [2, 6], notification: [2, 6] };
const replicasOf = (d) => Number(/^  replicas: (\d+)$/m.exec(d.text)?.[1]);

const dev = render('deploy/k8s/overlays/dev');
test('dev: every Deployment runs one replica, no HPA', () => {
  assert.deepEqual(of('Deployment', dev).map((d) => d.name).sort(), [...SERVICES].sort());
  for (const d of of('Deployment', dev)) assert.equal(replicasOf(d), 1, d.name);
  assert.equal(of('HorizontalPodAutoscaler', dev).length, 0);
});

// dev-hpa (scalable-deploy Task 11): OrbStack Kubernetes, real HPAs, the compose data stack (dticket-full) behind
// OrbStack's container domains; images are compose's dticket-*:local (the Docker image store, never pulled)
const DEV_HPA = { web: [1, 3], 'queue-http': [1, 4], commerce: [1, 4], identity: [1, 2], catalog: [1, 2], ticketing: [1, 2], notification: [1, 2] };
const devHpa = render('deploy/k8s/overlays/dev-hpa');
const devHpaDep = (name) => of('Deployment', devHpa).find((d) => d.name === name).text;
const devHpaCm = (name) => of('ConfigMap', devHpa).find((d) => d.name === name)?.text ?? '';
const IMAGE = { 'queue-http': 'queue', 'queue-controller': 'queue' };

test('dev-hpa: HPA per the table (CPU 60), queue-controller fixed at 1 with none', () => {
  const hpas = of('HorizontalPodAutoscaler', devHpa);
  assert.deepEqual(hpas.map((d) => d.name).sort(), Object.keys(DEV_HPA).sort());
  for (const h of hpas) {
    const [min, max] = DEV_HPA[h.name];
    assert.match(h.text, new RegExp(`scaleTargetRef:\\n\\s+apiVersion: apps/v1\\n\\s+kind: Deployment\\n\\s+name: ${h.name}$`, 'm'), h.name);
    assert.match(h.text, new RegExp(`^  minReplicas: ${min}$`, 'm'), `${h.name} min`);
    assert.match(h.text, new RegExp(`^  maxReplicas: ${max}$`, 'm'), `${h.name} max`);
    assert.match(h.text, /name: cpu\n\s+target:\n\s+averageUtilization: 60\n\s+type: Utilization/, `${h.name} cpu 60`);
    assert.doesNotMatch(devHpaDep(h.name), /^  replicas:/m, `${h.name} has no pinned replicas`);
  }
  assert.equal(replicasOf({ text: devHpaDep('queue-controller') }), 1);
  assert.ok(!hpas.some((h) => h.name === 'queue-controller'));
});

test('dev-hpa: every container runs the local compose image with imagePullPolicy Never; no Jobs', () => {
  assert.deepEqual(of('Deployment', devHpa).map((d) => d.name).sort(), [...SERVICES].sort());
  for (const name of SERVICES) {
    const t = devHpaDep(name);
    const images = [...t.matchAll(/^\s+image: (\S+)$/gm)].map((m) => m[1]);
    const policies = [...t.matchAll(/^\s+imagePullPolicy: (\S+)$/gm)].map((m) => m[1]);
    assert.deepEqual(images, [`dticket-${IMAGE[name] ?? name}:local`], `${name} image`);
    assert.deepEqual(policies, ['Never'], `${name} pull policy`);
  }
  assert.equal(of('Job', devHpa).length, 0, 'migrate and kafkatopics belong to the compose stack');
});

test('dev-hpa: the gateway is published on localhost:18080 (buyer), 18081 (backoffice), 14020 (api facade)', () => {
  const svc = of('Service', devHpa).find((d) => d.name === 'web-local')?.text ?? '';
  assert.match(svc, /^  type: LoadBalancer$/m);
  const ports = [...svc.matchAll(/- name: \S+\n\s+port: (\d+)\n\s+protocol: TCP\n\s+targetPort: (\S+)/g)].map((m) => `${m[1]}->${m[2]}`).sort();
  assert.deepEqual(ports, ['14020->4020', '18080->http', '18081->backoffice']);
  for (const p of ['8080', '8081', '3000', '4020']) assert.doesNotMatch(svc, new RegExp(`^\\s+port: ${p}$`, 'm'), `no clash with compose :${p}`);
});

test('dev-hpa: development mode, Kafka K8S listener and Redis over the OrbStack domains, dev CA mounted', () => {
  const common = devHpaCm('dticket-common');
  assert.match(common, /APP_ENV: development/);
  assert.match(common, /KAFKA_BROKERS: kafka\.dticket-full\.orb\.local:9094/);
  assert.match(common, /KAFKA_TLS: "true"/);
  assert.match(common, /KAFKA_SASL_MECHANISM: PLAIN/);
  assert.match(common, /KAFKA_CA_FILE: \/etc\/dticket\/dev-ca\/ca\.pem/);
  assert.match(common, /REDIS_CA_FILE: \/etc\/dticket\/dev-ca\/ca\.pem/);
  for (const name of GO_SERVICES) {
    assert.match(devHpaDep(name), /mountPath: \/etc\/dticket\/dev-ca\n\s+name: dev-ca\n\s+readOnly: true/, `${name} mounts the dev CA`);
    assert.match(devHpaDep(name), /configMap:\n\s+name: dticket-dev-ca/, name);
    assert.doesNotMatch(devHpaCm(`dticket-${name}`), /NODE_ENV: production/, `${name}: NODE_ENV production would turn the dev mocks off`);
  }
  // compose runs gRPC in plaintext (development): no mTLS files, and the (absent) grpc-tls Secrets are optional
  for (const name of ['identity', 'catalog', 'commerce', 'notification', 'queue-http', 'queue-controller']) {
    assert.match(devHpaCm(`dticket-${name}`), /GRPC_TLS_CERT: ""/, name);
    assert.match(devHpaDep(name), /optional: true\n\s+secretName: dticket-[a-z-]+-grpc-tls/, name);
  }
});

test('dev-hpa: up.sh builds DSNs through PgBouncer (read-write, one database per service), the sale lock straight to pg-wrcat; down.sh only deletes k8s objects', () => {
  const up = readText('tools/dev/autoscale/up.sh');
  const down = readText('tools/dev/autoscale/down.sh');
  assert.match(up, /orbstack/, 'checks the kube context');
  assert.match(up, /v1beta1\.metrics\.k8s\.io/, 'applies metrics-server only when the Metrics API is missing');
  assert.match(up, /deploy\/k8s\/addons\/metrics-server/);
  const dsns = [...up.matchAll(/([A-Z_]+_DATABASE_URL)=["']?(postgres(?:ql)?:\/\/[^"'\s]+)/g)];
  assert.ok(dsns.length >= 7, `a DSN per service, found ${dsns.length}`);
  for (const [, key, dsn] of dsns) {
    const d = parseDSN(dsn);
    if (key === 'CATALOG_SALE_LOCK_DATABASE_URL') {
      assert.equal(`${d.host}${d.path}`, 'pg-wrcat.dticket-full.orb.local:5432/catalog', key);
    } else {
      const svc = SERVICE_DSN[key];
      assert.ok(svc, `${key}: not a service DSN`);
      assert.equal(`${d.host}${d.path}`, `pgbouncer.dticket-full.orb.local:6432/${svc}`, key);
      assert.equal(d.user, `svc_${svc}`, key);
      assert.match(dsn, /target_session_attrs=read-write/, key);
    }
    assert.doesNotMatch(dsn, /default_query_exec_mode/, key);
  }
  assert.doesNotMatch(up, LEGACY_DSN, 'no DSN on the legacy dticket database');
  for (const t of [up, down]) assert.doesNotMatch(t, /docker (compose|stop|rm|kill|volume)|--scale|\bdown -v/, 'never touches the compose stack');
  assert.match(down, /kubectl[^\n]*delete -k deploy\/k8s\/overlays\/dev-hpa/);
});

const prod = render('deploy/k8s/overlays/prod-gcp');
const cm = (name) => of('ConfigMap', prod).find((d) => d.name === name)?.text ?? '';
const dep = (name) => of('Deployment', prod).find((d) => d.name === name).text;
const readText = (rel) => readFileSync(join(root, rel), 'utf8');

test('prod-gcp: HPA per the table (CPU 60), queue-controller fixed at 2 with none', () => {
  const hpas = of('HorizontalPodAutoscaler', prod);
  assert.deepEqual(hpas.map((d) => d.name).sort(), Object.keys(HPA).sort());
  for (const h of hpas) {
    const [min, max] = HPA[h.name];
    assert.match(h.text, new RegExp(`scaleTargetRef:\\n\\s+apiVersion: apps/v1\\n\\s+kind: Deployment\\n\\s+name: ${h.name}$`, 'm'), h.name);
    assert.match(h.text, new RegExp(`^  minReplicas: ${min}$`, 'm'), `${h.name} min`);
    assert.match(h.text, new RegExp(`^  maxReplicas: ${max}$`, 'm'), `${h.name} max`);
    assert.match(h.text, /name: cpu\n\s+target:\n\s+averageUtilization: 60\n\s+type: Utilization/, `${h.name} cpu 60`);
    // an HPA and a pinned count fight: the Deployment must not carry replicas
    assert.doesNotMatch(dep(h.name), /^  replicas:/m, `${h.name} has no pinned replicas`);
  }
  assert.equal(replicasOf({ text: dep('queue-controller') }), 2);
  assert.ok(!hpas.some((h) => h.name === 'queue-controller'));
});

test('prod-gcp: every Deployment spreads over zones and keeps maxUnavailable 0 and a PDB', () => {
  for (const name of SERVICES) {
    assert.match(dep(name), new RegExp(`topologySpreadConstraints:\\n(?:.*\\n)*?\\s+- labelSelector:\\n\\s+matchLabels:\\n\\s+app.kubernetes.io/name: ${name}\\n\\s+maxSkew: 1\\n\\s+topologyKey: topology.kubernetes.io/zone\\n`), `${name} zone spread`);
    assert.match(dep(name), /maxUnavailable: 0$/m, name);
    assert.ok(of('PodDisruptionBudget', prod).some((d) => d.name === name), `PDB ${name}`);
  }
});

test('prod-gcp: Kafka over TLS with SASL PLAIN, Redis CA mounted, no CA file for Kafka (system roots)', () => {
  const common = cm('dticket-common');
  assert.match(common, /KAFKA_TLS: "true"/);
  assert.match(common, /KAFKA_SASL_MECHANISM: PLAIN|KAFKA_SASL_MECHANISM: "PLAIN"/);
  assert.match(common, /KAFKA_CA_FILE: ""/);
  assert.match(common, /REDIS_CA_FILE: \/etc\/dticket\/redis-ca\/ca\.pem/);
  assert.doesNotMatch(common, /KAFKA_BROKERS: "kafka-0\.kafka/, 'brokers are the managed cluster, not the base placeholder');
  for (const name of ['identity', 'commerce', 'queue-http', 'queue-controller']) {
    assert.match(dep(name), /name: redis-ca\n\s+readOnly: true/, `${name} mounts the Redis CA`);
    assert.match(dep(name), /configMap:\n\s+name: dticket-redis-ca/, name);
  }
});

// The prod web image refuses to start without https, non-local backoffice CSP origins
// (infra/compose/nginx-mode/prod/docker-entrypoint.d/05-dticket-prod-origins.envsh).
test('prod-gcp: the web ConfigMap sets the backoffice CSP origins (https, not local)', () => {
  const web = cm('dticket-web');
  for (const k of ['ADMIN_MEDIA_ORIGIN', 'ADMIN_UPLOAD_ORIGIN']) {
    const m = new RegExp(`${k}: "?(\\S+?)"?\\n`).exec(web);
    assert.ok(m, `${k} in dticket-web`);
    assert.match(m[1], /^https:\/\/[^\s/]+$/, k);
    assert.doesNotMatch(m[1], /localhost|127\.0\.0\.1/, k);
  }
});

test('prod-gcp: API_TASK_COUNT is only the heartbeat fallback ("2")', () => {
  assert.match(cm('dticket-commerce'), /API_TASK_COUNT: "2"/);
  assert.match(readText('deploy/k8s/overlays/prod-gcp/config.yaml'), /fallback[^\n]*\n(?:\s*#[^\n]*\n)*\s*API_TASK_COUNT: "2"/i);
});

test('prod-gcp: every *_DATABASE_URL sample carries target_session_attrs=read-write; the sale lock DSN is direct', () => {
  const files = ['config.yaml', 'kustomization.yaml'].map((f) => readText(`deploy/k8s/overlays/prod-gcp/${f}`)).join('\n');
  const samples = [...files.matchAll(/^.*?([A-Z_]*_DATABASE_URL)\b.*?(postgres(?:ql)?:\/\/\S+)/gm)];
  assert.ok(samples.length >= 7, `expected a DSN sample per service, found ${samples.length}`);
  for (const [, key, dsn] of samples) {
    if (key === 'CATALOG_SALE_LOCK_DATABASE_URL' || key === 'DATABASE_URL' || key.endsWith('_OWNER_DATABASE_URL')) {
      assert.match(dsn, /:5432\//, `${key} sample goes straight to Postgres :5432`);
    } else {
      assert.match(dsn, /target_session_attrs=read-write/, `${key} sample`);
      assert.doesNotMatch(dsn, /default_query_exec_mode/, `${key} sample`);
    }
  }
});

// spec §1 / §4.2: every sample names its own database on its instance placeholder (A commerce; B waitingroom, catalog, the
// sale lock on :5432; C identity, ticketing, notification); the pooled ones go to :6432
const INSTANCE_IP = { 'pg-commerce': 'A_IP', 'pg-wrcat': 'B_IP', 'pg-core': 'C_IP' };
test('prod-gcp: every DSN sample is /<svc> on its instance placeholder (A_IP, B_IP, C_IP), none on /dticket', () => {
  const text = readText('deploy/k8s/overlays/prod-gcp/config.yaml');
  const samples = [...text.matchAll(/^#\s+([A-Z_]*DATABASE_URL)=(postgres(?:ql)?:\/\/\S+)/gm)];
  const seen = new Set();
  for (const [, key, dsn] of samples) {
    const d = parseDSN(dsn);
    const owner = OWNER_DSN[key];
    const svc = key === 'CATALOG_SALE_LOCK_DATABASE_URL' ? 'catalog' : owner ?? SERVICE_DSN[key];
    assert.ok(svc, `${key}: not a service DSN`);
    seen.add(key);
    const port = key === 'CATALOG_SALE_LOCK_DATABASE_URL' || owner ? 5432 : 6432; // the owner DSN of migrate is direct too
    assert.equal(d.path, `/${svc}`, key);
    assert.equal(d.host, `${INSTANCE_IP[INSTANCE[svc]]}:${port}`, key);
    assert.equal(d.user, owner ? 'dticket' : `svc_${svc}`, key);
    if (!owner) assert.match(dsn, new RegExp(`search_path=${svc}(&|$)`), key);
  }
  for (const k of [...Object.keys(SERVICE_DSN), 'CATALOG_SALE_LOCK_DATABASE_URL']) assert.ok(seen.has(k), `a sample of ${k}`);
  assert.doesNotMatch(text, LEGACY_DSN);
  assert.doesNotMatch(text, /PRIVATE_IP|PG_LEGACY_DATABASE/);
  // fresh provisioning (task 9 ruling): no live-split runbook
  assert.ok(!existsSync(join(root, 'ops/runbooks/db-split.md')));
});

test('README: dticket-migrate holds the six <SVC>_OWNER_DATABASE_URL and no DATABASE_URL; a wrong DSN path is a crash loop; the replace list names the admin origins', () => {
  const readme = readText('deploy/k8s/README.md');
  const row = /^\| `dticket-migrate` \|(.*)$/m.exec(readme)?.[1];
  assert.ok(row, 'dticket-migrate row');
  for (const k of Object.keys(OWNER_DSN).filter((k) => !k.startsWith('KRATOS'))) assert.match(row, new RegExp(`\`${k}\``), k);
  assert.match(row, /No `DATABASE_URL`/);
  assert.doesNotMatch(row.replace(/No `DATABASE_URL`/, '').replace(/\w+_OWNER_DATABASE_URL/g, ''), /DATABASE_URL/);
  assert.match(readme, /VerifyDatabase/);
  assert.match(readme, /crash loop/i);
  assert.match(readme, /replace before deploy[\s\S]*ADMIN_MEDIA_ORIGIN[\s\S]*ADMIN_UPLOAD_ORIGIN/i);
});

// platform.RemovedMode callers (backend/internal/api/config.go removedModes, catalog_config.go, wr/config/config.go): the
// keys selected a cross-database mode; what is left of each is a single accepted value with no code behind it
const REMOVED_KEYS = ['CUSTOMER_SOURCE', 'SALE_STATE_SOURCE', 'GUARD_QUEUE_SOURCE', 'TICKETING_MODE', 'NOTIFICATION_MODE',
  'AVAILABILITY_SOURCE', 'WR_AVAILABILITY_SOURCE', 'WR_ORDER_EVENTS'];
const REMOVED_VALUES = [['IDENTITY_MODE', 'inprocess'], ['IDENTITY_MODE', 'remote']]; // commerce's IDENTITY_MODE; the queue's real|mock stays
test('deploy/k8s: no removed cross-database setting (RemovedMode) is set in any ConfigMap, base or overlay', () => {
  for (const [name, set] of [['base', docs], ['dev', dev], ['dev-hpa', devHpa], ['prod-gcp', prod]]) {
    for (const c of of('ConfigMap', set)) {
      for (const k of REMOVED_KEYS) assert.doesNotMatch(c.text, new RegExp(`^\\s+${k}:`, 'm'), `${name} ${c.name} ${k}`);
      for (const [k, v] of REMOVED_VALUES) assert.doesNotMatch(c.text, new RegExp(`^\\s+${k}:\\s*"?${v}"?\\s*(#.*)?$`, 'm'), `${name} ${c.name} ${k}=${v}`);
    }
  }
  const files = execFileSync('find', ['deploy/k8s', '-type', 'f'], { cwd: root, encoding: 'utf8' }).split('\n').filter(Boolean);
  for (const f of files) {
    const t = readText(f);
    for (const k of REMOVED_KEYS) assert.doesNotMatch(t, new RegExp(`^\\s*(?:-\\s*)?${k}[:=]`, 'm'), `${f} ${k}`);
  }
});

// spec §8: the pool gauges carry the instance name; the instance of each service's database is spec §1
const PG_INSTANCE_OF = { identity: 'identity', catalog: 'catalog', commerce: 'commerce', ticketing: 'ticketing', notification: 'notification',
  'queue-http': 'waitingroom', 'queue-controller': 'waitingroom' };
test('every service ConfigMap sets PG_INSTANCE to the instance of its database (spec §1), in base and every overlay', () => {
  for (const [name, set] of [['base', docs], ['dev', dev], ['dev-hpa', devHpa], ['prod-gcp', prod]]) {
    for (const [svc, db] of Object.entries(PG_INSTANCE_OF)) {
      const c = of('ConfigMap', set).find((d) => d.name === `dticket-${svc}`)?.text ?? '';
      assert.match(c, new RegExp(`^  PG_INSTANCE: "?${INSTANCE[db]}"?$`, 'm'), `${name} dticket-${svc}`);
    }
    for (const svc of ['web']) assert.doesNotMatch(of('ConfigMap', set).find((d) => d.name === `dticket-${svc}`)?.text ?? '', /PG_INSTANCE/);
  }
});

test('prod-gcp: the catalog Deployment receives CATALOG_SALE_LOCK_DATABASE_URL from its Secret, documented in the README', () => {
  assert.match(dep('catalog'), /secretRef:\n\s+name: dticket-catalog\n/);
  // the key is a Secret value, never a ConfigMap one
  for (const c of of('ConfigMap', prod)) assert.doesNotMatch(c.text, /^\s+CATALOG_SALE_LOCK_DATABASE_URL:/m, c.name);
  const readme = readText('deploy/k8s/README.md');
  assert.match(readme, /\| `dticket-catalog` \|[^\n]*`CATALOG_SALE_LOCK_DATABASE_URL`/);
  assert.match(readText('deploy/k8s/overlays/prod-gcp/config.yaml'), /CATALOG_SALE_LOCK_DATABASE_URL/);
});

test('prod-gcp: nginx trusts X-Forwarded-For from the GCLB ranges and the Gateway IP only (real_ip.conf)', () => {
  const real = cm('dticket-web-real-ip');
  const conf = /real_ip\.conf: \|\n((?:    .*\n?)+)/.exec(real)?.[1] ?? '';
  const from = [...conf.matchAll(/^\s*set_real_ip_from\s+(\S+);/gm)].map((m) => m[1]).sort();
  // the GCLB ranges, plus the Gateway's reserved static IP (placeholder): the ALB appends its forwarding-rule IP to
  // X-Forwarded-For, and real_ip_recursive must skip it to reach the buyer
  assert.deepEqual(from, ['130.211.0.0/22', '35.191.0.0/16', 'LB_STATIC_IP/32']);
  assert.match(of('Gateway', prod)[0].text, /addresses:\n\s+- type: NamedAddress\n\s+value: dticket-lb-ip/);
  assert.match(conf, /real_ip_header X-Forwarded-For;/);
  assert.match(conf, /real_ip_recursive on;/);
  assert.doesNotMatch(conf, /\b(10\.|172\.(1[6-9]|2\d|3[01])\.|192\.168\.)/, 'no RFC1918 range');
  const web = dep('web');
  assert.match(web, /mountPath: \/etc\/nginx\/real_ip\.conf\n\s+name: real-ip\n\s+readOnly: true\n\s+subPath: real_ip\.conf/);
  assert.match(web, /configMap:\n\s+name: dticket-web-real-ip/);
});

test('prod-gcp: Workload Identity, one ServiceAccount per Go service, wired into its Deployment', () => {
  const sas = of('ServiceAccount', prod);
  assert.deepEqual(sas.map((d) => d.name).sort(), [...GO_SERVICES].sort());
  for (const sa of sas) {
    assert.match(sa.text, new RegExp(`iam\\.gke\\.io/gcp-service-account: dticket-${sa.name}@PROJECT_ID\\.iam\\.gserviceaccount\\.com`), sa.name);
    assert.match(dep(sa.name), new RegExp(`serviceAccountName: ${sa.name}$`, 'm'), sa.name);
  }
});

test('prod-gcp: Gateway API on the global external managed class, route to web, Cloud Armor policy', () => {
  assert.match(of('Gateway', prod)[0].text, /gatewayClassName: gke-l7-global-external-managed/);
  assert.match(of('HTTPRoute', prod)[0].text, /backendRefs:\n\s+- name: web\n\s+port: 80/);
  assert.doesNotMatch(of('HTTPRoute', prod).map((d) => d.text).join('\n'), /8081|backoffice/, 'the backoffice listener is not public');
  assert.match(of('GCPBackendPolicy', prod)[0].text, /securityPolicy: dticket-armor/);
  assert.match(of('GCPBackendPolicy', prod)[0].text, /name: web\n/);
});

test('prod-gcp: NetworkPolicy lets only the GCLB ranges reach web, on its serving ports', () => {
  const web = of('NetworkPolicy', prod).find((d) => d.name === 'web-from-gclb');
  assert.ok(web, 'web policy');
  const cidrs = [...web.text.matchAll(/cidr: (\S+)/g)].map((m) => m[1]).sort();
  assert.deepEqual(cidrs, ['130.211.0.0/22', '35.191.0.0/16']);
  assert.match(web.text, /app\.kubernetes\.io\/name: web/);
  assert.deepEqual([...web.text.matchAll(/port: (\d+)/g)].map((m) => m[1]).sort(), ['80', '8081']);
  assert.doesNotMatch(web.text, /podSelector:\n\s+matchLabels:\n\s+app\.kubernetes\.io\/part-of/, 'no pod may reach web');
});

test('web binds :80 as non-root through the unprivileged-port sysctl', () => {
  assert.match(of('Deployment').find((d) => d.name === 'web').text, /sysctls:\n\s+- name: net\.ipv4\.ip_unprivileged_port_start\n\s+value: "0"/);
});

for (const [env, set] of [['dev', dev], ['dev-hpa', devHpa], ['prod-gcp', prod]]) {
  test(`${env}: web mounts upstreams.conf with kube-dns and FQDN upstream servers`, () => {
    const web = of('Deployment', set).find((d) => d.name === 'web').text;
    assert.match(web, /mountPath: \/etc\/nginx\/upstreams\.conf\n\s+name: upstreams\n\s+readOnly: true\n\s+subPath: upstreams\.conf/);
    assert.match(web, /configMap:\n\s+name: dticket-web-upstreams/);
    const cmText = of('ConfigMap', set).find((d) => d.name === 'dticket-web-upstreams')?.text ?? '';
    assert.match(cmText, /resolver kube-dns\.kube-system\.svc\.cluster\.local valid=10s/);
    assert.doesNotMatch(cmText, /127\.0\.0\.11/);
    const servers = [...cmText.matchAll(/^\s*server (\S+?);?\s/gm)].map((m) => m[1]);
    assert.ok(servers.length >= 7, 'every upstream group declares its server');
    for (const sv of servers) assert.match(sv, /^[a-z-]+\.dticket\.svc\.cluster\.local:\d+$/, sv);
    // the one server is the Service's ClusterIP (kube-proxy balances the pods): never ejected by max_fails
    assert.doesNotMatch(cmText, /max_fails|fail_timeout/, 'no max_fails / fail_timeout on a ClusterIP server');
    // same groups, ports and options as infra/compose/upstreams.conf, less compose's per-replica max_fails / fail_timeout
    const compose = readText('infra/compose/upstreams.conf');
    const names = (t) => [...t.matchAll(/^\s*upstream (\S+) \{/gm)].map((m) => m[1]).sort();
    assert.deepEqual(names(cmText), names(compose));
    const ports = (t) => [...t.matchAll(/^\s*server \S+?:(\d+) (.*?);?$/gm)]
      .map((m) => `${m[1]} ${m[2].replace(/;$/, '').replace(/ max_fails=\d+ fail_timeout=\w+/, '')}`).sort();
    assert.deepEqual(ports(cmText), ports(compose));
  });
}

// base's `namespace:` does not reach what an overlay or a component adds (HPAs, the upstreams ConfigMap, ...): each
// overlay sets it again, or those objects land in `default` (found applying dev-hpa on a real cluster)
const CLUSTER_SCOPED = new Set(['Namespace', 'GatewayClass']);
for (const [env, set] of [['dev', dev], ['dev-hpa', devHpa], ['prod-gcp', prod]]) {
  test(`${env}: every namespaced object is in namespace dticket`, () => {
    for (const d of set.filter((x) => !CLUSTER_SCOPED.has(x.kind))) assert.match(d.text, /^  namespace: dticket$/m, `${d.kind}/${d.name}`);
  });
}

// every allowed ingress edge: [target service, port, sources]; the source of the code that needs it is in the README
const ALL_HTTP = { identity: 4021, catalog: 4022, commerce: 4023, ticketing: 4024, notification: 4025, 'queue-http': 3000 };
const GRPC_EDGES = { 9021: ['commerce', 'queue-http'], 9023: ['catalog', 'notification'] };
const JWKS_EXTRA = { 4021: ['commerce', 'queue-http', 'ticketing'], 3000: ['commerce'] };
const INTERNAL = { identity: 9121, catalog: 9122, commerce: 9020, ticketing: 9124, notification: 9125, 'queue-http': 3090, 'queue-controller': 3100 };
const edgesOf = (np) => {
  const rules = np.text.split(/^  - from:$/m).slice(1);
  return rules.flatMap((r) => {
    const ports = [...r.matchAll(/port: (\d+)/g)].map((m) => Number(m[1]));
    const src = [...r.matchAll(/app\.kubernetes\.io\/name: (\S+)/g)].map((m) => m[1]);
    const ns = /kubernetes\.io\/metadata\.name: (\S+)/.exec(r)?.[1];
    return ports.map((port) => ({ port, from: ns ? [`ns:${ns}`] : src.sort() }));
  });
};
test('prod-gcp: one NetworkPolicy per Go service lets only its real callers reach each port', () => {
  const nps = of('NetworkPolicy', prod);
  for (const svc of GO_SERVICES) {
    const np = nps.find((d) => d.name === `${svc}-ingress`);
    assert.ok(np, `${svc}-ingress`);
    assert.match(np.text, new RegExp(`podSelector:\\n\\s+matchLabels:\\n\\s+app\\.kubernetes\\.io/name: ${svc}\\n`));
    assert.doesNotMatch(np.text, /ipBlock|0\.0\.0\.0\/0|part-of/, svc);
    const want = [];
    if (ALL_HTTP[svc]) want.push({ port: ALL_HTTP[svc], from: ['web', ...(JWKS_EXTRA[ALL_HTTP[svc]] ?? [])].sort() });
    for (const [port, from] of Object.entries(GRPC_EDGES)) if ((port === '9021' && svc === 'identity') || (port === '9023' && svc === 'commerce')) want.push({ port: Number(port), from });
    want.push({ port: INTERNAL[svc], from: ['ns:gmp-system'] });
    const key = (e) => `${e.port}<-${e.from.join(',')}`;
    assert.deepEqual(edgesOf(np).map(key).sort(), want.map(key).sort(), svc);
  }
  // web cannot reach any gRPC port, or any internal one
  for (const np of nps.filter((d) => d.name !== 'web-from-gclb')) {
    for (const e of edgesOf(np).filter((x) => [9021, 9022, 9023, 9024].includes(x.port))) assert.ok(!e.from.includes('web'), `${np.name} :${e.port}`);
  }
  assert.ok(!nps.some((d) => d.name === 'services-from-dticket'), 'the blanket policy is gone');
  // Jobs (migrate, kafkatopics) take no ingress: no policy names them
  for (const np of nps) assert.doesNotMatch(np.text, /name: (migrate|kafkatopics)\n/);
});

// ---- compose: three Postgres instances, PgBouncer routes per database (GO-API-147, spec §4.1) ----
test('compose: every DSN names its own database on the right instance; no DSN on the legacy dticket database', () => {
  for (const file of ['docker-compose.yml', 'docker-compose.scale.yml']) {
    const text = readText(file);
    assert.doesNotMatch(text, LEGACY_DSN, `${file}: a DSN on /dticket`);
    for (const [key, dsn] of dsnsIn(text)) {
      const d = parseDSN(dsn);
      if (key === 'CATALOG_SALE_LOCK_DATABASE_URL') {
        // a session advisory lock: straight to instance B, never through the transaction pooler
        assert.equal(`${d.user}@${d.host}${d.path}`, 'svc_catalog@pg-wrcat:5432/catalog', `${file} ${key}`);
        assert.match(dsn, /search_path=catalog\b/, `${file} ${key}`);
      } else if (OWNER_DSN[key]) {
        const db = OWNER_DSN[key];
        assert.equal(`${d.user}@${d.host}${d.path}`, `dticket@${INSTANCE[db]}:5432/${db}`, `${file} ${key}`);
      } else {
        const svc = SERVICE_DSN[key];
        assert.ok(svc, `${file}: ${key} is neither a service, an owner nor the sale-lock DSN`);
        assert.equal(`${d.user}@${d.host}${d.path}`, `svc_${svc}@pgbouncer:6432/${svc}`, `${file} ${key}`);
        assert.match(dsn, new RegExp(`search_path=${svc}&target_session_attrs=read-write`), `${file} ${key}`);
      }
    }
  }
  const compose = readText('docker-compose.yml');
  const keys = dsnsIn(compose).map(([k]) => k);
  for (const k of [...Object.keys(SERVICE_DSN), ...Object.keys(OWNER_DSN), 'CATALOG_SALE_LOCK_DATABASE_URL']) {
    assert.ok(keys.includes(k), `docker-compose.yml sets ${k}`);
  }
  const migrate = composeService(compose, 'migrate');
  assert.match(migrate, /command: \["-create-databases", "-service=all", "-seed", "-backfill-event-state"\]/);
  assert.deepEqual(dsnsIn(migrate).map(([k]) => k).sort(), Object.keys(OWNER_DSN).sort(), 'migrate gets the eight owner DSNs, nothing else');
  for (const inst of ['pg-commerce', 'pg-wrcat', 'pg-core']) assert.match(migrate, new RegExp(`${inst}: \\{ condition: service_healthy \\}`), `migrate after ${inst}`);
});

test('compose: pg-commerce, pg-wrcat, pg-core on postgres:16-alpine with named volumes; the legacy postgres only in profile legacy', () => {
  const compose = readText('docker-compose.yml');
  const want = { 'pg-commerce': [5441, 150], 'pg-wrcat': [5442, 150], 'pg-core': [5443, 200] };
  for (const [name, [port, max]] of Object.entries(want)) {
    const s = composeService(compose, name);
    assert.match(s, /image: postgres:16-alpine$/m, name);
    assert.match(s, new RegExp(`max_connections=${max}"`), `${name} max_connections`);
    assert.match(s, new RegExp(`ports: \\["127\\.0\\.0\\.1:${port}:5432"\\]`), `${name} port`);
    assert.match(s, new RegExp(`volumes: \\["${name}:/var/lib/postgresql/data"\\]`), `${name} volume`);
    // the first instance defines the shared healthcheck (&pg-health), the others reuse it
    assert.match(s, /healthcheck: (?:\*pg-health$|&pg-health\n\s+test: \["CMD-SHELL", "pg_isready)/m, `${name} healthcheck`);
    assert.doesNotMatch(s, /profiles:/, `${name} runs in every profile`);
    assert.match(compose, new RegExp(`^  ${name}:`, 'm'), `volume ${name}`);
  }
  const volumes = /^volumes:\n((?:  .*\n?)*)/m.exec(compose)?.[1] ?? '';
  for (const name of Object.keys(want)) assert.match(volumes, new RegExp(`^  ${name}:`, 'm'), `named volume ${name}`);
  const legacy = composeService(compose, 'postgres');
  assert.match(legacy, /profiles: \["legacy"\]/);
  assert.doesNotMatch(legacy, /ports:/, 'the legacy database publishes no host port');
  assert.doesNotMatch(legacy, /volumes:/, 'its anonymous volume (image VOLUME) stays as it is');
  const bouncer = composeService(compose, 'pgbouncer');
  for (const inst of Object.keys(want)) assert.match(bouncer, new RegExp(`${inst}: \\{ condition: service_healthy \\}`), `pgbouncer after ${inst}`);
  assert.doesNotMatch(bouncer, /postgres: \{/, 'pgbouncer never waits for the legacy database');
});

test('pgbouncer.ini: explicit routes per database (an unknown name is refused), per-database caps, no global cap', () => {
  const ini = readText('infra/pgbouncer/pgbouncer.ini');
  const section = (name) => new RegExp(`^\\[${name}\\]\\n((?:(?!\\[)[^\\n]*\\n)*)`, 'm').exec(ini)?.[1] ?? '';
  const routes = section('databases').split('\n').filter((l) => l.trim() && !l.startsWith(';'))
    .map((l) => l.replace(/\s+/g, ' ').trim()).sort();
  const caps = { commerce: 60, waitingroom: 40, catalog: 30, identity: 25, ticketing: 25, notification: 10 };
  assert.deepEqual(routes, Object.entries(caps)
    .map(([db, cap]) => `${db} = host=${INSTANCE[db]} port=5432 dbname=${db} max_db_connections=${cap}`).sort());
  assert.doesNotMatch(section('pgbouncer'), /^max_db_connections/m, 'the per-database caps replace the global one');
  for (const [role, cap] of Object.entries({ svc_commerce: 20, svc_waitingroom: 20, svc_catalog: 15, svc_identity: 15, svc_ticketing: 15, svc_notification: 5, dticket: 5 })) {
    assert.match(section('users'), new RegExp(`^${role} = max_user_connections=${cap}$`, 'm'), role);
  }
});

// ---- the pre-cutover guard (GO-API-147 Task 6 review I1): never start the per-service stack over live legacy data ----
const GUARD = 'bash tools/dev/db-split/guard.sh ';
test('every script that brings a compose stack up runs tools/dev/db-split/guard.sh <project> first', () => {
  const scripts = JSON.parse(readText('package.json')).scripts;
  const want = { dev: 'dticket', 'full:up': 'dticket-full', 'full:up:scale': 'dticket-full', 'dev:k8s:up': 'dticket-full', 'e2e:chaos': 'dticket-full', 'e2e:scale': 'dticket-full' };
  for (const [name, cmd] of Object.entries(scripts)) {
    if (/docker compose[^&;]*\sup\s/.test(cmd)) assert.ok(name in want, `${name} runs compose up: add it to the guarded list`);
  }
  for (const [name, project] of Object.entries(want)) {
    assert.ok(scripts[name].startsWith(`${GUARD}${project} && `), `${name} starts with the guard for ${project}`);
    assert.doesNotMatch(scripts[name], /^[^;]*;/, `${name}: nothing runs after a refusal (no ';' in the chain)`);
  }
  const bench = readText('tools/loadtest/wr/run-stack.sh');
  const g = bench.indexOf('tools/dev/db-split/guard.sh" dticket');
  assert.ok(g > 0 && g < bench.indexOf('"${COMPOSE[@]}" up'), 'run-stack.sh guards project dticket before compose up');
  assert.doesNotMatch(bench, /COMPOSE\[@\]\}" up[^\n]*\bpostgres\b/, 'the bench stack never starts the legacy postgres');
});

// `docker compose down` is never routine on a project that can hold the legacy postgres (GO-API-147 final review I1):
// dticket-full (package.json) and dticket (no -p: the repo directory). Without -f, Compose v2 builds the project from
// the container labels and removes the stopped legacy container (its anonymous volume left dangling, so a volume
// prune deletes it); with -f the container stays but `down` still removes the network <project>_default, which the
// stopped container references by id, and `docker start <project>-postgres-1` then fails. Stop keeps both.
const sourceFiles = (dir) => {
  const out = [];
  const walk = (d) => {
    for (const n of readdirSync(join(root, d))) {
      if (n === 'node_modules' || n.startsWith('.')) continue;
      const p = `${d}/${n}`;
      if (statSync(join(root, p)).isDirectory()) walk(p);
      else if (/\.(sh|mjs|cjs|js|ts)$/.test(n)) out.push(p);
    }
  };
  walk(dir);
  return out;
};
// the compose commands of a shell text or a package.json script that run the subcommand `down`
const shellComposeDowns = (t) => t.split('\n').map((l) => l.replace(/(^|\s)#.*$/, '')).flatMap((l) => l.split(/&&|\|\||;/))
  .filter((c) => /compose|COMPOSE|^\s*dc\s/.test(c) && c.trim().split(/\s+/).includes('down'));
// the same in TS/JS: compose(['down', …]), composeArgs('down', …), run('docker', ['compose', …, 'down'])
const codeComposeDowns = (t) => t.match(/compose(?:Args)?\(\s*\[?[^\])]*['"`]down['"`]|['"`]compose['"`][^\]]*['"`]down['"`]/g) ?? [];

test('no package.json script and no file under tools/ or e2e/ runs `docker compose … down`; full:down is a stop with explicit -f files', () => {
  const scripts = JSON.parse(readText('package.json')).scripts;
  const bad = [];
  for (const [name, cmd] of Object.entries(scripts)) for (const c of shellComposeDowns(cmd)) bad.push(`package.json ${name}: ${c.trim()}`);
  for (const f of [...sourceFiles('tools'), ...sourceFiles('e2e')].filter((f) => f !== 'tools/k8s/manifests.test.mjs')) { // (its samples)
    const t = readText(f);
    const hits = f.endsWith('.sh') ? shellComposeDowns(t) : codeComposeDowns(t);
    for (const c of hits) bad.push(`${f}: ${c.trim()}`);
  }
  assert.deepEqual(bad, [], 'compose down removes the legacy container or its network: use stop');
  assert.equal(scripts['full:down'],
    'docker compose -p dticket-full -f docker-compose.yml -f docker-compose.scale.yml --profile full stop',
    'full:down stops (containers and network kept), with the files of full:up:scale');
  // the detectors themselves
  assert.equal(shellComposeDowns('docker compose -p x --profile full down').length, 1);
  assert.equal(shellComposeDowns('  "${COMPOSE[@]}" down --remove-orphans # x').length, 1);
  assert.equal(shellComposeDowns('docker compose stop # then down').length, 0);
  assert.equal(codeComposeDowns("await compose(['down', '-t', '5'])").length, 1);
  assert.equal(codeComposeDowns("run('docker', ['compose', '-p', p, 'down'])").length, 1);
  assert.equal(codeComposeDowns("await compose(['stop', 'redis']); // the api is down").length, 0);
});

test('guard.sh: no legacy container passes; running and not read-only refuses; read-only passes; stopped needs the marker', async () => {
  const { mkdtempSync, writeFileSync, mkdirSync, rmSync } = await import('node:fs');
  const { tmpdir } = await import('node:os');
  const dir = mkdtempSync(join(tmpdir(), 'guard-'));
  const fake = join(dir, 'docker');
  // docker inspect / exec as the guard calls them, driven by FAKE (absent | stopped | on | off)
  writeFileSync(fake, '#!/bin/sh\ncase "$1" in\n inspect) [ "$FAKE" = absent ] && exit 1; [ "$FAKE" = stopped ] && echo false || echo true ;;\n exec) [ "$FAKE" = on ] && echo on || echo off ;;\n *) exit 9 ;;\nesac\n', { mode: 0o755 });
  const project = `guardtest-${process.pid}`;
  const run = (state) => {
    try {
      execFileSync('bash', ['tools/dev/db-split/guard.sh', project], { cwd: root, env: { ...process.env, DOCKER: fake, FAKE: state }, stdio: 'pipe' });
      return { code: 0, err: '' };
    } catch (e) { return { code: e.status, err: String(e.stderr) }; }
  };
  const marker = join(root, '.dev', 'db-split', `${project}.switched`);
  try {
    assert.equal(run('absent').code, 0, 'no legacy container');
    assert.equal(run('on').code, 0, 'legacy database read-only (switched)');
    const off = run('off');
    assert.equal(off.code, 1, 'live legacy data');
    assert.match(off.err, /holds the live data[\s\S]*split\.sh -p guardtest-/);
    const stopped = run('stopped');
    assert.equal(stopped.code, 1, 'stopped, no marker');
    assert.match(stopped.err, /stopped[\s\S]*docker start guardtest-\d+-postgres-1/);
    mkdirSync(dirname(marker), { recursive: true });
    writeFileSync(marker, '');
    assert.equal(run('stopped').code, 0, 'stopped with the cutover marker');
    assert.equal(run('off').code, 1, 'the flag wins over the marker while it can be read');
  } finally {
    rmSync(marker, { force: true });
    rmSync(dir, { recursive: true, force: true });
  }
});

test('split.sh switch(): after the read-only ALTER, a final dump of the legacy database, then the marker, then the stop', async () => {
  const { mkdtempSync, writeFileSync, mkdirSync, rmSync, readFileSync: rf } = await import('node:fs');
  const { tmpdir } = await import('node:os');
  const dir = mkdtempSync(join(tmpdir(), 'split-switch-'));
  mkdirSync(join(dir, 'root/tools/dev/db-split'), { recursive: true });
  writeFileSync(join(dir, 'root/tools/dev/db-split/guard.sh'), 'echo "guard $1" >>"$CALLS"\n');
  // the functions switch() calls, stubbed after sourcing; dc logs every call and answers the dump commands
  const script = `set -euo pipefail
. tools/dev/db-split/split.sh
D=${JSON.stringify(dir)}; export CALLS="$D/calls"
P=t LU=dticket LID=abc LNAME=t-postgres-1 LVOLUME=vol BK="$D/bk" MARKER="$D/marker" SPLIT_ROOT="$D/root"
mkdir -p "$BK"
require_no_legacy_clients() { echo "noclients" >>"$CALLS"; }
legacy_ro() { echo on; }
docker() { echo exited; }
dc() {
  echo "dc $*" >>"$CALLS"
  case "$*" in
    *pg_dumpall*) echo "CREATE ROLE dticket;" ;;
    *"pg_dump "*) echo DUMP ;;
    *"pg_restore -l"*) printf '1; 0 0 TABLE DATA public a dticket\\n2; 0 0 TABLE DATA public b dticket\\n' ;;
  esac
}
switch`;
  try {
    execFileSync('bash', ['-c', script], { cwd: root, stdio: 'pipe' });
    const calls = rf(join(dir, 'calls'), 'utf8').trim().split('\n');
    const at = (re) => calls.findIndex((c) => re.test(c));
    const alter = at(/ALTER DATABASE dticket SET default_transaction_read_only = on/);
    const globals = at(/exec -T postgres pg_dumpall -U dticket --globals-only/);
    const dump = at(/exec -T postgres pg_dump -U dticket -d dticket -Fc/);
    const stop = at(/^dc stop postgres$/);
    assert.ok(alter >= 0 && alter < globals && alter < dump, 'the final dump runs after the read-only switch');
    assert.ok(globals < stop && dump < stop, 'and before the legacy container is stopped');
    assert.ok(stop < at(/^guard t$/), 'guard.sh last');
    assert.equal(rf(join(dir, 'bk/dticket-final-readonly.dump'), 'utf8'), 'DUMP\n');
    assert.match(rf(join(dir, 'bk/globals-final.sql'), 'utf8'), /CREATE ROLE/);
    assert.match(rf(join(dir, 'bk/dticket-final-readonly.toc'), 'utf8'), / TABLE DATA /);
    assert.match(rf(join(dir, 'marker'), 'utf8'), /^final_dump=.*dticket-final-readonly\.dump$/m);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('host-run DSNs (.env.example, pnpm db:migrate / db:seed): each names its database on the right local port', () => {
  const PORT = { 'pg-commerce': 5441, 'pg-wrcat': 5442, 'pg-core': 5443 };
  const scripts = JSON.parse(readText('package.json')).scripts;
  for (const [where, text, needService] of [['.env.example', readText('.env.example'), true],
    ['db:migrate', scripts['db:migrate'], false], ['db:seed', scripts['db:seed'], false]]) {
    const found = dsnsIn(text);
    const keys = found.map(([k]) => k);
    for (const k of Object.keys(OWNER_DSN)) assert.ok(keys.includes(k), `${where} sets ${k}`);
    if (needService) for (const k of [...Object.keys(SERVICE_DSN), 'CATALOG_SALE_LOCK_DATABASE_URL']) assert.ok(keys.includes(k), `${where} sets ${k}`);
    for (const [key, dsn] of found) {
      const d = parseDSN(dsn);
      if (key === 'CATALOG_SALE_LOCK_DATABASE_URL') assert.equal(`${d.user}@${d.host}${d.path}`, 'svc_catalog@localhost:5442/catalog', `${where} ${key}`);
      else if (OWNER_DSN[key]) {
        const db = OWNER_DSN[key];
        assert.equal(`${d.user}@${d.host}${d.path}`, `dticket@localhost:${PORT[INSTANCE[db]]}/${db}`, `${where} ${key}`);
      } else {
        const svc = SERVICE_DSN[key];
        assert.ok(svc, `${where}: unexpected ${key}`);
        assert.equal(`${d.user}@${d.host}${d.path}`, `svc_${svc}@localhost:6432/${svc}`, `${where} ${key}`);
      }
    }
  }
  assert.match(scripts['db:migrate'], /migrate -create-databases -service=all$/);
  assert.match(scripts['db:seed'], /migrate -create-databases -service=all -seed -backfill-event-state$/);
});

// ops/runbooks/gcp-setup.md: a password variable must exist before it is used, and a password that lands in a DSN
// userinfo is hex (base64 emits / + =, which break an unescaped postgres:// URL)
test('gcp-setup.md: every $PW_… is assigned earlier in the runbook; no -base64 password for a DSN', () => {
  const t = readText('ops/runbooks/gcp-setup.md');
  const assigned = new Set();
  const lines = t.split('\n');
  lines.forEach((line, i) => {
    for (const m of line.matchAll(/\$\{?(PW_[A-Z_]+)\}?/g)) {
      if (!assigned.has(m[1])) assert.fail(`line ${i + 1}: ${m[1]} used before it is assigned`);
    }
    for (const m of line.matchAll(/(?:^|[\s;])(PW_[A-Z_]+)=/g)) assigned.add(m[1]);
  });
  assert.doesNotMatch(t, /PW_[A-Z_]*=\$\(openssl rand -base64|--password="\$\(openssl rand -base64/, 'DB passwords are hex');
  assert.match(t, /openssl rand -hex 24/);
  // the operator's shells are zsh and bash 3.2: only POSIX-ish syntax in the snippets
  const fences = [...t.matchAll(/```(?:bash|sh)\n([\s\S]*?)```/g)].map((m) => m[1]).join('\n');
  for (const bad of ['${!', '^^}', 'declare ', 'mapfile', 'readarray', '${(P)']) assert.ok(!fences.includes(bad), `shell fence uses ${bad}`);
  assert.match(t, /### 4\.4[^\n]*\n[\s\S]*NOLOGIN[\s\S]*### 4\.5/, '4.4 explains the NOLOGIN roles');
});

// `kubectl run --overrides` is a JSON merge patch by default: a `containers` array in it replaces the generated
// container wholesale, so a command given after ` -- ` is dropped and the pod runs the image's entrypoint (GO-API-147
// final review I2). The command goes inside the override, and the override must parse as JSON.
// shellWord(t, i): the shell word starting at t[i], quotes removed, every $VAR / ${VAR} / $1 replaced by a dummy
const shellWord = (t, i) => {
  let out = '';
  let q = '';
  const vars = /^\$(\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*|[0-9])/;
  for (; i < t.length; i++) {
    const c = t[i];
    if (q === "'") { if (c === "'") q = ''; else out += c; continue; }
    if (c === '$' && vars.test(t.slice(i))) { const m = vars.exec(t.slice(i)); out += 'dummy'; i += m[0].length - 1; continue; }
    if (q === '"') { if (c === '"') q = ''; else out += c; continue; }
    if (c === "'" || c === '"') { q = c; continue; }
    if (/\s/.test(c)) break;
    out += c;
  }
  return out;
};
test('gcp-setup.md: every kubectl run --overrides carries its command inside the override (no trailing -- command), and its JSON parses', () => {
  const t = readText('ops/runbooks/gcp-setup.md');
  const fences = [...t.matchAll(/```(?:bash|sh)\n([\s\S]*?)```/g)].map((m) => m[1].replace(/\\\n\s*/g, ' '));
  const runs = fences.flatMap((f) => f.split('\n')).filter((l) => /kubectl\b.*\srun\s.*--overrides=/.test(l));
  assert.ok(runs.length >= 2, 'the migrate (4.3) and psql (4.4) pods');
  for (const line of runs) {
    const at = line.indexOf('--overrides=') + '--overrides='.length;
    const json = shellWord(line, at);
    let o;
    assert.doesNotThrow(() => { o = JSON.parse(json); }, `override parses: ${json}`);
    const rest = line.slice(at);
    for (const c of o.spec?.containers ?? []) {
      assert.ok(c.command || c.args, `${c.name}: command/args inside the override`);
      assert.doesNotMatch(rest, /\s--\s/, `${c.name}: no command after " -- " (dropped by the containers merge patch)`);
      // a container that reads stdin (psql -f -) needs stdin and stdinOnce, else it never sees EOF and never ends
      if ([...(c.command ?? []), ...(c.args ?? [])].includes('-')) assert.ok(c.stdin && c.stdinOnce, `${c.name}: stdin and stdinOnce`);
    }
  }
  assert.match(t, /RUNSQL\(\) \{\n\s*kubectl -n dticket delete secret psql-owner --ignore-not-found\n/, 'RUNSQL first clears a leftover secret');
  // the parser itself
  assert.equal(shellWord(`'{"a":"'"$X"'","b":"\${Y}"}' rest`, 0), '{"a":"dummy","b":"${Y}"}');
  assert.equal(shellWord(`'{"h":"host='"$1"' port=1"}'`, 0), '{"h":"host=dummy port=1"}');
});
