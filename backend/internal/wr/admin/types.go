package admin

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"

	"github.com/dticket/backend/internal/wr/pg"
)

// JSDate marshals as Date.prototype.toJSON: ISO 8601, UTC, milliseconds.
type JSDate time.Time

func (d JSDate) MarshalJSON() ([]byte, error) {
	return []byte(`"` + time.Time(d).UTC().Format("2006-01-02T15:04:05.000Z") + `"`), nil
}

func jsDatePtr(t *time.Time) *JSDate {
	if t == nil {
		return nil
	}
	d := JSDate(*t)
	return &d
}

// Session is a SessionRow as the TS service returns it (toSession; Dates as ISO strings).
type Session struct {
	ID                   string  `json:"id"`
	QueueID              string  `json:"queueId"`
	Epoch                int     `json:"epoch"`
	State                string  `json:"state"`
	PrequeueAt           JSDate  `json:"prequeueAt"`
	OpensAt              JSDate  `json:"opensAt"`
	ClosesAt             *JSDate `json:"closesAt"`
	Rate                 int     `json:"rate"`
	Burst                *int    `json:"burst"`
	MaxActive            *int    `json:"maxActive"`
	HoldRate             int     `json:"holdRate"`
	HoldBudget           int     `json:"holdBudget"`
	AdmissionTtlS        int     `json:"admissionTtlS"`
	RedeemWindowS        int     `json:"redeemWindowS"`
	AutoBrake            bool    `json:"autoBrake"`
	HardPause            bool    `json:"hardPause"`
	HardPauseClearedAt   *JSDate `json:"hardPauseClearedAt"`
	RequirePhoneVerified bool    `json:"requirePhoneVerified"`
	TurnstileMode        string  `json:"turnstileMode"`
	MessageVi            *string `json:"messageVi"`
	MessageEn            *string `json:"messageEn"`
	IssuedCeiling        int64   `json:"issuedCeiling"`
	CreatedBy            string  `json:"createdBy"`
	CreatedAt            JSDate  `json:"createdAt"`
	UpdatedAt            JSDate  `json:"updatedAt"`
	EventID              *string `json:"eventId"`
}

// ToSession is toSession.
func ToSession(r *pg.SessionRow) Session {
	return Session{
		ID: r.ID, QueueID: r.QueueID, Epoch: r.Epoch, State: string(r.State),
		PrequeueAt: JSDate(r.PrequeueAt), OpensAt: JSDate(r.OpensAt), ClosesAt: jsDatePtr(r.ClosesAt),
		Rate: r.Rate, Burst: r.Burst, MaxActive: r.MaxActive, HoldRate: r.HoldRate, HoldBudget: r.HoldBudget,
		AdmissionTtlS: r.AdmissionTtlS, RedeemWindowS: r.RedeemWindowS, AutoBrake: r.AutoBrake, HardPause: r.HardPause,
		HardPauseClearedAt: jsDatePtr(r.HardPauseClearedAt), RequirePhoneVerified: r.RequirePhoneVerified,
		TurnstileMode: r.TurnstileMode, MessageVi: r.MessageVi, MessageEn: r.MessageEn, IssuedCeiling: r.IssuedCeiling,
		CreatedBy: r.CreatedBy, CreatedAt: JSDate(r.CreatedAt), UpdatedAt: JSDate(r.UpdatedAt), EventID: r.EventID,
	}
}

// fields is the session as a JSON object (patch audit `before`).
func (s Session) fields() map[string]any {
	b, _ := json.Marshal(s)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

// MarshalJSON is `{ ...row, writerLagMs }`: the key exists only for resume.
func (a ActionResult) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(a.Session)
	if err != nil || !a.HasWriterLag {
		return b, err
	}
	lag := []byte("null")
	if a.WriterLagMs != nil {
		lag = strconv.AppendInt(nil, *a.WriterLagMs, 10)
	}
	b = bytes.TrimSuffix(b, []byte("}"))
	b = append(b, `,"writerLagMs":`...)
	b = append(b, lag...)
	return append(b, '}'), nil
}

// LiveOff is /live for a session Redis does not run.
type LiveOff struct {
	SessionID string `json:"sessionId"`
	Live      bool   `json:"live"`
	State     string `json:"state"`
}

