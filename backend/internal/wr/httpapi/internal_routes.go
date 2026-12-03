package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

// ---------- POST /internal/dev/health ----------

// zodType is the "received" name zod reports.
func zodType(v any) string {
	switch v.(type) {
	case noBody:
		return "undefined"
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}

// parseHealth is `z.object({holdP95Ms, pgCpu, api5xxPct: z.number().finite()})` with zod's issue texts
// ("path: message").
func parseHealth(body any) (core.Health, []string) {
	m, ok := body.(map[string]any)
	if !ok {
		if _, undef := body.(noBody); undef {
			return core.Health{}, []string{": Required"}
		}
		return core.Health{}, []string{": Expected object, received " + zodType(body)}
	}
	var issues []string
	num := func(name string) float64 {
		v, present := m[name]
		if !present {
			issues = append(issues, name+": Required")
			return 0
		}
		f, isNum := v.(float64)
		if !isNum {
			issues = append(issues, name+": Expected number, received "+zodType(v))
		}
		return f
	}
	h := core.Health{HoldP95Ms: num("holdP95Ms"), PgCpu: num("pgCpu"), Api5xxPct: num("api5xxPct")}
	return h, issues
}

// postDevHealth is dev only (not registered when NODE_ENV=production): feeds the brake (§6.4) of the queue named
// by `q` (default the default queue) without CloudWatch.
func (s *Server) postDevHealth(w http.ResponseWriter, r *http.Request, body any) {
	h, issues := parseHealth(body)
	if len(issues) > 0 {
		writeError(w, &ApiError{Code: CodeBadRequest, Status: 400, Details: map[string]any{"issues": issues}}, s.log)
		return
	}
	// review round 1: one queue's brake (`q`, default the default queue); each controller role reads its own hash
	qid, err := parseQ(r)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	if qid == "" {
		qid = s.d.Qid
	}
	h.Ts = nowMs()
	if dm, ok := s.d.Adapters.Metrics.(*adapters.DevMetrics); ok && qid == s.d.Qid {
		dm.Set(h)
	}
	// the controller runs in another process and reads this hash (RedisHealthMetrics)
	if err := adapters.NewRedisHealthMetrics(s.d.Redis, qid).Write(detached(r), h); err != nil {
		writeError(w, err, s.log)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- POST /internal/redis-events (§9.1) ----------

var (
	failoverRe = regexp.MustCompile(`(?i)Failover`)
	rebootRe   = regexp.MustCompile(`(?i)Reboot|NodeReplace|Recovery`)
)

// EventTypeOf: `{type}` directly (dev), or an SNS envelope whose Message names an ElastiCache event (the
// body arrives parsed as JSON, or as the raw string for text/plain). "" = not ours.
func EventTypeOf(body any) string {
	b := body
	if str, ok := b.(string); ok {
		var v any
		if err := json.Unmarshal([]byte(str), &v); err != nil {
			return ""
		}
		b = v
	}
	o, ok := b.(map[string]any)
	if !ok {
		return ""
	}
	if t, _ := o["type"].(string); t == "FAILOVER" || t == "REBOOT" {
		return t
	}
	msg, isStr := o["Message"].(string)
	if o["Type"] != "Notification" || !isStr {
		return ""
	}
	var names []string
	var m any
	if err := json.Unmarshal([]byte(msg), &m); err != nil {
		names = []string{msg}
	} else {
		names = jsKeysOrString(m)
	}
	if slices.ContainsFunc(names, failoverRe.MatchString) {
		return "FAILOVER"
	}
	if slices.ContainsFunc(names, rebootRe.MatchString) {
		return "REBOOT"
	}
	return ""
}

// jsKeysOrString: `m && typeof m === 'object' ? Object.keys(m) : [String(m)]`.
func jsKeysOrString(m any) []string {
	switch x := m.(type) {
	case map[string]any:
		out := make([]string, 0, len(x))
		for k := range x {
			out = append(out, k)
		}
		return out
	case []any:
		out := make([]string, len(x))
		for i := range x {
			out[i] = strconv.Itoa(i)
		}
		return out
	case nil:
		return []string{"null"}
	case string:
		return []string{x}
	}
	b, _ := json.Marshal(m)
	return []string{string(b)}
}

func tokenMatches(expected string, given []string) bool {
	if expected == "" || len(given) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(given[0])) == 1
}

type acceptedResponse struct {
	Accepted bool   `json:"accepted"`
	Type     string `json:"type"`
}

// postRedisEvent: ElastiCache failover/reboot notifications, written to every live queue's failoverEvent; each
// queue's controller picks its own up from Redis.
func (s *Server) postRedisEvent(w http.ResponseWriter, r *http.Request, body any) {
	if !tokenMatches(s.d.InternalToken, r.Header.Values("X-Internal-Token")) {
		writeError(w, &ApiError{Code: CodeUnauthenticated, Status: 401}, s.log)
		return
	}
	typ := EventTypeOf(body)
	if typ == "" {
		writeJSON(w, http.StatusOK, map[string]bool{"ignored": true})
		return
	}
	ev := adapters.RedisEvent{Type: typ, At: nowMs()}
	if err := s.queues.publishFailover(detached(r), ev); err != nil {
		writeError(w, err, s.log)
		return
	}
	s.log.Warn("redis event received", "type", ev.Type, "at", ev.At)
	writeJSON(w, http.StatusAccepted, acceptedResponse{true, typ})
}
