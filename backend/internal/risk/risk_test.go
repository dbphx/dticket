package risk

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Past MaxInFlight an evaluation is dropped at once (counted, WARN), never queued behind the running ones.
func TestEvaluationDroppedPastMaxInFlight(t *testing.T) {
	var logs lockedBuf
	s := NewService(Options{MaxInFlight: 1, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	release := make(chan struct{})
	started := make(chan struct{})
	s.Go(context.Background(), "blocking", func(context.Context) error {
		close(started)
		<-release
		return nil
	})
	<-started
	before := EvalDropped.Load()
	ran := false
	s.Go(context.Background(), "second", func(context.Context) error { ran = true; return nil })
	require.Equal(t, before+1, EvalDropped.Load())
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "evaluation dropped")
	close(release)
	s.Wait()
	require.False(t, ran)
	// the slot is free again
	done := false
	s.Go(context.Background(), "third", func(context.Context) error { done = true; return nil })
	s.Wait()
	require.True(t, done)
}

func TestDefaultMaxInFlight(t *testing.T) {
	require.Equal(t, 2, cap(NewService(Options{}).sem))
}
