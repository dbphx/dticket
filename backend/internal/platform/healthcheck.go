package platform

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Healthcheck GETs url and returns nil on a 2xx answer within timeout. It backs the binaries'
// -healthcheck flag: distroless images have no shell or curl for a container HEALTHCHECK.
func Healthcheck(url string, timeout time.Duration) error {
	c := &http.Client{Timeout: timeout}
	r, err := c.Get(url)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
	if r.StatusCode < 200 || r.StatusCode > 299 {
		return fmt.Errorf("GET %s: HTTP %d", url, r.StatusCode)
	}
	return nil
}

// LocalHealthURL is http://127.0.0.1:<port><path>, the port read from the first non-blank env key
// (def when none is set or it is not a number).
func LocalHealthURL(env map[string]string, def int, path string, keys ...string) string {
	port := def
	for _, k := range keys {
		if v := strings.TrimSpace(env[k]); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				port = n
			}
			break
		}
	}
	return "http://127.0.0.1:" + strconv.Itoa(port) + path
}
