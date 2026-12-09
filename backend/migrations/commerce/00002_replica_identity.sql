-- +goose Up
-- Every table needs a primary key (or a replica identity) for logical replication (spec 2026-12-09-db-per-service
-- §6.2; TestEveryTableHasReplicaIdentity). commerce.hold_line and commerce.refund_item had none, only a UNIQUE
-- constraint over NOT NULL columns: that natural key becomes the primary key (same columns, same uniqueness;
-- no code names the old constraints). ADD … USING INDEX cannot adopt an index a constraint already owns, so the
-- key is added, then the UNIQUE dropped.
--
-- Lock cost: ACCESS EXCLUSIVE on both tables while the key's index builds. The chain runs this on a new, empty
-- database (before the data copy of the cutover), so it is instant there; the legacy chains are frozen and the
-- live source of the replication path gets REPLICA IDENTITY FULL from the runbook instead.
ALTER TABLE commerce.hold_line ADD CONSTRAINT hold_line_pkey PRIMARY KEY (hold_id, ticket_type_id);
ALTER TABLE commerce.hold_line DROP CONSTRAINT hold_line_hold_id_ticket_type_id_key;
ALTER TABLE commerce.refund_item ADD CONSTRAINT refund_item_pkey PRIMARY KEY (refund_id, order_item_id);
ALTER TABLE commerce.refund_item DROP CONSTRAINT refund_item_refund_id_order_item_id_key;

-- +goose Down
ALTER TABLE commerce.refund_item ADD CONSTRAINT refund_item_refund_id_order_item_id_key UNIQUE (refund_id, order_item_id);
ALTER TABLE commerce.refund_item DROP CONSTRAINT refund_item_pkey;
ALTER TABLE commerce.hold_line ADD CONSTRAINT hold_line_hold_id_ticket_type_id_key UNIQUE (hold_id, ticket_type_id);
ALTER TABLE commerce.hold_line DROP CONSTRAINT hold_line_pkey;
