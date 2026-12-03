-- +goose Up
-- GO-API-124 F4 (invariant W5): one waiting-room admission buys at most one live order. "PAID ends the turn"
-- (GO-API-106) was enforced only by the queue's rv:{jti}, written asynchronously from the order.paid event, so a
-- second order of the same admission could be created (and paid) in that window. Live = every status but
-- EXPIRED / CANCELLED: a PAID order stays the admission's purchase through FULFILLED / (PARTIALLY_)REFUNDED; an
-- expired or cancelled one gives the admission back (its hold budget still applies, valve 2).
--
-- This file (one transaction): the column and the marking of existing duplicates. 00007 builds the unique index
-- CONCURRENTLY (no transaction). Review round 1: the first layout of this file also built the index in this
-- transaction; a database that ran it (the dev DB) already has the index, and 00007 is then a no-op.
--
-- Existing data: a database may already hold such duplicates (the 2026-12-03 stress run left one: jti
-- 01a23b85-a4e0-72d5-b48d-b3ffcee34fe8, two PAID orders). Nothing is deleted or changed in them: the earliest
-- live order of each jti keeps the admission, every later one is marked admission_dup and left out of the
-- index (grandfathered). New orders never set admission_dup. The column has a constant default (no rewrite).
ALTER TABLE commerce.orders ADD COLUMN IF NOT EXISTS admission_dup boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN commerce.orders.admission_dup IS
  'GO-API-124: a live order created before orders_one_live_per_admission while another live order of the same admission existed (kept, out of the index)';

UPDATE commerce.orders o SET admission_dup = true
  FROM (SELECT id, row_number() OVER (PARTITION BY admission_jti ORDER BY created_at, id) AS rn
          FROM commerce.orders
         WHERE admission_jti IS NOT NULL AND status NOT IN ('EXPIRED', 'CANCELLED') AND NOT admission_dup) d
 WHERE o.id = d.id AND d.rn > 1;

-- +goose Down
DROP INDEX IF EXISTS commerce.orders_one_live_per_admission;
ALTER TABLE commerce.orders DROP COLUMN IF EXISTS admission_dup;
