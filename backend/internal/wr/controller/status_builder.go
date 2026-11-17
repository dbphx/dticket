package controller

import (
	"math"
	"time"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// StatusMessage is status.message; nil = JSON null.
type StatusMessage struct {
	Vi *string `json:"vi"`
	En *string `json:"en"`
}

// StatusJSON is the `GET /wr/v1/status` body (spec 06 §7.1), prebuilt by the controller into
// `wr:{qid}:status`. Field order is the TS object order; nullable fields are pointers (never omitted).
type StatusJSON struct {
	Qid             string                       `json:"qid"`
	Ep              *int64                       `json:"ep"`
	Gen             *int64                       `json:"gen"`
	State           core.WrState                 `json:"state"`
	HardPause       bool                         `json:"hardPause"`
	Serving         int64                        `json:"serving"`
	Issued          int64                        `json:"issued"`
	AdvancePerSec   float64                      `json:"advancePerSec"`
	OpensAt         *string                      `json:"opensAt"`
	RedeemWindowSec *int64                       `json:"redeemWindowSec"`
	Message         StatusMessage                `json:"message"`
	Events          []adapters.EventAvailability `json:"events"`
	UpdatedAt       string                       `json:"updatedAt"`
}

// StatusCounts are the live numbers buildStatus takes besides cfg.
type StatusCounts struct {
	Serving, Issued int64
	AdvancePerSec   float64
}

const maxStatusEvents = 20

var vn = time.FixedZone("+07:00", 7*3600)

// ToVnIso is ISO-8601 in Asia/Ho_Chi_Minh (fixed +07:00, no DST).
func ToVnIso(ms int64, withMs bool) string {
	t := time.UnixMilli(ms).In(vn)
	if withMs {
		return t.Format("2006-01-02T15:04:05.000") + "+07:00"
	}
	return t.Format("2006-01-02T15:04:05") + "+07:00"
}

// jsRound is Math.round (half up toward +Inf).
func jsRound(x float64) float64 { return math.Floor(x + 0.5) }

func BuildStatus(cfg store.WrCfg, s StatusCounts, events []adapters.EventAvailability, now int64, qid string) StatusJSON {
	if len(events) > maxStatusEvents {
		events = events[:maxStatusEvents]
	}
	if events == nil {
		events = []adapters.EventAvailability{}
	}
	ep, gen, rw := cfg.Epoch, cfg.Gen, cfg.RedeemWindowS
	opens := ToVnIso(cfg.OpensAt, false)
	return StatusJSON{
		Qid: qid, Ep: &ep, Gen: &gen, State: cfg.State, HardPause: cfg.HardPause,
		Serving: s.Serving, Issued: s.Issued, AdvancePerSec: jsRound(s.AdvancePerSec*10) / 10,
		OpensAt: &opens, RedeemWindowSec: &rw,
		Message: StatusMessage{Vi: cfg.MessageVi, En: cfg.MessageEn},
		Events:  events, UpdatedAt: ToVnIso(now, true),
	}
}

// BuildOffStatus: no live session (Review#4). Served by the controller and by the HTTP layer.
func BuildOffStatus(now int64, qid string) StatusJSON {
	return StatusJSON{
		Qid: qid, State: core.StateOff, Events: []adapters.EventAvailability{}, UpdatedAt: ToVnIso(now, true),
	}
}
