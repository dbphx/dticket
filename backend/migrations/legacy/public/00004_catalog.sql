-- +goose Up
-- Catalog tables (spec 01 §1.2) without search_vector, media and seat columns.
-- category and venue are minimal: only what event and show reference.
CREATE TABLE category (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name       text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE venue (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name          text NOT NULL,
  province_code text NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TYPE event_status AS ENUM ('DRAFT','PUBLISHED','ON_SALE','SOLD_OUT','ENDED','CANCELLED');

CREATE TABLE event (
  id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  slug             text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'),
  title            text NOT NULL CHECK (length(title) BETWEEN 3 AND 200),
  title_en         text,
  summary          text NOT NULL DEFAULT '',
  description_html text NOT NULL DEFAULT '',
  category_id      uuid NOT NULL REFERENCES category(id),
  tags             text[] NOT NULL DEFAULT '{}',
  organizer_name   text NOT NULL,
  age_min          smallint CHECK (age_min BETWEEN 0 AND 21),
  seo_title        text,
  seo_description  text,
  status           event_status NOT NULL DEFAULT 'DRAFT',
  is_listed        boolean NOT NULL DEFAULT true,
  sale_opens_at    timestamptz,
  first_show_at    timestamptz,
  last_show_ends_at timestamptz,
  province_code    text,
  hold_ttl_seconds int NOT NULL DEFAULT 600 CHECK (hold_ttl_seconds BETWEEN 120 AND 1800),
  max_tickets_per_customer_per_show int NOT NULL DEFAULT 10 CHECK (max_tickets_per_customer_per_show BETWEEN 1 AND 100),
  published_at     timestamptz,
  cancelled_at     timestamptz,
  cancel_reason    text,
  created_at       timestamptz NOT NULL DEFAULT now(),
  updated_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX event_listing_idx ON event (status, first_show_at) WHERE is_listed;
CREATE INDEX event_category_idx ON event (category_id, first_show_at) WHERE is_listed;

CREATE TYPE show_status AS ENUM ('SCHEDULED','CANCELLED','ENDED');

CREATE TABLE show (
  id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  event_id                 uuid NOT NULL REFERENCES event(id),
  venue_id                 uuid NOT NULL REFERENCES venue(id),
  name                     text,
  starts_at                timestamptz NOT NULL,
  ends_at                  timestamptz NOT NULL CHECK (ends_at > starts_at),
  doors_open_at            timestamptz,
  status                   show_status NOT NULL DEFAULT 'SCHEDULED',
  max_tickets_per_customer int,
  rescheduled_from         timestamptz,
  ticket_type_seq          smallint NOT NULL DEFAULT 0,
  created_at               timestamptz NOT NULL DEFAULT now(),
  updated_at               timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX show_event_idx ON show (event_id, starts_at);

CREATE TYPE inventory_mode AS ENUM ('GA','SEATED');

CREATE TABLE ticket_type (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  show_id           uuid NOT NULL REFERENCES show(id),
  seq_no            smallint NOT NULL CHECK (seq_no >= 1),
  code              text NOT NULL,
  name              text NOT NULL,
  name_en           text,
  description       text NOT NULL DEFAULT '',
  price             bigint NOT NULL CHECK (price >= 0),
  color             text NOT NULL DEFAULT '#888888',
  mode              inventory_mode NOT NULL,
  capacity          int,
  held_count        int NOT NULL DEFAULT 0,
  sold_count        int NOT NULL DEFAULT 0,
  inventory_buckets smallint NOT NULL DEFAULT 1 CHECK (inventory_buckets BETWEEN 1 AND 64),
  min_per_order     smallint NOT NULL DEFAULT 1,
  max_per_order     smallint NOT NULL DEFAULT 10,
  sale_starts_at    timestamptz NOT NULL,
  sale_ends_at      timestamptz NOT NULL CHECK (sale_ends_at > sale_starts_at),
  status            text NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','PAUSED','HIDDEN')),
  sort_order        int NOT NULL DEFAULT 0,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (show_id, code),
  UNIQUE (show_id, seq_no),
  CHECK (min_per_order >= 1 AND max_per_order >= min_per_order AND max_per_order <= 50),
  CHECK ((mode = 'GA' AND capacity IS NOT NULL AND capacity >= 0) OR (mode = 'SEATED' AND capacity IS NULL)),
  CHECK (mode = 'GA' OR (held_count = 0 AND sold_count = 0)),
  CONSTRAINT ticket_type_no_oversell
    CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)
);
CREATE INDEX ticket_type_show_idx ON ticket_type (show_id, sort_order);

-- +goose Down
SELECT 1;
