-- eventlog schema v1 (spec 2026-12-04-eventlog-clickhouse-design, "ClickHouse schema"). {db} is the database
-- name (EVENTLOG_CLICKHOUSE_DATABASE, default eventlog). Every statement is idempotent; statements end with
-- ";" at the end of a line. The TTLs are not here: the service sets them from its configuration at every start
-- (EVENTLOG_TTL_SHORT_DAYS / EVENTLOG_TTL_LONG_DAYS).

-- One row per Kafka record. At-least-once delivery: a replayed record has the same sorting key (its time, type
-- and topic / partition / offset are read from the record), so ReplacingMergeTree collapses it; readers use
-- FINAL or uniqExact(topic, partition, offset).
CREATE TABLE IF NOT EXISTS {db}.events
(
    ts              DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    source          LowCardinality(String),
    service         LowCardinality(String),
    type            LowCardinality(String),
    topic           LowCardinality(String),
    `partition`     Int32,
    `offset`        Int64 CODEC(Delta, ZSTD(1)),
    request_id      String CODEC(ZSTD(1)),
    order_id        String CODEC(ZSTD(1)),
    order_code      String CODEC(ZSTD(1)),
    customer_id     String CODEC(ZSTD(1)),
    attempt_id      String CODEC(ZSTD(1)),
    provider        LowCardinality(String),
    provider_txn_id String CODEC(ZSTD(1)),
    provider_ref    String CODEC(ZSTD(1)),
    admission_jti   String CODEC(ZSTD(1)),
    queue_id        String CODEC(ZSTD(1)),
    event_id        String CODEC(ZSTD(1)),
    show_id         String CODEC(ZSTD(1)),
    seat_id         String CODEC(ZSTD(1)),
    ticket_id       String CODEC(ZSTD(1)),
    ip              String CODEC(ZSTD(1)),
    device_hash     String CODEC(ZSTD(1)),
    status          LowCardinality(String),
    error_code      LowCardinality(String),
    duration_ms     UInt32,
    payload         String CODEC(ZSTD(3)),
    INDEX ix_order_id        order_id        TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_order_code      order_code      TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_customer_id     customer_id     TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_provider_txn_id provider_txn_id TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_provider_ref    provider_ref    TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_request_id      request_id      TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_admission_jti   admission_jti   TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_device_hash     device_hash     TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_ip              ip              TYPE bloom_filter(0.01) GRANULARITY 1,
    INDEX ix_seat_id         seat_id         TYPE bloom_filter(0.01) GRANULARITY 1
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (toDate(ts), source, type, ts, topic, `partition`, `offset`);

-- A record that could not be decoded, with the reason; the consumer moves on.
CREATE TABLE IF NOT EXISTS {db}.rejected
(
    ts          DateTime64(3, 'UTC'),
    topic       LowCardinality(String),
    `partition` Int32,
    `offset`    Int64,
    key         String,
    type        String,
    reason      String,
    payload     String CODEC(ZSTD(3))
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (topic, `partition`, `offset`);
