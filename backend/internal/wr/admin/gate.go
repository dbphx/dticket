package admin

// The staff switch of an event's waiting room ("Phòng chờ: Đang bật / Đang tắt"). An event is gated only by
// its own session (queue id = the event id), so ON creates that session and OFF ends it: the same PG state
// the admin `end` action writes, which the controller applies to Redis (endIfPgEnded). The gate has no
// closes_at: it never ends by itself, only OFF, or the event becoming ENDED / CANCELLED, ends it.

import (
	"context"
	"strings"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
)

// gateOnKeys are the settings ON may set; anything else is a 400 like the create schema's strict keys.
var gateOnKeys = []string{"maxActive", "rate", "burst", "admissionTtlS"}

// ReasonAdminOff is the end reason in WR_GATE_OFF's audit details.
const ReasonAdminOff = "ADMIN_OFF"

// eventStatePending: the waiting room has no projected state of the event yet (waitingroom.event_state, fed by
// catalog.event.state through the consumer group waitingroom.event-state: an event created or published a
// moment ago, normally < 1 s; longer while Kafka or the queue controller is behind). Not a 404: the event may
// well exist. 503 + Retry-After: 1, and the backoffice says "try again in a few seconds" (fix round 1, I2).
func eventStatePending() *Error {
	one := 1
	return &Error{Code: "EVENT_STATE_PENDING", Status: 503, RetryAfterS: &one}
}

func notSellable(status string) *Error {
	return &Error{Code: "EVENT_NOT_SELLABLE", Status: 409, Details: map[string]any{"status": status}}
}

// GateLive is the numbers the "Phòng chờ" tab shows next to the switch (zeros while nothing runs).
type GateLive struct {
	Waiting          int64 `json:"waiting"`
	ActiveAdmissions int64 `json:"activeAdmissions"`
	Carried          int64 `json:"carried"`
	MaxActive        int64 `json:"maxActive"`
	// Unavailable: Redis could not be read; the numbers are zeros, the switch (PG) still works.
	Unavailable bool `json:"unavailable,omitempty"`
}

// GateState is GET …/events/{id}.
type GateState struct {
	On      bool     `json:"on"`
	Session *Session `json:"session"`
	Live    GateLive `json:"live"`
	// Health is the queue's status line (GO-API-136); nil while the gate is off.
	Health *Health `json:"health,omitempty"`
}

// GateOffResult is POST …/off: the session it ended (null when the gate was already off).
type GateOffResult struct {
	On      bool     `json:"on"`
	Session *Session `json:"session"`
}

func gateEventID(id string) (string, error) {
	if !IsUUID(id) {
		return "", &Error{Code: "EVENT_NOT_FOUND", Status: 404}
	}
	return strings.ToLower(id), nil
}

// Gate: whether the event's waiting room is on, its session and the live numbers.
func (s *Service) Gate(ctx context.Context, id string) (GateState, error) {
	ev, err := gateEventID(id)
	if err != nil {
		return GateState{}, err
	}
	pctx, cancel := s.pgCtx(ctx)
	defer cancel()
	// the switch's state is the event queue's own session; the event's projected state is not needed to show it
	row, err := s.repo.LiveEventSession(pctx, nil, ev, false)
	if err != nil {
		return GateState{}, err
	}
	if row == nil {
		return GateState{}, nil
	}
	sess := ToSession(row)
	out := GateState{On: true, Session: &sess, Health: s.health(ctx, row)}
	// the numbers are this session's only: a Redis cfg of another (the previous, ended) session or none
	// yet (SCHEDULED before the controller's first tick) answers zeros.
	// a Redis outage must not hide the switch: OFF only writes PG, so staff can still turn the gate off
	cfg, err := s.storeFor(row.QueueID).ReadCfg(ctx)
	if err != nil {
		s.log.Warn("gate: live numbers unreadable", "eventId", ev, "sessionId", row.ID, "err", err.Error())
		out.Live.Unavailable = true
		return out, nil
	}
	if cfg == nil || cfg.SessionID != row.ID {
		return out, nil
	}
	live, err := s.Live(ctx, row.ID)
	if err != nil {
		s.log.Warn("gate: live numbers unreadable", "eventId", ev, "sessionId", row.ID, "err", err.Error())
		out.Live.Unavailable = true
		return out, nil
	}
	if ls, ok := live.(LiveStats); ok {
		out.Live = GateLive{Waiting: ls.Waiting, ActiveAdmissions: ls.ActiveAdmissions, Carried: ls.Carried, MaxActive: ls.MaxActive}
	}
	return out, nil
}

