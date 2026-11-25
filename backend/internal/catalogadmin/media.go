package catalogadmin

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/media"
)

// Cover images (01 §1.6): the routes in front of media.Service. Without S3 configuration (a production api
// started without S3_*) they answer 503 MEDIA_UNAVAILABLE; the rest of the backoffice keeps working.

var errMediaUnavailable = fail(503, "MEDIA_UNAVAILABLE", "Image upload is not configured on this server.", nil)

var errMediaNotFound = fail(404, media.ErrNotFound.Code, media.ErrNotFound.Msg, nil)

func (m *Module) presignMedia(ctx context.Context, _ *http.Request, staff string, b *in) (int, any, error) {
	if m.media == nil {
		return 0, nil, errMediaUnavailable
	}
	b.only("mime", "bytes")
	mime, _ := b.str("mime", true, false, 1, 100)
	size, _ := b.int("bytes", true, false, 1, 1<<40)
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	r, err := m.media.Presign(ctx, staff, *mime, *size)
	return 201, r, err
}

func (m *Module) completeMedia(ctx context.Context, r *http.Request, _ string, b *in) (int, any, error) {
	if m.media == nil {
		return 0, nil, errMediaUnavailable
	}
	id, err := pathID(r, errMediaNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only()
	status, err := m.media.Complete(ctx, id)
	return http.StatusAccepted, map[string]any{"id": id, "status": status}, err
}

func (m *Module) getMedia(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	if m.media == nil {
		return 0, nil, errMediaUnavailable
	}
	id, err := pathID(r, errMediaNotFound)
	if err != nil {
		return 0, nil, err
	}
	v, err := m.media.Get(ctx, id)
	return 200, v, err
}

// checkCover: the cover of an event is a READY image (locked FOR SHARE until the event row is written).
func checkCover(ctx context.Context, t pgx.Tx, id string) error {
	var status string
	err := t.QueryRow(ctx, `SELECT status FROM media_asset WHERE id = $1 FOR SHARE`, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(422, "MEDIA_NOT_FOUND", "No such image.", map[string]any{"coverMediaId": id})
	}
	if err != nil {
		return err
	}
	if status != "READY" {
		return fail(422, "MEDIA_NOT_READY", "The image is not processed (or was refused).", map[string]any{"status": status})
	}
	return nil
}
