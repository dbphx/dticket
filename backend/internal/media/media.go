// Package media is the cover image flow (01 §1.6): presigned PUT straight to the object store, then the
// media.process job checks and re-encodes the upload into immutable keys served by the CDN.
//
//	POST /v1/admin/media/presign {mime, bytes} → media_asset PENDING + presigned PUT to uploads/{id} in the
//	     upload bucket (S3_UPLOAD_BUCKET, private; 5 min, Content-Type and Content-Length signed)
//	browser PUT → upload bucket uploads/{id}
//	POST /v1/admin/media/{id}/complete → job media.process (dedupe "media:"+id) → 202
//	media.process: stat (size must be the presigned one), download, sniff, decode, re-encode orig +
//	     w480/w960/w1600 to media/{yyyy}/{mm}/… in the media bucket (S3_BUCKET, read by the CDN), READY (or FAILED
//	     with MEDIA_INVALID | MEDIA_TOO_LARGE | MEDIA_TYPE), the raw upload deleted
//	media.abandoned (hourly): PENDING > 24 h → FAILED MEDIA_ABANDONED, raw upload deleted (no store lifecycle rule needed)
//
// The HTTP routes are catalogadmin's (staff auth, JSON); this package is the service behind them, the job,
// and the public URL of a variant set (MEDIA_PUBLIC_BASE_URL: the nginx CDN in dev, CloudFront in production).
package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
)

// Queue is the job queue of the processing step.
const Queue = "media.process"

// PresignTTL is how long a presigned PUT is valid.
const PresignTTL = 5 * time.Minute

// CacheControl of every stored media key: keys are never reused (new content = new id).
const CacheControl = "public, max-age=31536000, immutable"

// Mimes accepted for upload.
var Mimes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// Error is a refusal the HTTP layer renders as is.
type Error struct {
	Status  int
	Code    string
	Msg     string
	Details map[string]any
}

func (e *Error) Error() string { return e.Code }

var (
	ErrNotFound    = &Error{Status: 404, Code: "MEDIA_NOT_FOUND", Msg: "Media not found."}
	ErrNotUploaded = &Error{Status: 409, Code: "MEDIA_NOT_UPLOADED", Msg: "Upload the file to the presigned URL first."}
)

// Service is the media flow on a Postgres pool and a Store.
type Service struct {
	pool  *pgxpool.Pool
	store Store
	base  string // MEDIA_PUBLIC_BASE_URL
	log   *slog.Logger
	now   func() time.Time

	readStatus func(ctx context.Context, id string) (string, error) // test hook, nil in production
}

func NewService(pool *pgxpool.Pool, store Store, publicBaseURL string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, store: store, base: trimSlash(publicBaseURL), log: log, now: time.Now}
}

// BaseURL is MEDIA_PUBLIC_BASE_URL (no trailing slash).
func (s *Service) BaseURL() string { return s.base }

// Register adds the media.process handler and the hourly sweep of abandoned uploads. Batch 1, one image at a
// time per instance. Worst-case memory of one run (inputs are ≤ 40 MP and ≤ 8000 px a side):
//   - original stage: a JPEG decodes to YCbCr (≤ 120 MB at 4:4:4); an EXIF rotation adds one RGBA (≤ 160 MB)
//     while the decoded image is still referenced: ≤ 280 MB. A PNG / WebP decodes to (N)RGBA (≤ 160 MB); a
//     transparent one flattened for its JPEG original adds one RGBA: ≤ 320 MB.
//   - variant stage: the source (≤ 160 MB until the first halving releases it) + the variant being made
//     (≤ 1600×8000 RGBA, 51 MB) + the Catmull-Rom scratch, capped at scratchBudget (128 MiB; above it the step
//     uses ApproxBiLinear, no scratch): ≤ 340 MB.
//
// So ≈ 340 MB peak (plus the ≤ 10 MB upload and the encoded outputs); plan ~400 MB per api task for it.
func (s *Service) Register(r *jobs.Runner) {
	r.Handle(Queue, s.Process, 2*time.Minute, 1)
	r.Every("media.abandoned", time.Hour, func(ctx context.Context) error {
		if _, err := s.ExpireAbandoned(ctx); err != nil {
			return err
		}
		_, err := s.SweepRaw(ctx) // raw uploads of settled rows whose delete failed earlier
		return err
	})
}

// AbandonedAfter: a PENDING asset older than this was never uploaded or completed (the presigned URL lasts 5
// minutes).
const AbandonedAfter = 24 * time.Hour

