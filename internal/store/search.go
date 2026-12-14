package store

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// Bounds of /api/search. A query shorter than SearchMinQueryLen runs
// nothing: one character matches most of a fleet and tells the operator
// nothing. Each group (devices, interfaces) returns at most the
// requested limit, itself capped at SearchMaxLimit.
const (
	SearchMinQueryLen  = 2
	SearchMaxQueryLen  = 100
	SearchDefaultLimit = 8
	SearchMaxLimit     = 25
)

// SearchDevice is one device matched by /api/search. The field names
// are those of a /api/devices row.
type SearchDevice struct {
	Exporter string `json:"exporter"`
	SysName  string `json:"sys_name"` // empty when SNMP has not walked it
	// LastHeard is the newest exporter_last_seen time over all sources;
	// absent when the device is known from SNMP only.
	LastHeard *time.Time `json:"last_heard,omitempty"`
}

// SearchInterface is one interface matched by /api/search. The field
// names are those of a /api/interfaces row.
type SearchInterface struct {
	Exporter string `json:"exporter"`
	SysName  string `json:"sys_name"`
	IfIndex  uint32 `json:"ifindex"`
	IfDescr  string `json:"if_descr"`
	IfAlias  string `json:"if_alias"`
}

// sqlSearchKnown is the CTE of exporters a search may return: those
// with SNMP inventory (the `inv` CTE, which the query must define
// first) or heard from within exporter_last_seen's TTL, less the hidden
// ones. It is the part of QueryDevices' list that does not depend on a
// time range: QueryDevices adds exporters with flow rows in its range,
// and inserting a flow row stamps exporter_last_seen, so those are
// here too unless that stamp has aged out (30 days).
const sqlSearchKnown = `
known AS (
    SELECT exporter FROM (
        SELECT exporter FROM inv
        UNION ALL
        SELECT exporter FROM exporter_last_seen
    )
    WHERE exporter NOT IN (` + SQLHiddenExporters + `)
    GROUP BY exporter
)`

// sqlSearchAddrText is the exporter address as the API prints it: an
// IPv4-mapped address in dotted form, without its ::ffff: prefix. %s is
// the exporter column.
const sqlSearchAddrText = `if(startsWith(IPv6NumToString(%[1]s), '::ffff:') AND position(IPv6NumToString(%[1]s), '.') > 0,
              substring(IPv6NumToString(%[1]s), 8),
              IPv6NumToString(%[1]s))`

// The search text reaches both queries only as bound parameters of
// positionCaseInsensitive*, which looks for it as a plain substring,
// and of an equality: %, _ and \ in it mean themselves. Aliases start
// a_s_ so none of them shadows a column the hidden-exporters subquery
// reads. A device whose whole name or address is the text comes first:
// with 10.1.1.1 typed in full, 10.1.1.10 to .19 and .100 to .199 start
// with it too, and the limit must not cut the one asked for.
var sqlSearchDevices = `
WITH
inv AS (` + sqlLatestInventory + `),
heard AS (
    SELECT exporter, max(last_seen) AS a_s_heard
    FROM exporter_last_seen
    GROUP BY exporter
),` + sqlSearchKnown + `,
named AS (
    SELECT
        k.exporter               AS a_s_exporter,
        ifNull(inv.sys_name, '') AS a_s_name,
        ` + fmt.Sprintf(sqlSearchAddrText, "k.exporter") + ` AS a_s_addr,
        ifNull(h.a_s_heard, toDateTime64(0, 3, 'UTC')) AS a_s_last_heard
    FROM known AS k
    LEFT JOIN inv        ON k.exporter = inv.exporter
    LEFT JOIN heard AS h ON k.exporter = h.exporter
)
SELECT a_s_exporter, a_s_name, a_s_last_heard
FROM named
WHERE positionCaseInsensitiveUTF8(a_s_name, ?) > 0
   OR positionCaseInsensitive(a_s_addr, ?) > 0
ORDER BY
    (lowerUTF8(a_s_name) = lowerUTF8(?) OR a_s_addr = lowerUTF8(?)) DESC,
    (positionCaseInsensitiveUTF8(a_s_name, ?) = 1 OR positionCaseInsensitive(a_s_addr, ?) = 1) DESC,
    a_s_name = '',
    a_s_name,
    a_s_exporter
LIMIT ?`