// GateOn switches the event's waiting room on: 200 with the live session when there is one (settings
// untouched), else a new one with prequeue_at = now, opens_at = max(now, the event's earliest ticket-type
// sale_starts_at), closes_at = NULL and the create defaults. Concurrent calls end in one session: the loser
// of wrs_one_live (23505) returns the winner.
func (s *Service) GateOn(ctx context.Context, id string, body map[string]any, staffID string) (Session, error) {
	ev, err := gateEventID(id)
	if err != nil {
		return Session{}, err
	}
	var is issues
	strictKeys(&is, body, gateOnKeys)
	in := map[string]any{"opensAt": float64(0)}
	for _, k := range gateOnKeys {
		if v, ok := body[k]; ok {
			in[k] = v
		}
	}
	v, cis := parseCreate(in)
	for _, m := range cis {
		is = append(is, m)
	}
	if len(is) > 0 {
		return Session{}, issuesErr(is)
	}
	// a concurrent ON that won wrs_one_live (23505) is the answer; when it has already been switched off
	// again by the time we look, the create is retried once, after that the caller is told to retry (409).
	for attempt := 0; ; attempt++ {
		out, err := s.gateOnTx(ctx, ev, v, staffID)
		if err == nil {
			return s.arm(ctx, out)
		}
		if pgCode(err) != "23505" {
			return Session{}, err
		}
		row, rerr := s.liveEventSession(ctx, ev)
		if rerr != nil {
			return Session{}, rerr
		}
		if row != nil {
			return s.arm(ctx, row)
		}
		if attempt > 0 {
			return Session{}, conflict(map[string]any{"reason": "GATE_SWITCHING"})
		}
	}
}

// arm writes the gate's armed marker (wrredis Keys.Armed) after the ON commit (fix round 2): commerce's guard
// reads it, with the queue's cfg, as the witness of a gate its projection has not seen yet, so a gate switched
// on while the queue controller is down (no cfg written) or the relay is behind still gates the event's orders.
// The session is committed first; a failed Redis write then answers 503 WR_RECOVERING (Retry-After: 1) with the
// session id, never a silent success: the gate is on in PG, and ON again (idempotent: the same session) re-arms.
func (s *Service) arm(ctx context.Context, row *pg.SessionRow) (Session, error) {
	if err := s.storeFor(row.QueueID).Arm(ctx, int64(row.Epoch), row.ID); err != nil {
		s.log.Error("gate on: armed marker not written; the guard may not see this gate until the controller writes cfg",
			"eventId", row.QueueID, "sessionId", row.ID, "err", err.Error())
		one := 1
		return Session{}, &Error{Code: string(core.ErrRecovering), Status: 503, RetryAfterS: &one,
			Details: map[string]any{"reason": "GATE_NOT_ARMED", "sessionId": row.ID}}
	}
	return ToSession(row), nil
}