// CodeAbandoned is media_asset.error of an upload that never finished.
const CodeAbandoned = "MEDIA_ABANDONED"

// ExpireAbandoned marks PENDING assets older than AbandonedAfter FAILED (MEDIA_ABANDONED) and deletes their raw
// uploads (best effort, logged: the store needs no lifecycle rule); idempotent. A raw upload whose delete failed
// is retried by SweepRaw (same hourly task) for RawSweepWindow; the log line names it.
func (s *Service) ExpireAbandoned(ctx context.Context) (int64, error) {
	rows, err := s.pool.Query(ctx, `UPDATE media_asset SET status = 'FAILED', error = $1, updated_at = now()
      WHERE status = 'PENDING' AND created_at < now() - $2::interval RETURNING id::text`, CodeAbandoned,
		fmt.Sprintf("%d seconds", int(AbandonedAfter.Seconds())))
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := s.store.DeleteUpload(ctx, UploadKey(id)); err != nil {
			s.log.Warn("media.abandoned: raw upload not deleted", "id", id, "key", UploadKey(id), "err", err)
		}
	}
	return int64(len(ids)), nil
}

// PresignResult is the answer of POST /v1/admin/media/presign.
type PresignResult struct {
	ID        string            `json:"id"`
	UploadURL string            `json:"uploadUrl"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

// UploadKey is where the browser PUTs the file, in the upload bucket (deleted by media.process, or by
// media.abandoned when it never completes).
func UploadKey(id string) string { return "uploads/" + id }

// keys of one asset: media/{yyyy}/{mm}/{id}.{ext} and media/{yyyy}/{mm}/{id}_w{N}.jpg
func origKey(id string, at time.Time, ext string) string {
	return fmt.Sprintf("media/%04d/%02d/%s.%s", at.UTC().Year(), int(at.UTC().Month()), id, ext)
}

func variantKey(orig string, w int) string {
	return strings.TrimSuffix(orig, orig[strings.LastIndexByte(orig, '.'):]) + fmt.Sprintf("_w%d.jpg", w)
}

// Presign checks the declared file (jpeg / png / webp, ≤ 10 MB), creates the PENDING row and signs the PUT.
func (s *Service) Presign(ctx context.Context, staff, mime string, size int64) (PresignResult, error) {
	if !Mimes[mime] {
		return PresignResult{}, &Error{Status: 415, Code: CodeType, Msg: "Only JPEG, PNG or WebP images.",
			Details: map[string]any{"allowed": []string{"image/jpeg", "image/png", "image/webp"}}}
	}
	if size > MaxBytes {
		return PresignResult{}, &Error{Status: 413, Code: CodeTooLarge, Msg: "Images are at most 10 MB.",
			Details: map[string]any{"maxBytes": MaxBytes}}
	}
	if size < 1 {
		return PresignResult{}, &Error{Status: 400, Code: "VALIDATION_FAILED", Msg: "Invalid request.",
			Details: map[string]any{"issues": []string{"bytes: must be 1.." + fmt.Sprint(MaxBytes)}}}
	}
	id := uuid.Must(uuid.NewV7()).String()
	now := s.now()
	u, headers, err := s.store.PresignUpload(ctx, UploadKey(id), mime, size, PresignTTL)
	if err != nil {
		return PresignResult{}, fmt.Errorf("presign: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO media_asset (id, s3_key, mime, bytes, created_by, created_at)
      VALUES ($1, $2, $3, $4, $5, $6)`, id, origKey(id, now, Ext(mime)), mime, size, staff, now); err != nil {
		return PresignResult{}, err
	}
	return PresignResult{ID: id, UploadURL: u, Headers: headers, ExpiresAt: now.Add(PresignTTL).UTC()}, nil
}

