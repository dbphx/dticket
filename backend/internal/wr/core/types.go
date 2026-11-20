// Package core is the pure waiting-room library (types, keys, tickets, pacing math).
package core

type WrState string

const (
	StateOff        WrState = "OFF"
	StatePrequeue   WrState = "PREQUEUE"
	StateOpening    WrState = "OPENING"
	StateActive     WrState = "ACTIVE"
	StatePaused     WrState = "PAUSED"
	StateDraining   WrState = "DRAINING"
	StateRecovering WrState = "RECOVERING"
)

type SessionState string

const (
	SessionScheduled  SessionState = "SCHEDULED"
	SessionPrequeue   SessionState = "PREQUEUE"
	SessionOpening    SessionState = "OPENING"
	SessionActive     SessionState = "ACTIVE"
	SessionPaused     SessionState = "PAUSED"
	SessionDraining   SessionState = "DRAINING"
	SessionRecovering SessionState = "RECOVERING"
	SessionEnded      SessionState = "ENDED"
)

type EntryStatus string

const (
	EntryPre       EntryStatus = "PRE"
	EntryWaiting   EntryStatus = "WAITING"
	EntryAdmitted  EntryStatus = "ADMITTED"
	EntryUsedUp    EntryStatus = "USED_UP"
	EntryAbandoned EntryStatus = "ABANDONED"
	EntryExpired   EntryStatus = "EXPIRED"
	EntryRevoked   EntryStatus = "REVOKED"
)

// ToWrState: spec 06 §4.2, SCHEDULED and ENDED both map to OFF.
func ToWrState(s SessionState) WrState {
	if s == SessionScheduled || s == SessionEnded {
		return StateOff
	}
	return WrState(s)
}
