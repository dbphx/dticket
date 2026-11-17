package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// maxWriterLag skips fields whose lag or publishedAt is not finite (TS Number.isFinite): ParseFloat
// accepts "NaN" / "Inf" / "Infinity", and a NaN lag used to poison the max (int64(NaN) is undefined).
func TestMaxWriterLagSkipsNonFinite(t *testing.T) {
	now := int64(1_800_000_000_000)
	at := fmt.Sprint(now)
	for _, bad := range []string{
		"NaN:" + at, "nan:" + at, "Inf:" + at, "+Inf:" + at, "-Inf:" + at, "Infinity:" + at, "-Infinity:" + at,
		"40000:NaN", "40000:Infinity", "40000:-Inf", "40000:+Inf",
	} {
		h := map[string]string{"bad": bad, "ok": "120:" + at}
		require.EqualValues(t, 120, maxWriterLag(h, now, WriterLagStaleMs), bad)
	}
	require.EqualValues(t, 0, maxWriterLag(map[string]string{"bad": "NaN:" + at}, now, WriterLagStaleMs))
	// stale, malformed and finite fields as before
	require.EqualValues(t, 120, maxWriterLag(map[string]string{
		"a": "120:" + at, "b": fmt.Sprintf("900:%d", now-60_000), "c": "bad", "d": "40:" + at,
	}, now, WriterLagStaleMs))
}