// Complete queues the processing of an uploaded file; a repeat is a no-op (job dedupe key "media:"+id).
func (s *Service) Complete(ctx context.Context, id string) (string, error) {
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status FROM media_asset WHERE id = $1`, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil || status != "PENDING" {
		return status, err
	}
	if _, err := s.store.StatUpload(ctx, UploadKey(id)); errors.Is(err, ErrNoObject) {
		return "", ErrNotUploaded
	} else if err != nil {
		return "", fmt.Errorf("stat upload: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := jobs.Enqueue(ctx, tx, Queue, "media:"+id, map[string]string{"id": id}, s.now()); err != nil {
		return "", err
	}
	return "PENDING", tx.Commit(ctx)
}

// View is GET /v1/admin/media/{id}.
type View struct {
	ID       string            `json:"id"`
	Status   string            `json:"status"`
	Mime     string            `json:"mime"`
	Width    *int              `json:"width,omitempty"`
	Height   *int              `json:"height,omitempty"`
	URL      *string           `json:"url,omitempty"`
	Srcset   *string           `json:"srcset,omitempty"`
	Variants map[string]string `json:"variants,omitempty"` // name → public URL
	Error    *string           `json:"error,omitempty"`
}

func (s *Service) Get(ctx context.Context, id string) (View, error) {
	v := View{ID: id}
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT status, mime, width, height, variants, error FROM media_asset WHERE id = $1`, id).
		Scan(&v.Status, &v.Mime, &v.Width, &v.Height, &raw, &v.Error)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	if err != nil {
		return v, err
	}
	if v.Status == "READY" {
		keys := ParseVariants(raw)
		v.URL, v.Srcset = URLs(s.base, keys)
		v.Variants = map[string]string{}
		for k, key := range keys {
			v.Variants[k] = s.base + "/" + key
		}
	}
	return v, nil
}

// ParseVariants reads media_asset.variants (name → key); nil / invalid → empty.
func ParseVariants(raw []byte) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal(raw, &m)
	return m
}

// URLs is the public cover of a variant set: url = base/w960 (else orig), srcset "base/w480 480w, …" over the
// variants that exist. Both nil without a base URL or variants.
func URLs(base string, variants map[string]string) (url, srcset *string) {
	base = trimSlash(base)
	if base == "" || len(variants) == 0 {
		return nil, nil
	}
	main := variants["w960"]
	if main == "" {
		main = variants["orig"]
	}
	if main != "" {
		u := base + "/" + main
		url = &u
	}
	var parts []string
	for _, w := range variantWidths {
		if k := variants[fmt.Sprintf("w%d", w)]; k != "" {
			parts = append(parts, fmt.Sprintf("%s/%s %dw", base, k, w))
		}
	}
	if len(parts) > 0 {
		s := strings.Join(parts, ", ")
		srcset = &s
	}
	return url, srcset
}

// ThumbURL is the smallest variant (lists, admin thumbnails); nil without one.
func ThumbURL(base string, variants map[string]string) *string {
	base = trimSlash(base)
	for _, k := range []string{"w480", "w960", "orig"} {
		if v := variants[k]; v != "" && base != "" {
			u := base + "/" + v
			return &u
		}
	}
	return nil
}

// Process is the media.process job: idempotent on status (only a PENDING asset is worked on; READY / FAILED
// are final) and safe to run twice at once (same input → same keys and bytes; the status flip is guarded).
// A refused file ends FAILED with a code (no retry); store / database trouble is returned (retried).
func (s *Service) Process(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || uuid.Validate(p.ID) != nil {
		s.log.Error("media.process: bad payload", "payload", string(payload))
		return nil
	}
	var status, mime, key string
	var signed int64
	err := s.pool.QueryRow(ctx, `SELECT status, mime, s3_key, bytes FROM media_asset WHERE id = $1`, p.ID).
		Scan(&status, &mime, &key, &signed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "PENDING" {
		return nil
	}
	up := UploadKey(p.ID)
	out, code, err := s.fetchAndProcess(ctx, up, mime, signed)
	if err != nil {
		if done, serr := s.finished(ctx, p.ID); serr == nil && done {
			return nil // a concurrent run finished it (and deleted the upload)
		}
		return err
	}
	if code != "" {
		if _, err := s.pool.Exec(ctx, `UPDATE media_asset SET status = 'FAILED', error = $2, updated_at = now()
        WHERE id = $1 AND status = 'PENDING'`, p.ID, code); err != nil {
			return err
		}
		s.log.Info("media refused", "id", p.ID, "code", code)
		return s.store.DeleteUpload(ctx, up)
	}
	// The sweep of abandoned uploads may have failed the row while this run was decoding: write nothing then.
	if done, serr := s.finished(ctx, p.ID); serr != nil {
		return serr
	} else if done {
		return nil
	}
	variants := map[string]string{"orig": key}
	ct := "image/jpeg"
	if out.ext == "png" {
		ct = "image/png"
	}
	if err := s.store.PutMedia(ctx, key, out.orig, ct, CacheControl); err != nil {
		return fmt.Errorf("put %s: %w", key, err)
	}
	for w, b := range out.variants {
		vk := variantKey(key, w)
		if err := s.store.PutMedia(ctx, vk, b, "image/jpeg", CacheControl); err != nil {
			return fmt.Errorf("put %s: %w", vk, err)
		}
		variants[fmt.Sprintf("w%d", w)] = vk
	}
	vj, _ := json.Marshal(variants)
	tag, err := s.pool.Exec(ctx, `UPDATE media_asset SET status = 'READY', variants = $2, width = $3, height = $4, error = NULL,
        updated_at = now() WHERE id = $1 AND status = 'PENDING'`, p.ID, string(vj), out.width, out.height)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Lost the race: another run finished it (same keys, same bytes: keep them) or the sweep failed it
		// meanwhile (the variants just written belong to nobody: delete them, best effort).
		st, serr := s.statusOf(ctx, p.ID)
		if serr != nil {
			return serr // unknown state: never delete what might be a live asset's variants; the job retries
		}
		if st != "FAILED" {
			return nil // READY: another run finished it with the same keys, keep them
		}
		s.log.Warn("media.process: asset no longer PENDING, removing the variants just written", "id", p.ID)
		for _, k := range variants {
			if derr := s.store.DeleteMedia(ctx, k); derr != nil {
				s.log.Warn("media.process: variant not deleted", "id", p.ID, "key", k, "err", derr)
			}
		}
		return nil
	}
	return s.store.DeleteUpload(ctx, up)
}