// LiveStats is /live (§10.1) while Redis runs the session.
type LiveStats struct {
	SessionID           string   `json:"sessionId"`
	Live                bool     `json:"live"`
	State               string   `json:"state"`
	PgState             *string  `json:"pgState"`
	Gen                 int64    `json:"gen"`
	Version             int64    `json:"version"`
	Issued              int64    `json:"issued"`
	Serving             int64    `json:"serving"`
	Waiting             int64    `json:"waiting"`
	PreCount            int64    `json:"preCount"`
	JoinsPerSec         float64  `json:"joinsPerSec"`
	CalledPerSec        float64  `json:"calledPerSec"`
	RedeemsPerSec       float64  `json:"redeemsPerSec"`
	Redeem429PerSec     float64  `json:"redeem429PerSec"`
	AbandonsPerSec      float64  `json:"abandonsPerSec"`
	RedeemRatio         float64  `json:"redeemRatio"`
	Backlog             float64  `json:"backlog"`
	ActiveAdmissions    int64    `json:"activeAdmissions"` // live admissions only
	Carried             int64    `json:"carried"`          // in the checkout before the queue went live; counts against maxActive too
	MaxActive           int64    `json:"maxActive"`
	HoldsPerSec         float64  `json:"holdsPerSec"`
	HoldBudget429PerSec float64  `json:"holdBudget429PerSec"`
	HoldGlobal503PerSec float64  `json:"holdGlobal503PerSec"`
	BrakeFactor         float64  `json:"brakeFactor"`
	Rate                float64  `json:"rate"`
	EffectiveRate       float64  `json:"effectiveRate"`
	EtaLastSeconds      *float64 `json:"etaLastSeconds"`
	StatusOriginRps     float64  `json:"statusOriginRps"`
	WriterLagMs         int64    `json:"writerLagMs"`
	Ceiling             int64    `json:"ceiling"`
	CeilingHeadroom     int64    `json:"ceilingHeadroom"`
	FlagsOpen           *int     `json:"flagsOpen"`
	HardPause           bool     `json:"hardPause"`
	AutoHardPausedAt    *int64   `json:"autoHardPausedAt"`
	At                  JSDate   `json:"at"`
}

// FlagView is FlagRow + customerScore + priority.
type FlagView struct {
	ID            string          `json:"id"`
	SessionID     string          `json:"sessionId"`
	CustomerID    string          `json:"customerId"`
	Rule          string          `json:"rule"`
	Score         int             `json:"score"`
	Details       json.RawMessage `json:"details"`
	Status        string          `json:"status"`
	CreatedAt     JSDate          `json:"createdAt"`
	CustomerScore int64           `json:"customerScore"`
	Priority      bool            `json:"priority"`
}

type ReportJoins struct {
	Total int `json:"total"`
	Pre   int `json:"pre"`
	Post  int `json:"post"`
}

type ReportWaits struct {
	P50 *float64 `json:"p50"`
	P95 *float64 `json:"p95"`
	P99 *float64 `json:"p99"`
}

type ReportFlags struct {
	Total     int `json:"total"`
	Open      int `json:"open"`
	Revoked   int `json:"revoked"`
	Dismissed int `json:"dismissed"`
}

type ReportEvent struct {
	Action  string          `json:"action"`
	Actor   string          `json:"actor"`
	At      JSDate          `json:"at"`
	Details json.RawMessage `json:"details"`
}

// SessionReport is the §11.3 report.
type SessionReport struct {
	SessionID   string        `json:"sessionId"`
	Epoch       int           `json:"epoch"`
	State       string        `json:"state"`
	Joins       ReportJoins   `json:"joins"`
	Called      int64         `json:"called"`
	Redeems     int           `json:"redeems"`
	RedeemRatio *float64      `json:"redeemRatio"`
	WaitSeconds ReportWaits   `json:"waitSeconds"`
	Orders      int           `json:"orders"`
	Flags       ReportFlags   `json:"flags"`
	Revocations int           `json:"revocations"`
	Events      []ReportEvent `json:"events"`
	ShuffleSeed *string       `json:"shuffleSeed"`
}

// auditSeed is `details?.seed` when it is a string.
func auditSeed(details json.RawMessage) *string {
	var d struct {
		Seed any `json:"seed"`
	}
	if json.Unmarshal(details, &d) != nil {
		return nil
	}
	if s, ok := d.Seed.(string); ok {
		return &s
	}
	return nil
}
