-- Dev seed data of database commerce (search_path commerce): run by `cmd/migrate -seed`, never by a migration.
-- Idempotent (fixed ids, ON CONFLICT DO NOTHING).

-- The inventory rows (counters, colour) of the ticket types whose definitions are in seed/catalog.sql: the same
-- ids, sale windows and capacities; keep the two VALUES lists equal. The shows and events reach commerce's sale
-- projection through the event-state backfill (cmd/migrate -backfill-event-state).
INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, color, sale_starts_at, sale_ends_at, sort_order)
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

-- Payment method MOCK (02 §1.5): the dev gateway, refused by the api outside development / test. VNPAY / MOMO
-- rows come with the migrations.
INSERT INTO payment_method_config (method, provider, enabled, fee_bps, fee_fixed, label, sort_order) VALUES
  ('MOCK', 'MOCK', true, 0, 0, 'Thanh toán thử (dev)', 0)
ON CONFLICT DO NOTHING;
