package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadConfigDefaults(t *testing.T) {
	c, err := loadConfig(map[string]string{"APP_ENV": "development"})
	require.NoError(t, err)
	require.Equal(t, ":4026", c.addr)
	require.Equal(t, ":9126", c.internalAddr)
	require.Equal(t, "127.0.0.1:19000", c.store.Addr)
	require.Equal(t, "eventlog", c.store.Database)
	require.Equal(t, "eventlog", c.store.Username)
	require.Equal(t, 90, c.store.TTLShortDays)
	require.Equal(t, 400, c.store.TTLLongDays)
	require.Equal(t, 20000, c.batchRows)
	require.Equal(t, 32<<20, c.batchBytes)
	require.Equal(t, time.Second, c.flush)
	require.False(t, c.staffMock)
}

func TestLoadConfigReadsAndRefuses(t *testing.T) {
	c, err := loadConfig(map[string]string{"APP_ENV": "production", "EVENTLOG_CLICKHOUSE_ADDR": "ch:9440", "EVENTLOG_CLICKHOUSE_PASSWORD": "p",
		"EVENTLOG_CLICKHOUSE_TLS": "true", "EVENTLOG_TTL_SHORT_DAYS": "30", "EVENTLOG_TTL_LONG_DAYS": "730", "EVENTLOG_BATCH_ROWS": "1000", "EVENTLOG_BATCH_BYTES": "1048576",
		"EVENTLOG_FLUSH_MS": "250", "KAFKA_BROKERS": "k:9092"})
	require.NoError(t, err)
	require.True(t, c.store.TLS)
	require.Equal(t, 30, c.store.TTLShortDays)
	require.Equal(t, 730, c.store.TTLLongDays)
	require.Equal(t, 1000, c.batchRows)
	require.Equal(t, 1<<20, c.batchBytes)
	require.Equal(t, 250*time.Millisecond, c.flush)

	for name, env := range map[string]map[string]string{
		"EVENTLOG_CLICKHOUSE_PASSWORD is required": {"APP_ENV": "production"},
		"STAFF_AUTH_MODE=mock is only accepted":    {"APP_ENV": "production", "EVENTLOG_CLICKHOUSE_PASSWORD": "p", "STAFF_AUTH_MODE": "mock"},
		"EVENTLOG_CLICKHOUSE_ADDR":                 {"APP_ENV": "development", "EVENTLOG_CLICKHOUSE_ADDR": "clickhouse"},
		"EVENTLOG_TTL_LONG_DAYS":                   {"APP_ENV": "development", "EVENTLOG_TTL_LONG_DAYS": "0"},
		"EVENTLOG_BATCH_ROWS":                      {"APP_ENV": "development", "EVENTLOG_BATCH_ROWS": "many"},
		"EVENTLOG_FLUSH_MS":                        {"APP_ENV": "development", "EVENTLOG_FLUSH_MS": "1"},
		"EVENTLOG_BATCH_BYTES":                     {"APP_ENV": "development", "EVENTLOG_BATCH_BYTES": "10"},
		"EVENTLOG_CLICKHOUSE_TLS":                  {"APP_ENV": "development", "EVENTLOG_CLICKHOUSE_TLS": "maybe"},
		"KAFKA_SASL_MECHANISM=PLAIN needs":         {"APP_ENV": "development", "KAFKA_SASL_MECHANISM": "PLAIN"},
	} {
		_, err := loadConfig(env)
		require.ErrorContains(t, err, name)
	}
	c, err = loadConfig(map[string]string{"APP_ENV": "development", "STAFF_AUTH_MODE": "mock"})
	require.NoError(t, err)
	require.True(t, c.staffMock)
}
