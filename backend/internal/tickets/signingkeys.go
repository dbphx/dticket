package tickets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/tickets/qr"
)

// maxKid: ticket_signing_key.kid and ticket.signing_kid are smallint (spec 03 §2.1), the QR kid a u16.
const maxKid = 32767

// SyncSigningKeys records the signer's public keys in ticket_signing_key at start (one tx under a table
// lock, so two instances starting together agree):
//   - the active kid is ACTIVE (inserted, or a RETIRED row re-activated); a REVOKED active kid is refused;
//   - any other configured kid not yet known is inserted RETIRED (verify only); a known one keeps its status;
//   - a row ACTIVE for another kid becomes RETIRED (one active kid);
//   - a known kid configured with another public key is refused (its issued QRs would stop verifying),
//     except in development (dev = true: the dev keys were regenerated; the row is updated, logged).
func SyncSigningKeys(ctx context.Context, pool *pgxpool.Pool, s *qr.Signer, dev bool, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	keys := s.PublicKeys()
	active := s.ActiveKid()
	for kid := range keys {
		if kid > maxKid {
			return fmt.Errorf("ticket signing key kid %d: ticketing stores kids as smallint (1..%d)", kid, maxKid)
		}
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE ticket_signing_key IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		type row struct {
			pub    []byte
			status string
		}
		rows, err := tx.Query(ctx, `SELECT kid, public_key, status FROM ticket_signing_key`)
		if err != nil {
			return err
		}
		known := map[uint16]row{}
		for rows.Next() {
			var kid int16
			var r row
			if err := rows.Scan(&kid, &r.pub, &r.status); err != nil {
				rows.Close()
				return err
			}
			known[uint16(kid)] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, kid := range slices.Sorted(maps.Keys(keys)) {
			pub := []byte(keys[kid])
			r, ok := known[kid]
			switch {
			case !ok:
				status := "RETIRED"
				if kid == active {
					status = "ACTIVE"
				}
				if _, err := tx.Exec(ctx, `INSERT INTO ticket_signing_key (kid, public_key, status, activated_at, retired_at)
                    VALUES ($1, $2, $3, now(), CASE WHEN $3 = 'RETIRED' THEN now() END)`, int16(kid), pub, status); err != nil {
					return err
				}
				log.Info("ticket signing key recorded", "kid", kid, "status", status)
				continue
			case !bytes.Equal(r.pub, pub):
				if !dev {
					return fmt.Errorf("ticket signing key kid %d: configured public key differs from the recorded one (a kid is never reused)", kid)
				}
				log.Warn("ticket signing key kid changed its key (development: recorded anew; QRs signed before no longer verify)", "kid", kid)
				if _, err := tx.Exec(ctx, `UPDATE ticket_signing_key SET public_key = $2 WHERE kid = $1`, int16(kid), pub); err != nil {
					return err
				}
			}
			if kid != active {
				continue
			}
			switch r.status {
			case "REVOKED":
				return fmt.Errorf("ticket signing key kid %d is REVOKED: set TICKET_SIGNING_ACTIVE_KID to another kid", kid)
			case "RETIRED":
				if _, err := tx.Exec(ctx, `UPDATE ticket_signing_key SET status = 'ACTIVE', activated_at = now(), retired_at = NULL
                    WHERE kid = $1`, int16(kid)); err != nil {
					return err
				}
				log.Info("ticket signing key re-activated", "kid", kid)
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE ticket_signing_key SET status = 'RETIRED', retired_at = now()
          WHERE status = 'ACTIVE' AND kid <> $1`, int16(active))
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			log.Info("ticket signing keys retired (another kid is active)", "count", tag.RowsAffected(), "active", active)
		}
		return nil
	})
}

// ErrSigningRequired: ticketing outside development / test without TICKET_SIGNING_* (it would never issue).
var ErrSigningRequired = errors.New("TICKET_SIGNING_KEYS and TICKET_SIGNING_ACTIVE_KID are required outside development / test")

// LoadSigner reads the ticket signing keys from env for a process that runs ticketing (cmd/ticketing, or
// commerce in TICKETING_MODE=inprocess). Not configured: ErrSigningRequired outside development / test; in
// development a nil signer and a WARN (tickets.issue jobs fail and are retried until keys are set: never an
// unsigned ticket).
func LoadSigner(env func(string) string, dev bool, log *slog.Logger) (*qr.Signer, error) {
	s, err := qr.LoadSigner(env)
	if errors.Is(err, qr.ErrNotConfigured) {
		if !dev {
			return nil, ErrSigningRequired
		}
		log.Warn("ticketing: no ticket signing keys (run pnpm keys:dev): paid orders get no tickets until they are set; tickets.issue retries")
		return nil, nil
	}
	return s, err
}
