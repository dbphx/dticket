-- Dev seed data: run by `cmd/migrate -seed`, never by migrations.Up. Idempotent (fixed UUIDs, ON CONFLICT DO NOTHING).
INSERT INTO category (id, name) VALUES
  ('01900000-0000-7000-8000-000000000001', 'Âm nhạc')
ON CONFLICT DO NOTHING;

INSERT INTO venue (id, name, province_code) VALUES
  ('01900000-0000-7000-8000-000000000002', 'Nhà thi đấu Phú Thọ', '79'),
  -- seated venue: its seat map and event come from `pnpm dev:seed-seated` (tools/dev/seatmaps/nha-hat-hoa-binh.json)
  ('01900000-0000-7000-8000-000000000003', 'Nhà hát Hoà Bình', '79'),
  -- zone venue: its zone map and event come from `pnpm dev:seed-seated` (tools/dev/seatmaps/nha-hat-ben-thanh-zones.json)
  ('01900000-0000-7000-8000-000000000004', 'Nhà hát Bến Thành', '79')
ON CONFLICT DO NOTHING;

-- Covers (01 §1.3: a published event has one): placeholders in infra/s3/seed, uploaded to the dev media bucket by
-- the s3-init service (infra/s3/init.sh) under the same keys, as media.process would have stored them.
INSERT INTO media_asset (id, s3_key, mime, bytes, width, height, variants, status, created_by)
SELECT m.id::uuid, 'media/2026/01/' || m.id || '.jpg', 'image/jpeg', 16000, 960, 540,
       jsonb_build_object('orig', 'media/2026/01/' || m.id || '.jpg', 'w480', 'media/2026/01/' || m.id || '_w480.jpg',
                          'w960', 'media/2026/01/' || m.id || '_w960.jpg'),
       'READY', '00000000-0000-4000-8000-0000000000a1'
FROM (VALUES ('01900000-0000-7000-8000-000000000031'), ('01900000-0000-7000-8000-000000000032'),
             ('01900000-0000-7000-8000-000000000033')) AS m(id)
ON CONFLICT DO NOTHING;

INSERT INTO event (id, slug, title, summary, category_id, organizer_name, status, sale_opens_at, first_show_at, last_show_ends_at, province_code, published_at) VALUES
  ('01900000-0000-7000-8000-000000000011', 'dem-nhac-mua-ha', 'Đêm nhạc Mùa Hạ', 'Đêm nhạc ngoài trời.',
   '01900000-0000-7000-8000-000000000001', 'Dticket Live', 'ON_SALE',
   now() - interval '1 day', now() + interval '30 days', now() + interval '31 days' + interval '3 hours', '79', now() - interval '7 days'),
  ('01900000-0000-7000-8000-000000000012', 'lien-hoan-am-nhac-thanh-pho', 'Liên hoan âm nhạc Thành phố', 'Liên hoan hai đêm.',
   '01900000-0000-7000-8000-000000000001', 'Dticket Live', 'ON_SALE',
   now() - interval '2 days', now() + interval '45 days', now() + interval '45 days' + interval '3 hours', '79', now() - interval '10 days'),
  ('01900000-0000-7000-8000-000000000013', 'dai-nhac-hoi-cuoi-nam', 'Đại nhạc hội cuối năm', 'Sắp mở bán.',
   '01900000-0000-7000-8000-000000000001', 'Dticket Live', 'PUBLISHED',
   now() + interval '7 days', now() + interval '90 days', now() + interval '90 days' + interval '4 hours', '79', now() - interval '1 day')
ON CONFLICT DO NOTHING;

UPDATE event e SET cover_media_id = c.media_id::uuid
FROM (VALUES ('01900000-0000-7000-8000-000000000011', '01900000-0000-7000-8000-000000000031'),
             ('01900000-0000-7000-8000-000000000012', '01900000-0000-7000-8000-000000000032'),
             ('01900000-0000-7000-8000-000000000013', '01900000-0000-7000-8000-000000000033')) AS c(event_id, media_id)
