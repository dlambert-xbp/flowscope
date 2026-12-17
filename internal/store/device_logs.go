package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Bounds of GET /api/devices/{exporter}/logs.
const (
	DeviceLogsDefaultLimit = 200
	DeviceLogsMaxLimit     = 1000
	// DeviceLogsMaxQueryLen is the longest text filter accepted, in
	// bytes.
	DeviceLogsMaxQueryLen = 200
)

// DeviceLog is one stored syslog message, as the API returns it.
type DeviceLog struct {
	// ID names the row for paging and for the UI's list keys:
	// "<received_ms>-<seq>". It is a string because seq does not fit
	// the integers JSON readers keep exactly.
	ID string `json:"id"`
	// ReceivedAt is when ingest read the message; rows are ordered by
	// it.
	ReceivedAt time.Time `json:"received_at"`
	// DeviceTime is the device's own stamp; null when the message had
	// none or it could not be read.
	DeviceTime *time.Time `json:"device_time"`
	Facility   uint8      `json:"facility"`
	Severity   uint8      `json:"severity"`
	Hostname   string     `json:"hostname"`
	App        string     `json:"app"`
	ProcID     string     `json:"procid"`
	MsgID      string     `json:"msgid"`
	Message    string     `json:"message"`
	Truncated  bool       `json:"truncated"`
	Format     string     `json:"format"`
}

// DeviceLogCursor is a position in one device's messages: everything
// strictly older than (ReceivedMs, Seq) comes after it.
type DeviceLogCursor struct {
	ReceivedMs int64  // receive time, Unix milliseconds
	Seq        uint64 // tiebreak inside one millisecond
}

// ErrBadDeviceLogCursor is returned for a cursor that is not
// "<milliseconds>-<seq>".
var ErrBadDeviceLogCursor = errors.New("store: malformed device log cursor")

