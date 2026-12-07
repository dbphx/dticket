// deploy/k8s (plan services-split Task 15, scalable-deploy Tasks 9, 11): builds base and the overlays dev, dev-hpa and prod-gcp with
// `kubectl kustomize` (no cluster needed) and checks the rules every workload must keep. `pnpm k8s:validate`;
// kubectl must be installed.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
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
  assert.match(migrate, /args:\n\s+- -service=all\n\s+- -backfill-event-state\n/, 'migrate Job args');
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

test('dev-hpa: up.sh builds DSNs through PgBouncer (read-write), the sale lock straight to Postgres; down.sh only deletes k8s objects', () => {
  const up = readText('tools/dev/autoscale/up.sh');
  const down = readText('tools/dev/autoscale/down.sh');
  assert.match(up, /orbstack/, 'checks the kube context');
  assert.match(up, /v1beta1\.metrics\.k8s\.io/, 'applies metrics-server only when the Metrics API is missing');
  assert.match(up, /deploy\/k8s\/addons\/metrics-server/);
  const dsns = [...up.matchAll(/([A-Z_]+_DATABASE_URL)=["']?(postgres(?:ql)?:\/\/[^"'\s]+)/g)];
  assert.ok(dsns.length >= 7, `a DSN per service, found ${dsns.length}`);
  for (const [, key, dsn] of dsns) {
    if (key === 'CATALOG_SALE_LOCK_DATABASE_URL') {
      assert.match(dsn, /@postgres\.dticket-full\.orb\.local:5432\//, key);
    } else {
      assert.match(dsn, /@pgbouncer\.dticket-full\.orb\.local:6432\//, key);
      assert.match(dsn, /target_session_attrs=read-write/, key);
    }
    assert.doesNotMatch(dsn, /default_query_exec_mode/, key);
  }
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
    if (key === 'CATALOG_SALE_LOCK_DATABASE_URL' || key === 'DATABASE_URL') {
      assert.match(dsn, /:5432\//, `${key} sample goes straight to Postgres :5432`);
    } else {
      assert.match(dsn, /target_session_attrs=read-write/, `${key} sample`);
      assert.doesNotMatch(dsn, /default_query_exec_mode/, `${key} sample`);
    }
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
