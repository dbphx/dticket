package eventlog

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
)

// InsertError is a failed insert with the table it was for ("events" or "rejected").
type InsertError struct {
	Table string
	Err   error
}

func (e *InsertError) Error() string { return "insert " + e.Table + ": " + e.Err.Error() }
func (e *InsertError) Unwrap() error { return e.Err }

// AppendError is a row the client could not encode into the insert block (before anything was sent).
type AppendError struct {
	Topic     string
	Partition int32
	Offset    int64
	Err       error
}

func (e *AppendError) Error() string {
	return fmt.Sprintf("append %s/%d@%d: %v", e.Topic, e.Partition, e.Offset, e.Err)
}
func (e *AppendError) Unwrap() error { return e.Err }

// rowCodes is the ALLOW-list of ClickHouse exception codes that are about the content of a row: the store
// read the block and refused a value in it. Only these (and the client's own encoding errors) may start a
// search for the refused row and, after proof, move a row to rejected. Every other error is an outage and
// is retried with back-off, for ever, without rejecting or committing anything: TOO_MANY_PARTS (252),
// MEMORY_LIMIT_EXCEEDED (241), TOO_MANY_SIMULTANEOUS_QUERIES (202), TIMEOUT_EXCEEDED (159), TOO_SLOW (160),
// SOCKET_TIMEOUT (209), NETWORK_ERROR (210), NOT_ENOUGH_SPACE (243), UNKNOWN_TABLE (60), UNKNOWN_DATABASE (81),
// READONLY (164), any code not listed here, any network, deadline or context error.
//
//	  6 CANNOT_PARSE_TEXT                      26 CANNOT_PARSE_QUOTED_STRING
//	 27 CANNOT_PARSE_INPUT_ASSERTION_FAILED    38 CANNOT_PARSE_DATE
//	 41 CANNOT_PARSE_DATETIME                  53 TYPE_MISMATCH
//	 69 ARGUMENT_OUT_OF_BOUND                  70 CANNOT_CONVERT_TYPE
//	 72 CANNOT_PARSE_NUMBER                   117 INCORRECT_DATA
//	131 TOO_LARGE_STRING_SIZE                 321 VALUE_IS_OUT_OF_RANGE_OF_DATA_TYPE
//	349 CANNOT_INSERT_NULL_IN_ORDINARY_COLUMN 407 DECIMAL_OVERFLOW
//	469 VIOLATED_CONSTRAINT
//
// (numbers as in ClickHouse's ErrorCodes.cpp; ch-go's proto/error_codes.go lists the same.) They are the
// parse, type and value-range classes: an insert that fails with one of them fails again with the same rows
// and succeeds without them. A row is still rejected only after the proof in member.isolate.
var rowCodes = map[int32]bool{6: true, 26: true, 27: true, 38: true, 41: true, 53: true, 69: true, 70: true, 72: true, 117: true,
	131: true, 321: true, 349: true, 407: true, 469: true}

// rowLevel reports whether err says the store (or the client's encoder) refused the content of a row, with
// the table of the insert and a short code for it ("ch-53", "append", "convert", "column").
func rowLevel(err error) (table, code string, ok bool) {
	table = "events"
	var ie *InsertError
	if errors.As(err, &ie) {
		table = ie.Table
	}
	var ne net.Error
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) ||
		errors.Is(err, clickhouse.ErrBatchAlreadySent) || errors.Is(err, clickhouse.ErrAcquireConnTimeout) {
		return table, "", false
	}
	var ex *clickhouse.Exception
	if errors.As(err, &ex) {
		if rowCodes[ex.Code] {
			return table, fmt.Sprintf("ch-%d", ex.Code), true
		}
		return table, "", false
	}
	var cc *column.ColumnConverterError
	if errors.As(err, &cc) {
		return table, "convert", true
	}
	var ce *column.Error
	if errors.As(err, &ce) {
		return table, "column", true
	}
	var ae *AppendError
	if errors.As(err, &ae) {
		return table, "append", true
	}
	return table, "", false
}
