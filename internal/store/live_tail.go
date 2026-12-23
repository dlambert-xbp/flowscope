package store

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ParseFlowFilter reads a FlowFilter from the query keys every flow
// endpoint takes: exporter, src_addr, dst_addr, src_port, dst_port,
// proto, input_ifindex, output_ifindex, src_as, dst_as. A number that
// does not parse is left unset, as if the key were absent; addresses
// are kept as given and validated where the filter is used (filterTerms
// in SQL, ringtail.Compile on the hot ring), which report a bad one as
// "filter.<key>: ...".
func ParseFlowFilter(q url.Values) FlowFilter {
	return FlowFilter{
		Exporter:      q.Get("exporter"),
		SrcAddr:       q.Get("src_addr"),
		DstAddr:       q.Get("dst_addr"),
		SrcPort:       uint16(parseUintOr0(q.Get("src_port"), 16)),
		DstPort:       uint16(parseUintOr0(q.Get("dst_port"), 16)),
		Proto:         uint16(parseUintOr0(q.Get("proto"), 16)),
		InputIfIndex:  uint32(parseUintOr0(q.Get("input_ifindex"), 32)),
		OutputIfIndex: uint32(parseUintOr0(q.Get("output_ifindex"), 32)),
		SrcAS:         uint32(parseUintOr0(q.Get("src_as"), 32)),
		DstAS:         uint32(parseUintOr0(q.Get("dst_as"), 32)),
	}
}

func parseUintOr0(s string, bits int) uint64 {
	if s == "" {
		return 0
	}
	n, err := strconv.ParseUint(s, 10, bits)
	if err != nil {
		return 0
	}
	return n
}

// Values is the inverse of ParseFlowFilter: the set fields as query
// keys. ParseFlowFilter(f.Values()) == f.
func (f FlowFilter) Values() url.Values {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" {
			q.Set(k, v)
		}
	}
	num := func(k string, v uint64) {
		if v != 0 {
			q.Set(k, strconv.FormatUint(v, 10))
		}
	}
	set("exporter", f.Exporter)
	set("src_addr", f.SrcAddr)
	set("dst_addr", f.DstAddr)
	num("src_port", uint64(f.SrcPort))
	num("dst_port", uint64(f.DstPort))
	num("proto", uint64(f.Proto))
	num("input_ifindex", uint64(f.InputIfIndex))
	num("output_ifindex", uint64(f.OutputIfIndex))
	num("src_as", uint64(f.SrcAS))
	num("dst_as", uint64(f.DstAS))
	return q
}

// LiveTailDirectory is what the live tail needs to know about senders
// when its rows come from ingest's hot ring rather than from
// QueryRecentFlows, which reads both in its own SQL: which senders are
// hidden (SQLHiddenExporters: their flows are left out of the tail, as
// QueryRecentFlows leaves them out) and each sender's sys_name (the
// exporter_name QueryRecentFlows joins in). Keys are addresses as
// RecentFlow.Exporter spells them (IPv4 unmapped).
type LiveTailDirectory struct {
	Hidden map[string]bool
	Names  map[string]string
}

// QueryLiveTailDirectory reads a LiveTailDirectory: the hidden set by
// the same definition QueryRecentFlows uses, and the names from the
// same inventory view (sqlLatestInventory) it joins.
func QueryLiveTailDirectory(ctx context.Context, conn driver.Conn) (LiveTailDirectory, error) {
	dir := LiveTailDirectory{Hidden: map[string]bool{}, Names: map[string]string{}}
	rows, err := conn.Query(ctx, `SELECT DISTINCT IPv6NumToString(exporter) FROM (`+SQLHiddenExporters+`)`)
	if err != nil {
		return dir, fmt.Errorf("store: live tail hidden senders: %w", err)
	}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			_ = rows.Close()
			return dir, fmt.Errorf("store: scan live tail hidden sender: %w", err)
		}
		dir.Hidden[unmap4in6(ip)] = true
	}
	err = rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return dir, fmt.Errorf("store: read live tail hidden senders: %w", err)
	}

	rows, err = conn.Query(ctx, `SELECT IPv6NumToString(exporter), sys_name FROM (`+sqlLatestInventory+`) WHERE sys_name != ''`)
	if err != nil {
		return dir, fmt.Errorf("store: live tail sender names: %w", err)
	}
	for rows.Next() {
		var ip, name string
		if err := rows.Scan(&ip, &name); err != nil {
			_ = rows.Close()
			return dir, fmt.Errorf("store: scan live tail sender name: %w", err)
		}
		dir.Names[unmap4in6(ip)] = name
	}
	err = rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return dir, fmt.Errorf("store: read live tail sender names: %w", err)
	}
	return dir, nil
}