// Interfaces come from device_snmp_interfaces_latest (each interface's
// newest walked snapshot), over the 7 days every reader of that table
// uses. An interface SNMP has not named cannot be found by name. One
// whose whole name is the text (Ethernet1, not Ethernet10) comes first.
const sqlSearchInterfaces = `
WITH
inv AS (` + sqlLatestInventory + `),` + sqlSearchKnown + `,
sif AS (
    SELECT exporter, ifindex,
           argMax(if_descr, polled_at) AS a_s_descr,
           argMax(if_alias, polled_at) AS a_s_alias
    FROM device_snmp_interfaces_latest
    WHERE polled_at >= now() - INTERVAL 7 DAY
    GROUP BY exporter, ifindex
)
SELECT
    s.exporter               AS a_s_exporter,
    ifNull(inv.sys_name, '') AS a_s_name,
    s.ifindex                AS a_s_ifindex,
    s.a_s_descr,
    s.a_s_alias
FROM sif AS s
LEFT JOIN inv ON s.exporter = inv.exporter
WHERE (positionCaseInsensitiveUTF8(s.a_s_descr, ?) > 0
    OR positionCaseInsensitiveUTF8(s.a_s_alias, ?) > 0)
  AND s.exporter IN (SELECT exporter FROM known)
ORDER BY
    (lowerUTF8(s.a_s_descr) = lowerUTF8(?)) DESC,
    (positionCaseInsensitiveUTF8(s.a_s_descr, ?) = 1) DESC,
    a_s_name,
    a_s_exporter,
    a_s_ifindex
LIMIT ?`

// ClampSearchLimit returns the per-group limit for a requested one:
// the default when it is not positive, never above SearchMaxLimit.
func ClampSearchLimit(limit int) int {
	if limit <= 0 {
		return SearchDefaultLimit
	}
	if limit > SearchMaxLimit {
		return SearchMaxLimit
	}
	return limit
}

// SearchDevices returns the devices whose SNMP name contains q, or
// whose address as text contains it, ignoring case: at most limit of
// them, one that is q first, then those that start with q, then by
// name. truncated reports that more matched. The devices are those of
// the Devices list without its time range (see sqlSearchKnown); hidden
// senders are left out.
//
// The caller validates q (SearchMinQueryLen..SearchMaxQueryLen).
func SearchDevices(ctx context.Context, conn driver.Conn, q string, limit int) (out []SearchDevice, truncated bool, err error) {
	limit = ClampSearchLimit(limit)
	rows, err := conn.Query(ctx, sqlSearchDevices, q, q, q, q, q, q, uint64(limit+1))
	if err != nil {
		return nil, false, fmt.Errorf("store: search devices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out = make([]SearchDevice, 0, limit)
	for rows.Next() {
		var (
			d         SearchDevice
			exporter  netip.Addr
			lastHeard time.Time
		)
		if err := rows.Scan(&exporter, &d.SysName, &lastHeard); err != nil {
			return nil, false, fmt.Errorf("store: scan search device: %w", err)
		}
		if len(out) == limit {
			truncated = true
			continue
		}
		d.Exporter = exporter.Unmap().String()
		// The epoch: no exporter_last_seen row.
		if lastHeard.Unix() > 0 {
			d.LastHeard = &lastHeard
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: read search devices: %w", err)
	}
	return out, truncated, nil
}

// SearchInterfaces returns the interfaces whose SNMP name (ifDescr) or
// description (ifAlias) contains q, ignoring case: at most limit of
// them, names that are q first, then names that start with q, then by
// device and ifindex. truncated reports that more matched. Only
// interfaces of the devices SearchDevices can return are considered.
//
// The caller validates q (SearchMinQueryLen..SearchMaxQueryLen).
func SearchInterfaces(ctx context.Context, conn driver.Conn, q string, limit int) (out []SearchInterface, truncated bool, err error) {
	limit = ClampSearchLimit(limit)
	rows, err := conn.Query(ctx, sqlSearchInterfaces, q, q, q, q, uint64(limit+1))
	if err != nil {
		return nil, false, fmt.Errorf("store: search interfaces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out = make([]SearchInterface, 0, limit)
	for rows.Next() {
		var (
			i        SearchInterface
			exporter netip.Addr
		)
		if err := rows.Scan(&exporter, &i.SysName, &i.IfIndex, &i.IfDescr, &i.IfAlias); err != nil {
			return nil, false, fmt.Errorf("store: scan search interface: %w", err)
		}
		if len(out) == limit {
			truncated = true
			continue
		}
		i.Exporter = exporter.Unmap().String()
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: read search interfaces: %w", err)
	}
	return out, truncated, nil
}