WHERE e.id = c.event_id::uuid AND e.cover_media_id IS NULL;

INSERT INTO show (id, event_id, venue_id, name, starts_at, ends_at, ticket_type_seq) VALUES
  ('01900000-0000-7000-8000-000000000021', '01900000-0000-7000-8000-000000000011', '01900000-0000-7000-8000-000000000002', NULL,
   now() + interval '30 days', now() + interval '30 days' + interval '3 hours', 2),
  ('01900000-0000-7000-8000-000000000022', '01900000-0000-7000-8000-000000000012', '01900000-0000-7000-8000-000000000002', 'Đêm 1',
   now() + interval '45 days', now() + interval '45 days' + interval '3 hours', 2),
  ('01900000-0000-7000-8000-000000000023', '01900000-0000-7000-8000-000000000012', '01900000-0000-7000-8000-000000000002', 'Đêm 2',
   now() + interval '46 days', now() + interval '46 days' + interval '3 hours', 2),
  ('01900000-0000-7000-8000-000000000024', '01900000-0000-7000-8000-000000000013', '01900000-0000-7000-8000-000000000002', NULL,
   now() + interval '90 days', now() + interval '90 days' + interval '4 hours', 2)
ON CONFLICT DO NOTHING;

INSERT INTO commerce.ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, color, sale_starts_at, sale_ends_at, sort_order)
SELECT t.id::uuid, s.id::uuid, t.seq_no, t.code, t.name, t.price, 'GA', t.capacity, t.color,
       now() - interval '1 day', now() + interval '120 days', t.seq_no
FROM (VALUES
  ('01900000-0000-7000-8000-000000000021'),
  ('01900000-0000-7000-8000-000000000022'),
  ('01900000-0000-7000-8000-000000000023'),
  ('01900000-0000-7000-8000-000000000024')
) AS s(id)
CROSS JOIN LATERAL (VALUES
  (1, 'GA', 'Vé thường', 500000::bigint, 1000, '#4f46e5'),
  (2, 'VIP', 'Vé VIP', 1500000::bigint, 200, '#d97706')
) AS t0(seq_no, code, name, price, capacity, color)
CROSS JOIN LATERAL (SELECT
  ('01900000-0000-7000-8000-0000000001' || lpad((right(s.id, 2)::int - 20)::text, 1, '0') || t0.seq_no::text) AS id,
  t0.seq_no, t0.code, t0.name, t0.price, t0.capacity, t0.color) AS t
ON CONFLICT DO NOTHING;

-- catalog's definitions of the same ticket types (catalog.ticket_type, plan services-split Tasks 11–12): the
-- catalog reads names and prices there, the inventory row above (commerce.ticket_type) keeps the counters.
INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, description, price, mode, zone_code, status,
    sale_starts_at, sale_ends_at, sort_order, min_per_order, max_per_order, initial_capacity, inventory_buckets)
SELECT id, show_id, seq_no, code, name, description, price, mode::text::catalog.inventory_mode, zone_code, status, sale_starts_at,
       sale_ends_at, sort_order, min_per_order, max_per_order, capacity, inventory_buckets
FROM commerce.ticket_type
WHERE show_id IN ('01900000-0000-7000-8000-000000000021', '01900000-0000-7000-8000-000000000022',
                  '01900000-0000-7000-8000-000000000023', '01900000-0000-7000-8000-000000000024')
ON CONFLICT DO NOTHING;

-- Payment method MOCK (02 §1.5): the dev gateway, refused by the api outside development / test. VNPAY / MOMO
-- rows come with migration 00005.
INSERT INTO payment_method_config (method, provider, enabled, fee_bps, fee_fixed, label, sort_order) VALUES
  ('MOCK', 'MOCK', true, 0, 0, 'Thanh toán thử (dev)', 0)
ON CONFLICT DO NOTHING;
