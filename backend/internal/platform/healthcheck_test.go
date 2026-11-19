package platform

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthcheck(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ok.Close()
	if err := Healthcheck(ok.URL+"/healthz", time.Second); err != nil {
		t.Fatalf("2xx: want nil, got %v", err)
	}
	if err := Healthcheck(ok.URL+"/nope", time.Second); err == nil {
		t.Fatal("404: want an error")
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer slow.Close()
	if err := Healthcheck(slow.URL, 50*time.Millisecond); err == nil {
		t.Fatal("timeout: want an error")
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	if err := Healthcheck(url, time.Second); err == nil {
		t.Fatal("refused: want an error")
	}
}

func TestLocalHealthURL(t *testing.T) {
	cases := []struct {
		env  map[string]string
		keys []string
		def  int
		want string
	}{
		{map[string]string{}, []string{"API_PORT", "API_STUB_PORT"}, 4020, "http://127.0.0.1:4020/healthz"},
		{map[string]string{"API_STUB_PORT": "4999"}, []string{"API_PORT", "API_STUB_PORT"}, 4020, "http://127.0.0.1:4999/healthz"},
		{map[string]string{"API_PORT": " 5000 ", "API_STUB_PORT": "4999"}, []string{"API_PORT", "API_STUB_PORT"}, 4020, "http://127.0.0.1:5000/healthz"},
	}
	for _, c := range cases {
		if got := LocalHealthURL(c.env, c.def, "/healthz", c.keys...); got != c.want {
			t.Errorf("LocalHealthURL(%v) = %q, want %q", c.env, got, c.want)
		}
	}
}
