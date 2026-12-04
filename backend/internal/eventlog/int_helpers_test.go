//go:build int

package eventlog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

type staffOK struct{}

func (staffOK) Verify(context.Context, http.Header) (string, error) {
	return "00000000-0000-4000-8000-0000000000e2", nil
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) { w.t.Log(string(p)); return len(p), nil }

func jsonDecode(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }
