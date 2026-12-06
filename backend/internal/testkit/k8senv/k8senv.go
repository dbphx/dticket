// Package k8senv renders the deploy/k8s overlays (`kubectl kustomize`) and assembles each Deployment container's
// environment the way the kubelet does (envFrom in order, then env), so a service's test can run its real startup
// config validation against what the manifests would give it (GO-API-140: queue-http / queue-controller crash-looped
// on prod-gcp because the manifests lacked TURNSTILE_MODE / METRICS_MODE and used commerce's IDENTITY_MODE spelling).
//
// Secrets are the platform's (deploy/k8s/README.md "Secrets"): the caller passes placeholder values per Secret name.
// Without kubectl in PATH every test using this package is skipped.
package k8senv

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Workload is one Deployment's first container: its image and its assembled environment.
type Workload struct {
	Deployment string
	Container  string
	Image      string
	Env        map[string]string
}

// Secrets maps a Secret name to its placeholder data (the keys the platform must provision).
type Secrets map[string]map[string]string

type envFromSource struct {
	Prefix       string `yaml:"prefix"`
	ConfigMapRef *struct {
		Name     string `yaml:"name"`
		Optional bool   `yaml:"optional"`
	} `yaml:"configMapRef"`
	SecretRef *struct {
		Name     string `yaml:"name"`
		Optional bool   `yaml:"optional"`
	} `yaml:"secretRef"`
}

type keyRef struct {
	Name     string `yaml:"name"`
	Key      string `yaml:"key"`
	Optional bool   `yaml:"optional"`
}

type envVar struct {
	Name      string  `yaml:"name"`
	Value     *string `yaml:"value"`
	ValueFrom *struct {
		ConfigMapKeyRef *keyRef `yaml:"configMapKeyRef"`
		SecretKeyRef    *keyRef `yaml:"secretKeyRef"`
	} `yaml:"valueFrom"`
}

type container struct {
	Name    string          `yaml:"name"`
	Image   string          `yaml:"image"`
	EnvFrom []envFromSource `yaml:"envFrom"`
	Env     []envVar        `yaml:"env"`
}

type object struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Data map[string]string `yaml:"data"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []container `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// OverlaysDir is deploy/k8s/overlays of this repo (located from this source file).
func OverlaysDir() string {
	_, file, _, _ := runtime.Caller(0)
	// backend/internal/testkit/k8senv/k8senv.go → repo root is four levels up
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "deploy", "k8s", "overlays")
}

// Overlays lists the overlay names (deploy/k8s/overlays/*), sorted.
func Overlays(t testing.TB) []string {
	t.Helper()
	ents, err := os.ReadDir(OverlaysDir())
	if err != nil {
		t.Fatalf("k8senv: read overlays: %v", err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		t.Fatal("k8senv: no overlays under " + OverlaysDir())
	}
	return out
}

var (
	renderMu    sync.Mutex
	renderCache = map[string][]object{}
)

// render runs `kubectl kustomize <overlay>` once per overlay per test process.
func render(t testing.TB, overlay string) []object {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("k8senv: kubectl not in PATH, the k8s overlay env check is skipped (install kubectl to run it)")
	}
	renderMu.Lock()
	defer renderMu.Unlock()
	if objs, ok := renderCache[overlay]; ok {
		return objs
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("kubectl", "kustomize", filepath.Join(OverlaysDir(), overlay))
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("k8senv: kubectl kustomize %s: %v\n%s", overlay, err, stderr.String())
	}
	var objs []object
	dec := yaml.NewDecoder(&stdout)
	for {
		var o object
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("k8senv: decode %s: %v", overlay, err)
		}
		objs = append(objs, o)
	}
	renderCache[overlay] = objs
	return objs
}