// fetchAndProcess: a refusal is a code, an infrastructure failure an error. The upload must be exactly the
// presigned size: the signature binds Content-Length on S3 and SeaweedFS, and this keeps the guarantee on a
// store that would not check it.
func (s *Service) fetchAndProcess(ctx context.Context, up, mime string, signed int64) (*processed, string, error) {
	size, err := s.store.StatUpload(ctx, up)
	if errors.Is(err, ErrNoObject) {
		return nil, CodeInvalid, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("stat %s: %w", up, err)
	}
	if size > MaxBytes {
		return nil, CodeTooLarge, nil
	}
	if size != signed {
		return nil, CodeInvalid, nil
	}
	data, err := s.store.GetUpload(ctx, up, MaxBytes)
	if errors.Is(err, errTooLarge) {
		return nil, CodeTooLarge, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("get %s: %w", up, err)
	}
	if int64(len(data)) != signed { // the object changed between stat and get, or the store returned another body
		return nil, CodeInvalid, nil
	}
	out, code := processImage(data, mime)
	return out, code, nil
}

func (s *Service) statusOf(ctx context.Context, id string) (string, error) {
	if s.readStatus != nil { // tests
		return s.readStatus(ctx, id)
	}
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status FROM media_asset WHERE id = $1`, id).Scan(&status)
	return status, err
}

func (s *Service) finished(ctx context.Context, id string) (bool, error) {
	status, err := s.statusOf(ctx, id)
	return status != "PENDING", err
}

// SweepRaw deletes the raw upload of READY / FAILED assets whose delete failed earlier (best effort; a missing
// object is fine). Looks at rows settled between RawSweepMinAge and RawSweepWindow ago, so it neither races a
// job that is about to delete its own upload nor re-checks old rows forever. Returns the number of raw objects
// found and removed.
func (s *Service) SweepRaw(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM media_asset WHERE status IN ('READY', 'FAILED')
      AND updated_at < now() - $1::interval AND updated_at > now() - $2::interval ORDER BY updated_at DESC LIMIT 500`,
		fmt.Sprintf("%d seconds", int(RawSweepMinAge.Seconds())), fmt.Sprintf("%d seconds", int(RawSweepWindow.Seconds())))
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if _, err := s.store.StatUpload(ctx, UploadKey(id)); err != nil {
			if !errors.Is(err, ErrNoObject) {
				s.log.Warn("media.abandoned: stat raw upload", "id", id, "err", err)
			}
			continue
		}
		if err := s.store.DeleteUpload(ctx, UploadKey(id)); err != nil {
			s.log.Warn("media.abandoned: raw upload not deleted", "id", id, "key", UploadKey(id), "err", err)
			continue
		}
		n++
	}
	return n, nil
}

// RawSweepMinAge / RawSweepWindow bound the rows SweepRaw looks at (settled between the two ago).
const (
	RawSweepMinAge = 10 * time.Minute
	RawSweepWindow = 7 * 24 * time.Hour
)
