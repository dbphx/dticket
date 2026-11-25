package inventory

import (
	"context"
	"sort"

	"github.com/jackc/pgx/v5"
)

// Best available (01 §3.7): for a SEATED item without chosen seats, find runs ("islands") of available seats
// of the ticket type that are contiguous in one row of one section (pos_in_row with no gap), slide a window of
// qty over each, score = Σ rank + 2000 per side that would leave exactly one orphan seat, and try the best
// windows with the step 4a statement, each in its own SAVEPOINT. A failed attempt (a seat taken or locked
// since the read) marks the seats it missed, and the next candidate avoids them.

const (
	maxAttempts   = 3
	orphanPenalty = 2000
	islandsSQL    = `WITH a AS (
    SELECT id, section_id, row_label, pos_in_row, rank,
           pos_in_row - row_number() OVER (PARTITION BY section_id, row_label ORDER BY pos_in_row) AS grp
      FROM show_seat
     WHERE show_id = $1 AND ticket_type_id = $2 AND status = 'available'
  )
  SELECT array_agg(id::text ORDER BY pos_in_row), array_agg(rank ORDER BY pos_in_row)
    FROM a GROUP BY section_id, row_label, grp HAVING count(*) >= $3
   ORDER BY min(rank) LIMIT 30`
	maxTogetherSQL = `WITH a AS (
    SELECT section_id, row_label, pos_in_row - row_number() OVER (PARTITION BY section_id, row_label ORDER BY pos_in_row) AS grp
      FROM show_seat WHERE show_id = $1 AND ticket_type_id = $2 AND status = 'available' AND id <> ALL($3::uuid[])
  )
  SELECT coalesce(max(n), 0), coalesce(sum(n), 0) FROM (SELECT count(*) AS n FROM a GROUP BY section_id, row_label, grp) x`
)

type window struct {
	ids   []string
	score int
}

// candidateWindows returns every qty-window of the best islands, best first.
func candidateWindows(ctx context.Context, tx pgx.Tx, showID, ttID string, qty int) ([]window, error) {
	rows, err := tx.Query(ctx, islandsSQL, showID, ttID, qty)
	if err != nil {
		return nil, err
	}
	type island struct {
		ids   []string
		ranks []int32
	}
	islands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (island, error) {
		var i island
		return i, r.Scan(&i.ids, &i.ranks)
	})
	if err != nil {
		return nil, err
	}
	var ws []window
	for _, is := range islands {
		n := len(is.ids)
		sum := 0
		for k := 0; k < qty; k++ {
			sum += int(is.ranks[k])
		}
		for start := 0; start+qty <= n; start++ {
			if start > 0 {
				sum += int(is.ranks[start+qty-1]) - int(is.ranks[start-1])
			}
			score := sum
			if start == 1 {
				score += orphanPenalty
			}
			if n-(start+qty) == 1 {
				score += orphanPenalty
			}
			ws = append(ws, window{ids: is.ids[start : start+qty], score: score})
		}
	}
	sort.SliceStable(ws, func(i, j int) bool { return ws[i].score < ws[j].score }) // ties: island order (min rank)
	return ws, nil
}

// bestAvailable holds qty seats of tt for holdID (01 §3.4 step 4b). Nothing fits → SEATS_NOT_AVAILABLE_TOGETHER
// {maxTogether} while seats of the type remain, SOLD_OUT when none do.
func bestAvailable(ctx context.Context, tx pgx.Tx, showID, holdID, ttID string, qty int) ([]heldSeat, error) {
	ws, err := candidateWindows(ctx, tx, showID, ttID, qty)
	if err != nil {
		return nil, err
	}
	want := func(string) string { return ttID }
	bad := map[string]bool{}
	attempts := 0
	for _, w := range ws {
		if attempts == maxAttempts {
			break
		}
		if touches(w.ids, bad) {
			continue
		}
		attempts++
		ids := append([]string(nil), w.ids...)
		sort.Strings(ids)
		var got []heldSeat
		ok, err := savepoint(ctx, tx, "inv_best", func() (bool, error) {
			g, missing, err := takeSeats(ctx, tx, showID, holdID, ids, want)
			if err != nil {
				return false, err
			}
			for _, id := range missing {
				bad[id] = true
			}
			got = g
			return len(missing) == 0, nil
		})
		if err != nil {
			return nil, err
		}
		if ok {
			return got, nil
		}
	}
	// Nothing held: count what is left, leaving out the seats our attempts found taken or locked.
	lost := make([]string, 0, len(bad))
	for id := range bad {
		lost = append(lost, id)
	}
	var maxTogether, remaining int
	if err := tx.QueryRow(ctx, maxTogetherSQL, showID, ttID, lost).Scan(&maxTogether, &remaining); err != nil {
		return nil, err
	}
	// SOLD_OUT only when nothing is left at all: seats our attempts found locked by another tx may still come
	// back (that buyer can roll back), so with any of those the answer stays "not together".
	if remaining == 0 && len(bad) == 0 {
		return nil, soldOut()
	}
	return nil, newErr(409, "SEATS_NOT_AVAILABLE_TOGETHER", map[string]any{"maxTogether": maxTogether})
}

func touches(ids []string, bad map[string]bool) bool {
	for _, id := range ids {
		if bad[id] {
			return true
		}
	}
	return false
}
