-- eventlog schema v2: a UUID typed into the trace page without a kind is looked up as an order, a customer, a
-- ticket or a payment attempt in one query (GET /v1/admin/trace?id=). order_id and customer_id have their
-- bloom filter since v1; these are the other two. New parts get the index as they are written; parts written
-- before are read without it (MATERIALIZE INDEX is not run: it would rewrite them).
ALTER TABLE {db}.events ADD INDEX IF NOT EXISTS ix_ticket_id ticket_id TYPE bloom_filter(0.01) GRANULARITY 1;

ALTER TABLE {db}.events ADD INDEX IF NOT EXISTS ix_attempt_id attempt_id TYPE bloom_filter(0.01) GRANULARITY 1;
