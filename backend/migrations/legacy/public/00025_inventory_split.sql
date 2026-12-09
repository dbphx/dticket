-- +goose NO TRANSACTION
-- +goose Up
-- Inventory split (plan services-split Task 11): catalog keeps the ticket type definitions, commerce the
-- inventory, and catalog reads what is left to sell from a projection.
--
--   * catalog_ticket_type_def: catalog's definition of a ticket type (what the backoffice edits and the public
--     catalog shows: code, name, price, mode, zone, status, sale window, order limits), backfilled from
--     ticket_type. initial_capacity / inventory_buckets are only what the inventory row starts with: catalog
--     sends them in its event-state snapshot and commerce creates its ticket_type row on first sight; after
--     that the capacity and buckets are commerce's (InventoryAdminService.SetCapacity). ticket_type stays
--     commerce's inventory row (counters, capacity, buckets) with a copy of the definition columns that
--     commerce's projection keeps current (saleproj.ApplyEventState).
--   * ticket_type_bucket.updated_at (+ index) and an index on show_seat.updated_at: the availability
--     publisher (inventory/availability, every 500 ms) finds the shows whose counters or seats changed.
--     ticket_type.updated_at has no index on purpose: the table is small, and an index on it would make every
--     GA hold's counter update a non-HOT update.
--   * show_seat.seat_id no longer references seat: show_seat is commerce's copy of the seat (labels,
--     coordinates), and catalog replaces a venue's seats without asking which shows copied them.
--   * commerce.sale_show.venue_id: which venue a show is at (the seat map import counts the committed seats
--     of a venue's shows on commerce's side, CountCommittedSeatsByVenue).
--   * catalog.availability_proj: the consumer group catalog.availability's projection of
--     dticket.commerce.availability.v1 (as_of guard); the public catalog reads "available" from it
--     (AVAILABILITY_SOURCE=projection, the default).
--
-- Deploy: stop the old api before this migration (compose does: one-shot migrate, then the api). An old api
-- would create ticket types without a definition row.
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short transaction under lock_timeout
-- 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * CREATE TABLE: new tables. The backfill reads ticket_type (ACCESS SHARE).
--   * ADD COLUMN ... DEFAULT now(): a non-volatile default, stored once in the catalog (no rewrite);
--     ACCESS EXCLUSIVE on ticket_type_bucket / sale_show for an instant.
--   * DROP CONSTRAINT show_seat_seat_id_fkey: ACCESS EXCLUSIVE on show_seat (locked explicitly first) and
--     seat for an instant.
--   * The indexes are built CONCURRENTLY (an INVALID one left by a failed run is dropped first).

CREATE TABLE IF NOT EXISTS public.catalog_ticket_type_def (
  id                uuid PRIMARY KEY,
  show_id           uuid NOT NULL REFERENCES public.show(id),
  seq_no            smallint NOT NULL CHECK (seq_no >= 1),
  code              text NOT NULL,
  name              text NOT NULL,
  description       text NOT NULL DEFAULT '',
  price             bigint NOT NULL CHECK (price >= 0),
  mode              public.inventory_mode NOT NULL,
  zone_code         text,
  status            text NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','PAUSED','HIDDEN')),
  sale_starts_at    timestamptz NOT NULL,
  sale_ends_at      timestamptz NOT NULL CHECK (sale_ends_at > sale_starts_at),
  sort_order        int NOT NULL DEFAULT 0,
  min_per_order     smallint NOT NULL DEFAULT 1,
  max_per_order     smallint NOT NULL DEFAULT 10,
  initial_capacity  int,
  inventory_buckets smallint NOT NULL DEFAULT 1 CHECK (inventory_buckets BETWEEN 1 AND 64),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT catalog_ticket_type_def_show_id_code_key UNIQUE (show_id, code),
  CONSTRAINT catalog_ticket_type_def_show_id_seq_no_key UNIQUE (show_id, seq_no),
  CHECK (min_per_order >= 1 AND max_per_order >= min_per_order AND max_per_order <= 50),
  CHECK ((mode = 'GA' AND initial_capacity IS NOT NULL AND initial_capacity >= 0) OR (mode = 'SEATED' AND initial_capacity IS NULL)),
  CHECK (zone_code IS NULL OR mode = 'GA')
);
CREATE UNIQUE INDEX IF NOT EXISTS catalog_ticket_type_def_show_zone_uq ON public.catalog_ticket_type_def (show_id, zone_code)
  WHERE zone_code IS NOT NULL;
