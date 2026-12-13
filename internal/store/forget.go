package store

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// SQLForgottenExporters selects the exporters an operator has forgotten
// and that have not come back since (migration 000025). A device is
// forgotten while its newest device_forgotten row is at least as new as
// the last time anything was heard from it and as its SNMP credential
// binding. One pass over the three tables rather than joins, so the
// result does not depend on how the server fills unmatched join rows.
//
// It is the single definition of "forgotten": the Devices list, the
// SNMP scheduler and the exporter_silent rule all read it, so they
// cannot disagree about whether a device is back. Use it as
// `exporter NOT IN (` + SQLForgottenExporters + `)`.
const SQLForgottenExporters = `
SELECT exporter
FROM (
    SELECT exporter, forgotten_at AS a_forgotten, toDateTime64(0, 3, 'UTC') AS a_back
    FROM device_forgotten
    UNION ALL
    SELECT exporter, toDateTime64(0, 3, 'UTC') AS a_forgotten, last_seen AS a_back
    FROM exporter_last_seen
    UNION ALL
    SELECT exporter, toDateTime64(0, 3, 'UTC') AS a_forgotten, updated_at AS a_back
    FROM snmp_credentials
)
GROUP BY exporter
HAVING max(a_forgotten) > toDateTime64(0, 3, 'UTC') AND max(a_forgotten) >= max(a_back)`

// ForgetDevice records that an operator forgot exporter, at time at.
// It only appends a device_forgotten row; the caller removes the SNMP
// credential binding. at goes in through a batch, which keeps its
// milliseconds: a bound Exec would round it down to the second, and a
// device heard from in that same second would then not be forgotten.
func ForgetDevice(ctx context.Context, conn driver.Conn, exporter netip.Addr, at time.Time, actor string) error {
	if actor == "" {
		actor = "anonymous"
	}
	batch, err := conn.PrepareBatch(ctx, `INSERT INTO device_forgotten (exporter, forgotten_at, forgotten_by)`)
	if err != nil {
		return fmt.Errorf("store: forget device: %w", err)
	}
	if err := batch.Append(toIPv6(exporter), at.UTC(), actor); err != nil {
		_ = batch.Abort()
		return fmt.Errorf("store: forget device: %w", err)
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("store: forget device: %w", err)
	}
	return nil
}

// ExporterLastHeard is when anything was last received from exporter
// (flow records, sFlow counter samples, NetFlow v9 / IPFIX datagrams),
// per exporter_last_seen. ok is false when the table has no row for it:
// it never sent anything, or not within the table's 30-day TTL.
func ExporterLastHeard(ctx context.Context, conn driver.Conn, exporter netip.Addr) (heard time.Time, ok bool, err error) {
	var n uint64
	err = conn.QueryRow(ctx, `
SELECT max(last_seen), count()
FROM exporter_last_seen
WHERE exporter = ?`, toIPv6(exporter)).Scan(&heard, &n)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: exporter last heard: %w", err)
	}
	return heard, n > 0, nil
}

// IsDeviceForgotten reports whether exporter is currently forgotten.
func IsDeviceForgotten(ctx context.Context, conn driver.Conn, exporter netip.Addr) (bool, error) {
	var n uint64
	err := conn.QueryRow(ctx, `SELECT count() FROM (`+SQLForgottenExporters+`) WHERE exporter = ?`, toIPv6(exporter)).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("store: is device forgotten: %w", err)
	}
	return n > 0, nil
}
