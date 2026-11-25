package catalogadmin

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Slugs (01 §1.5). A slug names one event across event.slug ∪ event_slug_history.old_slug: the current slug of
// an event, or an old one that answers 301 to it. Each table has its own unique index; the rule across both is
// kept by taking pg_advisory_xact_lock(hashtext('slug:'||s)) for every slug a transaction writes (the new slug,
// and on a rename the old one moved to the history), in ascending order of the lock key, before checking the other table, and
// holding it to commit. Without the lock a writer's check and its UPDATE are two statements: between them
// another event could take the slug and leave it to its history (two commits), and the UPDATE would then pass
// the unique index. With it, writers of one slug serialise and the later one's check (READ COMMITTED: each
// statement reads the latest commit) sees the earlier one's rows and answers 409 SLUG_TAKEN. A hash collision
// only serialises two unrelated slugs. Lock order: the event row (lockEvent) first, then the slug locks.

func lockSlugs(ctx context.Context, t pgx.Tx, slugs ...string) error {
	// the lock keys, distinct, in ascending order: two transactions sharing two keys take them in the same order
	// whatever their slugs (sorting the strings would not do: hashtext order differs from string order)
	rows, err := t.Query(ctx, `SELECT DISTINCT hashtext('slug:' || s) AS k FROM unnest($1::text[]) s ORDER BY k`, slugs)
	if err != nil {
		return err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := t.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int)`, k); err != nil {
			return err
		}
	}
	return nil
}

// slugTaken: another event has slug as its current slug or in its history.
func slugTaken(ctx context.Context, t pgx.Tx, eventID, slug string) (bool, error) {
	var taken bool
	err := t.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM event WHERE slug = $1 AND id <> $2)
      OR EXISTS (SELECT 1 FROM event_slug_history WHERE old_slug = $1 AND event_id <> $2)`, slug, eventID).Scan(&taken)
	return taken, err
}

func errSlugTaken(slug string) *apiErr {
	return fail(409, "SLUG_TAKEN", "This slug is already used.", map[string]any{"slug": slug})
}

// claimSlug locks a new event's slug and checks it is free.
func claimSlug(ctx context.Context, t pgx.Tx, eventID, slug string) error {
	if err := lockSlugs(ctx, t, slug); err != nil {
		return err
	}
	taken, err := slugTaken(ctx, t, eventID, slug)
	if err != nil {
		return err
	}
	if taken {
		return errSlugTaken(slug)
	}
	return nil
}

// renameSlug prepares event id's move from current to next (the caller updates event.slug): next must be free,
// a former slug of this event that comes back leaves the history, and once published the slug being left
// enters it (a draft has no public URL to keep).
func renameSlug(ctx context.Context, t pgx.Tx, id, status, current, next string) error {
	if err := lockSlugs(ctx, t, current, next); err != nil {
		return err
	}
	taken, err := slugTaken(ctx, t, id, next)
	if err != nil {
		return err
	}
	if taken {
		return errSlugTaken(next)
	}
	if _, err := t.Exec(ctx, `DELETE FROM event_slug_history WHERE old_slug = $1 AND event_id = $2`, next, id); err != nil {
		return err
	}
	if status == "DRAFT" {
		return nil
	}
	_, err = t.Exec(ctx, `INSERT INTO event_slug_history (old_slug, event_id) VALUES ($1, $2)`, current, id)
	if isUniqueOn(err, "") {
		return errSlugTaken(current)
	}
	return err
}