func assemble(c container, cms map[string]map[string]string, secrets Secrets) (map[string]string, error) {
	env := map[string]string{}
	for _, src := range c.EnvFrom {
		var data map[string]string
		switch {
		case src.ConfigMapRef != nil:
			d, ok := cms[src.ConfigMapRef.Name]
			if !ok && !src.ConfigMapRef.Optional {
				return nil, fmt.Errorf("envFrom ConfigMap %q is not in the render", src.ConfigMapRef.Name)
			}
			data = d
		case src.SecretRef != nil:
			d, ok := secrets[src.SecretRef.Name]
			if !ok && !src.SecretRef.Optional {
				return nil, fmt.Errorf("envFrom Secret %q has no placeholder in the test", src.SecretRef.Name)
			}
			data = d
		}
		for k, v := range data {
			env[src.Prefix+k] = v
		}
	}
	for _, e := range c.Env {
		switch {
		case e.Value != nil:
			env[e.Name] = *e.Value
		case e.ValueFrom != nil && e.ValueFrom.ConfigMapKeyRef != nil:
			r := e.ValueFrom.ConfigMapKeyRef
			v, ok := cms[r.Name][r.Key]
			if !ok && !r.Optional {
				return nil, fmt.Errorf("env %s: ConfigMap %q key %q is not in the render", e.Name, r.Name, r.Key)
			}
			if ok {
				env[e.Name] = v
			}
		case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
			r := e.ValueFrom.SecretKeyRef
			v, ok := secrets[r.Name][r.Key]
			if !ok && !r.Optional {
				return nil, fmt.Errorf("env %s: Secret %q key %q has no placeholder in the test", e.Name, r.Name, r.Key)
			}
			if ok {
				env[e.Name] = v
			}
		default:
			env[e.Name] = ""
		}
	}
	return env, nil
}

// Require renders overlay and returns the named Deployments' first containers with their environment: envFrom
// sources in order (a later key wins), then env entries; Secret data comes from secrets. A missing Deployment fails
// the test (a rename cannot make the check pass silently), as does a referenced ConfigMap missing from the render or
// a Secret missing from secrets, unless the reference is optional.
func Require(t testing.TB, overlay string, secrets Secrets, names ...string) []Workload {
	t.Helper()
	objs := render(t, overlay)
	cms := map[string]map[string]string{}
	deps := map[string]object{}
	for _, o := range objs {
		switch o.Kind {
		case "ConfigMap":
			cms[o.Metadata.Name] = o.Data
		case "Deployment":
			deps[o.Metadata.Name] = o
		}
	}
	var out []Workload
	for _, n := range names {
		o, ok := deps[n]
		if !ok || len(o.Spec.Template.Spec.Containers) == 0 {
			t.Fatalf("k8senv: overlay %s renders no Deployment %q (with a container)", overlay, n)
		}
		c := o.Spec.Template.Spec.Containers[0]
		env, err := assemble(c, cms, secrets)
		if err != nil {
			t.Fatalf("k8senv: %s Deployment %s: %v", overlay, n, err)
		}
		out = append(out, Workload{Deployment: n, Container: c.Name, Image: c.Image, Env: env})
	}
	return out
}

// Common is the placeholder data every Go service's Secret carries in every overlay (deploy/k8s/README.md: prod-gcp
// Kafka SASL; dev-hpa's tools/dev/autoscale/up.sh does the same).
func Common() map[string]string {
	return map[string]string{"KAFKA_SASL_USERNAME": "placeholder-kafka-user", "KAFKA_SASL_PASSWORD": "placeholder-kafka-password"}
}

// With is Common plus kv (kv wins).
func With(kv map[string]string) map[string]string {
	out := Common()
	for k, v := range kv {
		out[k] = v
	}
	return out
}

// Ed25519JWK is a fresh OKP Ed25519 private JWK (JSON), the shape of IDENTITY_PRIVATE_JWK and the signing key sets.
func Ed25519JWK() string {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	b, _ := json.Marshal(map[string]string{"kty": "OKP", "crv": "Ed25519",
		"x": base64.RawURLEncoding.EncodeToString(pub), "d": base64.RawURLEncoding.EncodeToString(priv.Seed())})
	return string(b)
}