func (s *Service) gateOnTx(ctx context.Context, ev string, v createInput, staffID string) (*pg.SessionRow, error) {
	var out *pg.SessionRow
	err := s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		g, err := s.repo.GateEventRow(ctx, c, ev)
		if err != nil {
			return err
		}
		if g == nil {
			return eventStatePending()
		}
		switch g.Status {
		case "PUBLISHED", "ON_SALE", "SOLD_OUT":
		default:
			return notSellable(g.Status)
		}
		live, err := s.repo.LiveEventSession(ctx, c, ev, false)
		if err != nil {
			return err
		}
		if live != nil {
			out = live
			return nil
		}
		opens := g.Now
		if g.FirstSaleStart != nil && g.FirstSaleStart.After(opens) {
			opens = *g.FirstSaleStart
		}
		row, err := s.repo.CreateSession(ctx, pg.NewSession{
			PrequeueAt: g.Now, OpensAt: opens, ClosesAt: nil, Rate: v.Rate, CreatedBy: staffID, QueueID: ev,
			Burst: v.Burst.ptr(), MaxActive: v.MaxActive.ptr(), AdmissionTtlS: v.AdmissionTtlS.ptr(), EventID: &ev,
		}, c)
		if err != nil {
			return err
		}
		out = row
		return s.repo.Audit(ctx, staffID, "WR_GATE_ON", ev, map[string]any{
			"sessionId": row.ID, "epoch": row.Epoch, "prequeueAt": JSDate(row.PrequeueAt), "opensAt": JSDate(row.OpensAt),
			"rate": row.Rate, "burst": row.Burst, "maxActive": row.MaxActive, "admissionTtlS": row.AdmissionTtlS,
		}, c)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) liveEventSession(ctx context.Context, ev string) (*pg.SessionRow, error) {
	ctx, cancel := s.pgCtx(ctx)
	defer cancel()
	return s.repo.LiveEventSession(ctx, nil, ev, false)
}

// GateOff ends the event's live session now (state ENDED; the controller ends it in Redis): queued buyers
// are no longer gated, admitted ones keep their admission. Already off → 200 with no session.
func (s *Service) GateOff(ctx context.Context, id, staffID string) (GateOffResult, error) {
	ev, err := gateEventID(id)
	if err != nil {
		return GateOffResult{}, err
	}
	// the queue size for the audit row is read from Redis before the transaction, not while it holds the
	// session's FOR UPDATE and the event's SHARE lock; a session that changed in between is "unknown".
	pre, err := s.liveEventSession(ctx, ev)
	if err != nil {
		return GateOffResult{}, err
	}
	var preQ queuedSize
	if pre != nil {
		preQ = s.queued(ctx, pre)
	}
	var out *pg.SessionRow
	err = s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		g, err := s.repo.GateEventRow(ctx, c, ev)
		if err != nil {
			return err
		}
		if g == nil {
			return eventStatePending()
		}
		cur, err := s.repo.LiveEventSession(ctx, c, ev, true)
		if err != nil || cur == nil {
			return err
		}
		q := preQ
		if pre == nil || pre.ID != cur.ID {
			q = queuedSize{Unknown: true}
		}
		row, err := s.repo.ApplyAdminTransition(ctx, c, pg.AdminTransition{ID: cur.ID, To: string(core.SessionEnded), At: g.Now})
		if err != nil {
			return err
		}
		out = row
		s.log.Info("gate off", "eventId", ev, "sessionId", cur.ID, "from", cur.State, "staffId", staffID)
		return s.repo.Audit(ctx, staffID, "WR_GATE_OFF", ev, map[string]any{
			"sessionId": cur.ID, "from": cur.State, "to": core.SessionEnded, "reason": ReasonAdminOff,
			"waiting": q.Waiting, "pre": q.Pre, "unknown": q.Unknown,
		}, c)
	})
	if err != nil {
		return GateOffResult{}, err
	}
	if out == nil {
		return GateOffResult{}, nil
	}
	// the armed marker of this session (best effort: a stale one is ignored by the guard once its projection
	// holds this epoch, and the controller deletes it when it ends the session in Redis)
	if _, err := s.storeFor(out.QueueID).Disarm(ctx, int64(out.Epoch), out.ID); err != nil {
		s.log.Warn("gate off: armed marker not cleared", "eventId", ev, "sessionId", out.ID, "err", err.Error())
	}
	sess := ToSession(out)
	return GateOffResult{Session: &sess}, nil
}
