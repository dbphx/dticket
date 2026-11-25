// Package idempotency is tier T1 of 07 §4: the Idempotency-Key store (table idempotency_key, 02 §1.11) and
// the HTTP middleware that guards side-effecting POSTs (07 §4.1).
//
// Lifecycle of a key (scope, key):
//
//	Begin      INSERT IN_PROGRESS (lease 30 s, expiry 24 h) or, on conflict: 422 reused / replay / 409 / lease takeover
//	CompleteTx 2xx: COMPLETED in the handler's business tx (result and record commit atomically)
//	Complete   4xx: COMPLETED in its own tx, after the business tx rolled back
//	Release    5xx / panic: DELETE, so the client's retry runs again from scratch
//
// Fencing: Begin hands the owner a lease token (column lease, renewed on every takeover) in the Entry.
// Complete, CompleteTx and Release only touch the row that is still IN_PROGRESS under that token, route and
// request hash: a COMPLETED result is never overwritten or deleted, and a run that lost its lease (taken
// over, or the row expired and was re-inserted) can neither complete nor release the new owner's row.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrInProgress: another request holds the key (409 IDEMPOTENCY_IN_PROGRESS, Retry-After: 1).
	ErrInProgress = errors.New("idempotency key in progress")
	// ErrKeyReused: the key was used for another route or request body (422 IDEMPOTENCY_KEY_REUSED).
	ErrKeyReused = errors.New("idempotency key reused")
	// ErrNotOwned: Complete/CompleteTx found no IN_PROGRESS row under the Entry's lease (already completed,
	// released, or taken over after the 30 s lease expired). From CompleteTx: roll the business tx back, call
	// Skip(w) and answer 409 IDEMPOTENCY_IN_PROGRESS with Retry-After: 1 (the client's retry gets the owner's
	// result).
	ErrNotOwned = errors.New("idempotency key not in progress")
)

// Entry identifies one keyed request. Hash is the hex SHA-256 of the canonical body (HashBody).
// Begin sets the unexported lease token when it grants ownership; Complete / CompleteTx / Release need it,
// so a handler must use the Entry from FromContext (BeginMiddleware puts the leased Entry there).
type Entry struct {
	Scope, Key, Route, Hash string

	lease string
}

// Replay is the stored response of a COMPLETED key.
type Replay struct {
	Status int
	Body   []byte
}

// Store reads and writes idempotency_key.
type Store struct {
	pool *pgxpool.Pool
	// Log receives the middleware's warnings and errors (nil = slog.Default()).
	Log *slog.Logger
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (e Entry) hash() ([]byte, error) {
	h, err := hex.DecodeString(e.Hash)
	if err != nil || len(h) != sha256.Size {
		return nil, fmt.Errorf("idempotency: bad entry hash %q", e.Hash)
	}
	return h, nil
}

// HashBody is the hex SHA-256 of the canonical request body: a JSON body is decoded (numbers kept as
// written) and re-encoded, which sorts object keys and drops insignificant whitespace; anything else
// (empty, not JSON, trailing data) hashes the raw bytes.
func HashBody(body []byte) string {
	return HashBodyIgnoring(body)
}

// HashBodyIgnoring is HashBody without the named top-level fields of a JSON object body: fields that change
// on every retry of the same intent (a single-use Turnstile token) must not turn a retry into
// IDEMPOTENCY_KEY_REUSED.
func HashBodyIgnoring(body []byte, ignore ...string) string {
	sum := sha256.Sum256(canonical(body, ignore...))
	return hex.EncodeToString(sum[:])
}

func canonical(body []byte, ignore ...string) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return body
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return body
	}
	if _, err := dec.Token(); err != io.EOF {
		return body
	}
	if obj, ok := v.(map[string]any); ok {
		for _, k := range ignore {
			delete(obj, k)
		}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return body
	}
	return out
}

// Lookup is read-only: (status, body, true) when the key is COMPLETED, unexpired, with the same route and
// hash. Anything else (absent, in progress, reused, expired) is done=false and left to Begin.
func (s *Store) Lookup(ctx context.Context, e Entry) (status int, body []byte, done bool, err error) {
	h, err := e.hash()
	if err != nil {
		return 0, nil, false, err
	}
	err = s.pool.QueryRow(ctx, `
		SELECT response_status, response_body FROM idempotency_key
		WHERE scope = $1 AND key = $2 AND route = $3 AND request_hash = $4
		  AND status = 'COMPLETED' AND expires_at > now()`,
		e.Scope, e.Key, e.Route, h).Scan(&status, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, fmt.Errorf("idempotency lookup: %w", err)
	}
	return status, body, true, nil
}

