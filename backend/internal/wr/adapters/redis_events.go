package adapters

import "sync"

// RedisEvent is an ElastiCache failover/reboot notification (spec 06 §9.1). Type is FAILOVER | REBOOT;
// At is wall-clock ms.
type RedisEvent struct {
	Type string `json:"type"`
	At   int64  `json:"at"`
}

// RedisEventSink is the in-memory flag the recovery job reads (Pending) and clears when it finishes.
// Events that arrive while recovery runs are not lost: Clear(upTo) only clears what was seen when the run
// started. The flag is per instance.
type RedisEventSink struct {
	mu      sync.Mutex
	seen    int
	handled int
	last    *RedisEvent
}

func (s *RedisEventSink) OnEvent(e RedisEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen++
	s.last = &e
}

func (s *RedisEventSink) Pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen > s.handled
}

// Mark is a marker for Clear: the events seen so far.
func (s *RedisEventSink) Mark() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen
}

// Clear marks everything up to upTo as handled.
func (s *RedisEventSink) Clear(upTo int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handled = max(s.handled, upTo)
}

// ClearAll clears everything seen so far (TS clear() with no argument).
func (s *RedisEventSink) ClearAll() { s.Clear(s.Mark()) }

// Last is the most recent event, nil if none.
func (s *RedisEventSink) Last() *RedisEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	e := *s.last
	return &e
}
