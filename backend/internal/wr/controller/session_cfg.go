package controller

import (
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// SessionParams is the PG-owned cfg fields of a session (spec 06 §4.1); version = updated_at in ms.
func SessionParams(s *pg.SessionRow) store.CfgPatch {
	burst := s.Rate * 2
	if s.Burst != nil {
		burst = *s.Burst
	}
	maxActive := s.Rate * 300
	if s.MaxActive != nil {
		maxActive = *s.MaxActive
	}
	closes := store.Null[int64]()
	if s.ClosesAt != nil {
		closes = store.Some(s.ClosesAt.UnixMilli())
	}
	return store.CfgPatch{
		SessionID:            store.Ptr(s.ID),
		Version:              store.Ptr(s.UpdatedAt.UnixMilli()),
		Rate:                 store.Ptr(float64(s.Rate)),
		Burst:                store.Ptr(float64(burst)),
		MaxActive:            store.Ptr(int64(maxActive)),
		HoldRate:             store.Ptr(float64(s.HoldRate)),
		HoldBudget:           store.Ptr(int64(s.HoldBudget)),
		AdmissionTtlS:        store.Ptr(int64(s.AdmissionTtlS)),
		RedeemWindowS:        store.Ptr(int64(s.RedeemWindowS)),
		HardPause:            store.Ptr(s.HardPause),
		AutoBrake:            store.Ptr(s.AutoBrake),
		RequirePhoneVerified: store.Ptr(s.RequirePhoneVerified),
		TurnstileMode:        store.Ptr(s.TurnstileMode),
		MessageVi:            nullable(s.MessageVi),
		MessageEn:            nullable(s.MessageEn),
		OpensAt:              store.Ptr(s.OpensAt.UnixMilli()),
		PrequeueAt:           store.Ptr(s.PrequeueAt.UnixMilli()),
		ClosesAt:             closes,
	}
}

func nullable[T any](p *T) *store.Nullable[T] {
	if p == nil {
		return store.Null[T]()
	}
	return store.Some(*p)
}

// CfgOverrides are the optional fields of cfgFromSession's second argument; nil = default.
type CfgOverrides struct {
	State       *core.WrState
	Gen         *int64
	BrakeFactor *float64
}

// CfgFromSession is a full cfg seeded from PG (new session, or recovery with cfg lost).
func CfgFromSession(s *pg.SessionRow, o CfgOverrides) store.WrCfg {
	c := ApplyPatch(store.WrCfg{}, SessionParams(s))
	c.State = core.ToWrState(s.State)
	if o.State != nil {
		c.State = *o.State
	}
	c.Epoch = int64(s.Epoch)
	if o.Gen != nil {
		c.Gen = *o.Gen
	}
	c.BrakeFactor = 1
	if o.BrakeFactor != nil {
		c.BrakeFactor = *o.BrakeFactor
	}
	return c
}

// ApplyPatch is `{ ...cfg, ...patch }`: every non-nil patch field replaces the cfg field.
func ApplyPatch(c store.WrCfg, p store.CfgPatch) store.WrCfg {
	set := func(dst *int64, v *int64) {
		if v != nil {
			*dst = *v
		}
	}
	setF := func(dst *float64, v *float64) {
		if v != nil {
			*dst = *v
		}
	}
	setB := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	setN := func(dst **int64, v *store.Nullable[int64]) {
		if v != nil {
			if v.Null {
				*dst = nil
			} else {
				x := v.Val
				*dst = &x
			}
		}
	}
	setS := func(dst **string, v *store.Nullable[string]) {
		if v != nil {
			if v.Null {
				*dst = nil
			} else {
				x := v.Val
				*dst = &x
			}
		}
	}
	if p.SessionID != nil {
		c.SessionID = *p.SessionID
	}
	set(&c.Version, p.Version)
	setF(&c.Rate, p.Rate)
	setF(&c.Burst, p.Burst)
	set(&c.MaxActive, p.MaxActive)
	setF(&c.HoldRate, p.HoldRate)
	set(&c.HoldBudget, p.HoldBudget)
	set(&c.AdmissionTtlS, p.AdmissionTtlS)
	set(&c.RedeemWindowS, p.RedeemWindowS)
	setF(&c.BrakeFactor, p.BrakeFactor)
	setB(&c.HardPause, p.HardPause)
	setB(&c.AutoBrake, p.AutoBrake)
	setB(&c.RequirePhoneVerified, p.RequirePhoneVerified)
	if p.TurnstileMode != nil {
		c.TurnstileMode = *p.TurnstileMode
	}
	setS(&c.MessageVi, p.MessageVi)
	setS(&c.MessageEn, p.MessageEn)
	set(&c.OpensAt, p.OpensAt)
	set(&c.PrequeueAt, p.PrequeueAt)
	setN(&c.ClosesAt, p.ClosesAt)
	setN(&c.AutoHardPausedAt, p.AutoHardPausedAt)
	return c
}
