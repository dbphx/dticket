package adapters

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// EventAvailability is one entry of status.events (spec 06 §7.1), from the availability of spec 01.
type EventAvailability struct {
	EventID string `json:"eventId"`
	Slug    string `json:"slug"`
	Title   string `json:"title"`
	// Status is AVAILABLE | LOW | SOLD_OUT.
	Status string `json:"status"`
}

type EventAvailabilitySource interface {
	List(ctx context.Context) ([]EventAvailability, error)
}

const eventCacheMs = 5_000

// FileEventAvailability is the mock source: reads a JSON array (default DevEventsPath), cached 5 s.
// A missing or invalid file yields the last good list (or empty), never an error.
type FileEventAvailability struct {
	path  string
	clock func() int64 // ms

	mu    sync.Mutex
	has   bool
	at    int64
	cache []EventAvailability
}

func NewFileEventAvailability(path string, clock func() int64) *FileEventAvailability {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &FileEventAvailability{path: path, clock: clock}
}

func parseEvents(b []byte) ([]EventAvailability, bool) {
	var raw []map[string]any
	if json.Unmarshal(b, &raw) != nil || raw == nil {
		return nil, false
	}
	out := make([]EventAvailability, 0, len(raw))
	for _, m := range raw {
		var e EventAvailability
		var ok [4]bool
		e.EventID, ok[0] = m["eventId"].(string)
		e.Slug, ok[1] = m["slug"].(string)
		e.Title, ok[2] = m["title"].(string)
		e.Status, ok[3] = m["status"].(string)
		if !ok[0] || !ok[1] || !ok[2] || !ok[3] {
			return nil, false
		}
		switch e.Status {
		case "AVAILABLE", "LOW", "SOLD_OUT":
		default:
			return nil, false
		}
		out = append(out, e)
	}
	return out, true
}

func (f *FileEventAvailability) List(context.Context) ([]EventAvailability, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clock()
	if f.has && now-f.at < eventCacheMs {
		return append([]EventAvailability{}, f.cache...), nil
	}
	list := f.cache
	if b, err := os.ReadFile(f.path); err == nil {
		if l, ok := parseEvents(b); ok {
			list = l
		}
	} // else keep the last good list
	if list == nil {
		list = []EventAvailability{}
	}
	f.has, f.at, f.cache = true, now, list
	return append([]EventAvailability{}, list...), nil
}

// DevEventsPath is tools/dev/events.json at the repo root (dev default for FileEventAvailability),
// resolved from this source file's location.
var DevEventsPath = func() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return filepath.Join("tools", "dev", "events.json")
	}
	// <repo>/backend/internal/wr/adapters/event_availability.go
	root := filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
	return filepath.Join(root, "tools", "dev", "events.json")
}()

// DevEventsPathEnv overrides DevEventsPath (built binaries and containers, where the source location of
// this file is meaningless).
const DevEventsPathEnv = "WR_DEV_EVENTS_PATH"

// DevEventsPathFrom is env[WR_DEV_EVENTS_PATH] when set, else DevEventsPath.
func DevEventsPathFrom(env map[string]string) string {
	if p := strings.TrimSpace(env[DevEventsPathEnv]); p != "" {
		return p
	}
	return DevEventsPath
}