// Begin implements 07 §4.1 steps 1–2: (nil, nil) means the caller owns the key (e now carries the lease
// token) and runs the request; a *Replay is a COMPLETED result to send back; ErrInProgress / ErrKeyReused
// are client answers.
func (s *Store) Begin(ctx context.Context, e *Entry) (*Replay, error) {
	e.lease = ""
	h, err := e.hash()
	if err != nil {
		return nil, err
	}
	// a row can vanish between INSERT and SELECT (released, expired and swept): try again, a few times
	for range 3 {
		var lease string
		err := s.pool.QueryRow(ctx, `
			INSERT INTO idempotency_key (scope, key, route, request_hash, status, locked_until, expires_at, lease)
			VALUES ($1, $2, $3, $4, 'IN_PROGRESS', now() + interval '30 seconds', now() + interval '24 hours', gen_random_uuid())
			ON CONFLICT (scope, key) DO NOTHING
			RETURNING lease::text`,
			e.Scope, e.Key, e.Route, h).Scan(&lease)
		if err == nil {
			e.lease = lease
			return nil, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("idempotency begin: %w", err)
		}

		var (
			route, status   string
			hash, body      []byte
			respStatus      *int
			locked, expired bool
		)
		err = s.pool.QueryRow(ctx, `
			SELECT route, request_hash, status, response_status, response_body,
			       locked_until > now(), expires_at <= now()
			FROM idempotency_key WHERE scope = $1 AND key = $2`,
			e.Scope, e.Key).Scan(&route, &hash, &status, &respStatus, &body, &locked, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("idempotency begin read: %w", err)
		}
		if expired {
			// past its 24 h: the key is free again, whatever it held (the daily sweep may lag)
			if _, err := s.pool.Exec(ctx, `DELETE FROM idempotency_key WHERE scope = $1 AND key = $2 AND expires_at <= now()`,
				e.Scope, e.Key); err != nil {
				return nil, fmt.Errorf("idempotency begin expire: %w", err)
			}
			continue
		}
		if route != e.Route || !bytes.Equal(hash, h) {
			return nil, ErrKeyReused
		}
		if status == "COMPLETED" {
			if respStatus == nil {
				return nil, fmt.Errorf("idempotency: completed key %s without status", e.Key)
			}
			return &Replay{Status: *respStatus, Body: body}, nil
		}
		if locked {
			return nil, ErrInProgress
		}
		// lease expired: the request that held it is presumed dead; take over at most once
		// a new token fences the previous owner out of Complete / Release
		err = s.pool.QueryRow(ctx, `
			UPDATE idempotency_key SET locked_until = now() + interval '30 seconds', lease = gen_random_uuid()
			WHERE scope = $1 AND key = $2 AND status = 'IN_PROGRESS' AND locked_until <= now()
			RETURNING lease::text`,
			e.Scope, e.Key).Scan(&lease)
		if err == nil {
			e.lease = lease
			return nil, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("idempotency takeover: %w", err)
		}
		return nil, ErrInProgress
	}
	return nil, ErrInProgress
}

// owned is the WHERE clause of every owner write: still in progress, under this lease, for this request.
const owned = `scope = $1 AND key = $2 AND status = 'IN_PROGRESS' AND lease = $3::uuid AND route = $4 AND request_hash = $5`

func (e Entry) ownerArgs() ([]any, error) {
	if e.lease == "" {
		return nil, ErrNotOwned // not an Entry granted by Begin
	}
	h, err := e.hash()
	if err != nil {
		return nil, err
	}
	return []any{e.Scope, e.Key, e.lease, e.Route, h}, nil
}

func complete(ctx context.Context, x execer, e Entry, status int, body []byte) error {
	if !json.Valid(body) {
		return fmt.Errorf("idempotency complete: response body is not JSON")
	}
	args, err := e.ownerArgs()
	if err != nil {
		return err
	}
	tag, err := x.Exec(ctx, `
		UPDATE idempotency_key SET status = 'COMPLETED', response_status = $6, response_body = $7::jsonb
		WHERE `+owned, append(args, status, string(body))...)
	if err != nil {
		return fmt.Errorf("idempotency complete: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotOwned
	}
	return nil
}

// CompleteTx records a 2xx result inside the handler's business tx (07 §4.1). Call it as the last statement
// of the business tx, then commit and set CompletedHeader on the response. ErrNotOwned means this run lost
// the key (completed or taken over by another run): roll the business tx back, call Skip(w) and answer
// 409 IDEMPOTENCY_IN_PROGRESS with Retry-After: 1.
func (s *Store) CompleteTx(ctx context.Context, tx pgx.Tx, e Entry, status int, body []byte) error {
	return complete(ctx, tx, e, status, body)
}

// Complete records a 4xx result in its own tx (the business tx has rolled back).
func (s *Store) Complete(ctx context.Context, e Entry, status int, body []byte) error {
	return complete(ctx, s.pool, e, status, body)
}

// Release deletes the caller's IN_PROGRESS key (5xx, panic, timeout) so the client's retry runs again.
// A COMPLETED key, or one now held under another lease, is left alone (no error: there is nothing of ours
// to release).
func (s *Store) Release(ctx context.Context, e Entry) error {
	args, err := e.ownerArgs()
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM idempotency_key WHERE `+owned, args...); err != nil {
		return fmt.Errorf("idempotency release: %w", err)
	}
	return nil
}

// DeleteExpired removes keys past expires_at (daily job, registered with the runner wiring).
func (s *Store) DeleteExpired(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM idempotency_key WHERE expires_at < now()`)
	if err != nil {
		return 0, fmt.Errorf("idempotency delete expired: %w", err)
	}
	return tag.RowsAffected(), nil
}