CREATE INDEX IF NOT EXISTS catalog_ticket_type_def_show_idx ON public.catalog_ticket_type_def (show_id, sort_order);

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  INSERT INTO public.catalog_ticket_type_def (id, show_id, seq_no, code, name, description, price, mode, zone_code, status,
      sale_starts_at, sale_ends_at, sort_order, min_per_order, max_per_order, initial_capacity, inventory_buckets, created_at, updated_at)
    SELECT id, show_id, seq_no, code, name, description, price, mode, zone_code, status, sale_starts_at, sale_ends_at, sort_order,
           min_per_order, max_per_order, capacity, inventory_buckets, created_at, updated_at
      FROM public.ticket_type
  ON CONFLICT (id) DO NOTHING;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE public.ticket_type_bucket ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();
  ALTER TABLE commerce.sale_show ADD COLUMN IF NOT EXISTS venue_id uuid;
  UPDATE commerce.sale_show ss SET venue_id = s.venue_id FROM public.show s WHERE s.id = ss.id AND ss.venue_id IS NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_seat_seat_id_fkey' AND conrelid = to_regclass('public.show_seat')) THEN
    LOCK TABLE public.show_seat IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.show_seat DROP CONSTRAINT show_seat_seat_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'public' AND c.relname = 'ticket_type_bucket_updated_idx' AND NOT i.indisvalid) THEN
    DROP INDEX public.ticket_type_bucket_updated_idx;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'public' AND c.relname = 'show_seat_updated_idx' AND NOT i.indisvalid) THEN
    DROP INDEX public.show_seat_updated_idx;
  END IF;
END $$;
-- +goose StatementEnd
CREATE INDEX CONCURRENTLY IF NOT EXISTS ticket_type_bucket_updated_idx ON public.ticket_type_bucket (updated_at);
CREATE INDEX CONCURRENTLY IF NOT EXISTS show_seat_updated_idx ON public.show_seat (updated_at);

CREATE TABLE IF NOT EXISTS catalog.availability_proj (
  show_id         uuid PRIMARY KEY,
  event_id        uuid NOT NULL,
  as_of           bigint NOT NULL,
  -- {ticketTypeId: {"capacity": n, "available": n}}
  ticket_types    jsonb NOT NULL,
  seats_available int NOT NULL DEFAULT 0,
  updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS availability_proj_event ON catalog.availability_proj (event_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON catalog.availability_proj TO svc_catalog;

-- +goose Down
-- Run Down only with INVENTORY_ADMIN=inprocess and AVAILABILITY_SOURCE=tables on an api of this version, then
-- deploy the older api: the definitions written since Up exist only in catalog_ticket_type_def (ticket_type has
-- the copy the projection keeps, so the older api reads the same values there).
DROP TABLE IF EXISTS catalog.availability_proj;
DROP INDEX IF EXISTS public.show_seat_updated_idx;
DROP INDEX IF EXISTS public.ticket_type_bucket_updated_idx;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_seat_seat_id_fkey' AND conrelid = to_regclass('public.show_seat')) THEN
    ALTER TABLE public.show_seat ADD CONSTRAINT show_seat_seat_id_fkey FOREIGN KEY (seat_id) REFERENCES public.seat(id) NOT VALID;
  END IF;
  ALTER TABLE commerce.sale_show DROP COLUMN IF EXISTS venue_id;
  ALTER TABLE public.ticket_type_bucket DROP COLUMN IF EXISTS updated_at;
END $$;
-- +goose StatementEnd
DROP TABLE IF EXISTS public.catalog_ticket_type_def;
