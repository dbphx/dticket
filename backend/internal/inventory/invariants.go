package inventory

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Violation is one row returned by an invariant query of 01 §8.3: Invariant names the check, Ref the row.
type Violation struct {
	Invariant string
	Ref       string
}

//go:embed invariants.sql
var invariantsSQL string

// invariant is one named check of invariants.sql.
type invariant struct{ name, sql string }

// invariants are the checks of invariants.sql (01 §8.3 I1–I4, I6 and the bucket counterparts of §3.8), in file
// order. The file is shared with the e2e and the k6 analyzer: one source.
var invariants = parseInvariants(invariantsSQL)

var nameLine = regexp.MustCompile(`(?m)^-- name: (.+)$`)

// parseInvariants splits the file into its blocks: a line "-- name: X", then the SQL up to the block's ";".
func parseInvariants(src string) []invariant {
	var out []invariant
	marks := nameLine.FindAllStringSubmatchIndex(src, -1)
	for i, m := range marks {
		end := len(src)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		name := strings.TrimSpace(src[m[2]:m[3]])
		q, _, ok := strings.Cut(src[m[1]:end], ";")
		if !ok {
			panic("invariants.sql: block " + name + " has no ';'")
		}
		out = append(out, invariant{name: name, sql: strings.TrimSpace(q)})
	}
	return out
}

// CheckInvariants runs I1–I4 and I6 of 01 §8.3 and returns every offending row (empty = healthy). Run it in a
// REPEATABLE READ tx (or on a quiet database) to get one consistent snapshot across the queries.
func CheckInvariants(ctx context.Context, q pgxQuerier) ([]Violation, error) {
	var out []Violation
	for _, inv := range invariants {
		rows, err := q.Query(ctx, inv.sql)
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		for _, r := range refs {
			out = append(out, Violation{Invariant: inv.name, Ref: r})
		}
	}
	return out, nil
}
