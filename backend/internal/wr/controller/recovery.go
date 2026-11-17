package controller

import (
	"context"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Spec 06 §9.1 recovery. Task 6 ports only EntryRestorer (the surface the http role calls); WrRecoveryJob
// arrives with Task 8.

// ticketStatus: the ticket writer may hold ADMITTED for a number whose admission is gone: that number is
// used up.
func ticketStatus(s core.EntryStatus) core.EntryStatus {
	if s == core.EntryAdmitted {
		return core.EntryUsedUp
	}
	return s
}

// RestorerStore is the Redis surface EntryRestorer needs (*store.Store).
type RestorerStore interface {
	RestoreEntry(ctx context.Context, cid string, e store.Entry) error
	GetEntry(ctx context.Context, cid string) (*store.Entry, error)
}

// RestorerRepo is the PG surface EntryRestorer needs (*pg.Repo).
type RestorerRepo interface {
	Ticket(ctx context.Context, sessionID, cid string) (*pg.TicketRow, error)
	IsRevoked(ctx context.Context, sessionID, cid string) (bool, error)
	ActiveAdmissionFor(ctx context.Context, sessionID, cid string, now time.Time) (*pg.AdmissionRow, error)
}

// EntryRestorer serves join branch 4 and `GET /me`: `e:{cid}` is missing but the customer holds a ticket.
// It restores the record from waiting_room_ticket only when the ticket's seq matches the row of the
// *current* session; a ticket from an older session finds no row and the caller treats the customer as
// new (Review#2).
type EntryRestorer struct {
	store RestorerStore
	repo  RestorerRepo
	clock func() int64
}

// NewEntryRestorer: clock nil = wall clock (ms).
func NewEntryRestorer(s RestorerStore, r RestorerRepo, clock func() int64) *EntryRestorer {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &EntryRestorer{store: s, repo: r, clock: clock}
}

// RestoreEntryFromPG returns the restored entry, or nil when PG has no matching row.
func (x *EntryRestorer) RestoreEntryFromPG(ctx context.Context, sessionID, cid string, ticketSeq *int64) (*store.Entry, error) {
	row, err := x.repo.Ticket(ctx, sessionID, cid)
	if err != nil || row == nil {
		return nil, err
	}
	if ticketSeq != nil && (row.Seq == nil || *row.Seq != *ticketSeq) {
		return nil, nil
	}
	entry := store.Entry{Seq: row.Seq, Status: ticketStatus(row.Status), FirstTryAt: row.FirstTryAtClock}
	revoked, err := x.repo.IsRevoked(ctx, sessionID, cid)
	if err != nil {
		return nil, err
	}
	if revoked {
		entry.Status = core.EntryRevoked
		return &entry, nil
	}
	// a live admission comes back as such: the customer must not be handed a second one
	adm, err := x.repo.ActiveAdmissionFor(ctx, sessionID, cid, time.UnixMilli(x.clock()))
	if err != nil {
		return nil, err
	}
	if adm != nil {
		seq, jti, exp, tok := adm.Seq, adm.JTI, adm.ExpiresAt.UnixMilli(), adm.Token
		entry.Seq, entry.Status, entry.Jti, entry.AdmExp, entry.AdmJwt = &seq, core.EntryAdmitted, &jti, &exp, &tok
		entry.HoldsUsed = int64(adm.HoldsUsed)
	}
	if err := x.store.RestoreEntry(ctx, cid, entry); err != nil {
		return nil, err
	}
	e, err := x.store.GetEntry(ctx, cid)
	if err != nil {
		return nil, err
	}
	if e != nil {
		return e, nil
	}
	return &entry, nil
}
