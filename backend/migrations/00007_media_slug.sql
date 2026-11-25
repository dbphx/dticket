-- +goose Up
-- Event media and slug history (01 §1.2, §1.5, §1.6; Task 10 GO-API-29).

-- Uploaded images (01 §1.6). A row is created PENDING by POST /v1/admin/media/presign (the browser then PUTs the
-- file to uploads/{id} in the object store); the media.process job re-encodes it to s3_key plus the width
-- variants and marks it READY, or FAILED with an error code (MEDIA_ABANDONED: never completed within 24 h). Keys are never reused: new content = new id.
CREATE TABLE media_asset (
  id         uuid PRIMARY KEY,
  kind       text NOT NULL DEFAULT 'IMAGE' CHECK (kind IN ('IMAGE','SVG')),
  s3_key     text NOT NULL UNIQUE,                 -- 'media/{yyyy}/{mm}/{id}.{ext}' (the re-encoded original)
  mime       text NOT NULL CHECK (mime IN ('image/jpeg','image/png','image/webp')),  -- as presigned (uploaded)
  bytes      int  NOT NULL CHECK (bytes > 0 AND bytes <= 10485760),                  -- as presigned (uploaded)
  width      int,
  height     int,
  variants   jsonb NOT NULL DEFAULT '{}',          -- {"orig":"media/…/{id}.jpg","w480":"media/…/{id}_w480.jpg",…}
  status     text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','READY','FAILED')),
  error      text CHECK (error IS NULL OR error IN ('MEDIA_INVALID','MEDIA_TOO_LARGE','MEDIA_TYPE','MEDIA_ABANDONED')),
  created_by uuid NOT NULL,                        -- staff id
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE event ADD COLUMN cover_media_id uuid REFERENCES media_asset(id);

-- Old slugs of an event (01 §1.5): GET /v1/events/{old} answers 301 to the current slug. A slug is unique across
-- event.slug ∪ event_slug_history.old_slug. Each table has its own unique index; across the two, every write of
-- a slug (create, rename: the new slug and the old one moved here) takes pg_advisory_xact_lock(hashtext('slug:'||s))
-- for each slug involved, in ascending lock-key order, then checks the other table (catalogadmin.lockSlugs).
CREATE TABLE event_slug_history (
  old_slug   text PRIMARY KEY CHECK (old_slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'),
  event_id   uuid NOT NULL REFERENCES event(id),
  changed_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX event_slug_history_event_idx ON event_slug_history (event_id);

-- +goose Down
SELECT 1;