// ParseDeviceLogCursor reads the "<received_ms>-<seq>" form String
// prints. It is strict (digits only, one '-') because the value comes
// straight from a query parameter.
func ParseDeviceLogCursor(s string) (DeviceLogCursor, error) {
	ms, seq, ok := strings.Cut(s, "-")
	if !ok || !allDigits(ms) || !allDigits(seq) {
		return DeviceLogCursor{}, ErrBadDeviceLogCursor
	}
	var c DeviceLogCursor
	var err error
	if c.ReceivedMs, err = strconv.ParseInt(ms, 10, 64); err != nil {
		return DeviceLogCursor{}, ErrBadDeviceLogCursor
	}
	if c.Seq, err = strconv.ParseUint(seq, 10, 64); err != nil {
		return DeviceLogCursor{}, ErrBadDeviceLogCursor
	}
	return c, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// String prints the cursor in the form ParseDeviceLogCursor reads. It
// is also a row's ID.
func (c DeviceLogCursor) String() string {
	return strconv.FormatInt(c.ReceivedMs, 10) + "-" + strconv.FormatUint(c.Seq, 10)
}

// DeviceLogsQuery is what a caller may ask of one device's messages.
type DeviceLogsQuery struct {
	Range TimeRange
	// MaxSeverity keeps messages of this severity number or lower:
	// "this bad or worse" (3 = error, critical, alert, emergency). Nil
	// keeps every severity.
	MaxSeverity *uint8
	// Text keeps messages whose text or app contains it, whatever the
	// case. Empty keeps everything. It is a filter over this device's
	// rows in the range, not a search index.
	Text string
	// Limit is the page size; clamped to 1..DeviceLogsMaxLimit, 0
	// meaning DeviceLogsDefaultLimit.
	Limit int
	// Before, when set, returns only messages older than the cursor:
	// the NextBefore of the previous page.
	Before *DeviceLogCursor
}

// DeviceLogsPage is one page of a device's messages, newest first.
type DeviceLogsPage struct {
	Logs []DeviceLog
	// HasMore says older messages matching the query exist.
	HasMore bool
	// NextBefore is the cursor for the next (older) page; empty when
	// HasMore is false.
	NextBefore string
}

// QueryDeviceLogs returns one page of the syslog messages received
// from exporter, newest first by receive time.
//
// A hidden sender (forgotten, ignored, or pending in approval mode)
// answers ErrNotFound, as the device detail does: its logs are stored
// but it is not a device right now. An address that is not hidden and
// simply has no messages answers an empty page.
func QueryDeviceLogs(ctx context.Context, conn driver.Conn, exporter netip.Addr, q DeviceLogsQuery) (DeviceLogsPage, error) {
	// A query of its own, not a NOT IN term on the one below:
	// SQLHiddenExporters reads columns by names a host query must not
	// reuse (see sqlNotHidden), and a separate round trip also tells
	// "hidden" from "no rows".
	hidden, err := IsDeviceHidden(ctx, conn, exporter)
	if err != nil {
		return DeviceLogsPage{}, err
	}
	if hidden {
		return DeviceLogsPage{}, ErrNotFound
	}

	limit := q.Limit
	if limit <= 0 {
		limit = DeviceLogsDefaultLimit
	}
	limit = clampInt(limit, 1, DeviceLogsMaxLimit)

	// The range bounds are whole seconds (a bound time.Time is cut to
	// the second, as everywhere TimeRange is used). Only the cursor
	// needs milliseconds, and it is bound as a number for that reason.
	tsPred, tsArgs := q.Range.Predicate("received_at")
	where := []string{"exporter = ?", tsPred}
	args := append([]any{toIPv6(exporter)}, tsArgs...)
	if q.MaxSeverity != nil {
		where = append(where, "severity <= ?")
		args = append(args, *q.MaxSeverity)
	}
	if q.Text != "" {
		// position(), not LIKE: the text is matched as it is, so % and
		// _ mean themselves. It is bound as a value like every other
		// argument here.
		where = append(where, "(positionCaseInsensitiveUTF8(message, ?) > 0 OR positionCaseInsensitiveUTF8(app, ?) > 0)")
		args = append(args, q.Text, q.Text)
	}
	if q.Before != nil {
		// The first term repeats what the tuple comparison implies, in
		// a form the primary key can use to skip newer parts of the
		// device's rows.
		where = append(where,
			"received_at <= fromUnixTimestamp64Milli(toInt64(?), 'UTC')",
			"(received_at, seq) < (fromUnixTimestamp64Milli(toInt64(?), 'UTC'), toUInt64(?))")
		args = append(args, q.Before.ReceivedMs, q.Before.ReceivedMs, q.Before.Seq)
	}
	// One row more than the page, to learn whether older ones exist
	// without a second count query.
	args = append(args, uint64(limit+1))

	rows, err := conn.Query(ctx, `
SELECT toUnixTimestamp64Milli(received_at) AS a_log_ms,
       seq, received_at, device_ts, facility, severity,
       hostname, app, procid, msgid, message, truncated, format
FROM device_logs
WHERE `+strings.Join(where, "\n  AND ")+`
ORDER BY received_at DESC, seq DESC
LIMIT ?`, args...)
	if err != nil {
		return DeviceLogsPage{}, fmt.Errorf("store: query device logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// Never nil: the API answers "logs": [] for a device with none.
	page := DeviceLogsPage{Logs: make([]DeviceLog, 0, 64)}
	for rows.Next() {
		var (
			l         DeviceLog
			cur       DeviceLogCursor
			truncated uint8
		)
		if err := rows.Scan(
			&cur.ReceivedMs, &cur.Seq, &l.ReceivedAt, &l.DeviceTime, &l.Facility, &l.Severity,
			&l.Hostname, &l.App, &l.ProcID, &l.MsgID, &l.Message, &truncated, &l.Format,
		); err != nil {
			return DeviceLogsPage{}, fmt.Errorf("store: scan device log: %w", err)
		}
		if len(page.Logs) == limit {
			page.HasMore = true
			break
		}
		l.ID = cur.String()
		l.ReceivedAt = l.ReceivedAt.UTC()
		if l.DeviceTime != nil {
			t := l.DeviceTime.UTC()
			l.DeviceTime = &t
		}
		l.Truncated = truncated != 0
		page.Logs = append(page.Logs, l)
	}
	if err := rows.Err(); err != nil {
		return DeviceLogsPage{}, fmt.Errorf("store: read device logs: %w", err)
	}
	if page.HasMore {
		page.NextBefore = page.Logs[len(page.Logs)-1].ID
	}
	return page, nil
}
