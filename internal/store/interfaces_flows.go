package store

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// The flow-record fallback for interface rates. Counter samples are the
// authoritative rate (CLAUDE.md, "counters > flows"); a NetFlow or
// IPFIX device sends none, so its interfaces are listed, and charted,
// from its flow records instead and labelled Source "flows". These are
// estimates: a flow is exported after it ends or at the device's active
// timeout, and NetFlow / IPFIX bytes are not scaled when the device
// samples.

// QueryInterfaces lists (exporter, ifindex) pairs with their rates in
// the range, busiest first.
//
// An exporter that produced counter samples in the range is listed
// from them (queryCounterInterfaces). One that produced none is listed
// from its flow records (queryFlowInterfaces).
//
// If exporter is non-empty, the result is that exporter's interfaces,
// all of them. Across all exporters only the busiest
// interfacesListLimit are returned. total is the number of pairs
// before that limit, so a caller that only wants the count (the top
// strip) gets the real one.
//
// Hidden senders' interfaces are left out (sqlNotHidden), with or
// without exporter: a hidden sender has no device detail to list them
// on (QueryDevice).
func QueryInterfaces(ctx context.Context, conn driver.Conn, tr TimeRange, exporter string) (rows []InterfaceRow, total uint64, err error) {
	var (
		flowRows  []InterfaceRow
		flowTotal uint64
	)
	// Both halves read counters the same way (rollup or samples), so an
	// exporter is listed by one half or the other.
	rollup, err := counterRollupCovers(ctx, conn, tr)
	if err != nil {
		return nil, 0, err
	}
	if exporter != "" {
		rows, total, err = queryCounterInterfaces(ctx, conn, tr, exporter, rollup)
		if err != nil {
			return nil, 0, err
		}
		if len(rows) > 0 {
			// One exporter, and it sends counters: nothing to fall back for.
			return rows, total, nil
		}
		flowRows, flowTotal, err = queryFlowInterfaces(ctx, conn, tr, exporter, rollup)
		if err != nil {
			return nil, 0, err
		}
	} else {
		// Across all exporters both halves always run, and neither reads
		// the other's answer, so they run at the same time: the request
		// takes as long as the slower one, not the two added up.
		//
		// flowRows, flowTotal and flowErr belong to the goroutine until
		// wg.Wait returns; nothing else touches them before that.
		qctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			wg      sync.WaitGroup
			flowErr error
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			flowRows, flowTotal, flowErr = queryFlowInterfaces(qctx, conn, tr, exporter, rollup)
			if flowErr != nil {
				cancel()
			}
		}()
		rows, total, err = queryCounterInterfaces(qctx, conn, tr, exporter, rollup)
		if err != nil {
			cancel()
		}
		wg.Wait()
		// A half that failed stops the other, which then reports only
		// that it was cancelled: return the failure that came first.
		if flowErr != nil && (err == nil || errors.Is(err, context.Canceled)) {
			return nil, 0, flowErr
		}
		if err != nil {
			return nil, 0, err
		}
	}
	if len(flowRows) == 0 {
		return rows, total, nil
	}
	rows = append(rows, flowRows...)
	total += flowTotal
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].InBpsPeak+rows[i].OutBpsPeak > rows[j].InBpsPeak+rows[j].OutBpsPeak
	})
	if exporter == "" && len(rows) > interfacesListLimit {
		rows = rows[:interfacesListLimit]
	}
	return rows, total, nil
}

// flowRateStep is the bucket, in seconds, that flow records are summed
// into to estimate a rate over a range. A device exports a long flow
// once per active timeout (commonly 60 s), so a finer bucket would only
// show the export rhythm.
func flowRateStep(tr TimeRange) int {
	switch span := tr.Seconds(); {
	case span <= 3600:
		return 60
	case span <= 6*3600:
		return 300
	case span <= 24*3600:
		return 600
	default:
		return 3600
	}
}

// flowRateCut is the latest start a bucket may have and still lie whole
// inside the range, as a Unix time. The bucket being filled when the
// range ends holds only part of its bytes and would read as a drop.
func flowRateCut(tr TimeRange, step int) int64 {
	end := time.Now()
	if tr.IsAbsolute() {
		end = tr.To
	}
	return end.Unix() - int64(step)
}

// queryFlowInterfaces lists the interfaces of exporters that have no
// counter sample in the range, from their flow records: bytes whose
// input interface it is count as in, bytes whose output interface it is
// as out, summed per flowRateStep bucket. The newest rate is that of
// the newest whole bucket, or of the only bucket there is.
func queryFlowInterfaces(ctx context.Context, conn driver.Conn, tr TimeRange, exporter string, rollup bool) ([]InterfaceRow, uint64, error) {
	step := flowRateStep(tr)
	obsPred, args := tr.Predicate("observed")
	exporterPredicate := ""
	if exporter != "" {
		addr, err := netip.ParseAddr(exporter)
		if err != nil {
			return nil, 0, fmt.Errorf("store: invalid exporter address: %w", err)
		}
		exporterPredicate = " AND exporter = ?"
		args = append(args, toIPv6(addr))
	}
	// "Has counters in the range" is read from the same source over the
	// same range the counter half lists from (the rollup's whole minutes,
	// or the samples), so an exporter is listed by one half or the other,
	// never both or neither.
	ctrTable, ctrPred, ctrArgs := counterRangeSource(tr, rollup)
	args = append(args, ctrArgs...)
	cut := flowRateCut(tr, step)
	args = append(args, cut, cut, cut, cut, cut)
	limit := ""
	if exporter == "" {
		limit = fmt.Sprintf("\nLIMIT %d", interfacesListLimit)
	}
	q := fmt.Sprintf(`
WITH
buckets AS (
    SELECT
        exporter,
        t.1 AS ifindex,
        toUnixTimestamp(toStartOfInterval(observed, INTERVAL %[1]d SECOND)) AS bucket,
        sumIf(bytes, t.2 = 1) AS in_b,
        sumIf(bytes, t.2 = 2) AS out_b,
        max(observed) AS last
    FROM flows
    ARRAY JOIN [(input_ifindex, toUInt8(1)), (output_ifindex, toUInt8(2))] AS t
    WHERE `+obsPred+exporterPredicate+`
      AND t.1 != 0
      AND `+sqlNotHidden("")+`
      AND exporter NOT IN (SELECT DISTINCT exporter FROM `+ctrTable+` WHERE `+ctrPred+`)
    GROUP BY exporter, ifindex, bucket
),
agg AS (
    SELECT
        exporter,
        ifindex,
        max(last) AS last_seen,
        countIf(bucket <= ?) AS whole,
        toUInt64(if(whole > 0, argMaxIf(in_b, bucket, bucket <= ?), argMax(in_b, bucket)) * 8 / %[1]d)   AS in_latest,
        toUInt64(if(whole > 0, argMaxIf(out_b, bucket, bucket <= ?), argMax(out_b, bucket)) * 8 / %[1]d) AS out_latest,
        toUInt64(if(whole > 0, maxIf(in_b, bucket <= ?), max(in_b)) * 8 / %[1]d)   AS in_peak,
        toUInt64(if(whole > 0, maxIf(out_b, bucket <= ?), max(out_b)) * 8 / %[1]d) AS out_peak
    FROM buckets
    GROUP BY exporter, ifindex
),
inv AS (`+sqlLatestInventory+`),
sif AS (`+sqlLatestSNMPInterfaces+`)
SELECT
    a.exporter,
    ifNull(inv.sys_name, '') AS sys_name,
    a.ifindex,
    ifNull(sif.if_descr, '') AS if_descr,
    ifNull(sif.if_alias, '') AS if_alias,
    a.last_seen, a.in_latest, a.out_latest, a.in_peak, a.out_peak,
    count() OVER () AS a_total
FROM agg AS a
LEFT JOIN inv ON a.exporter = inv.exporter
LEFT JOIN sif ON a.exporter = sif.exporter AND a.ifindex = sif.ifindex
ORDER BY (a.in_peak + a.out_peak) DESC`+limit, step)
	res, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query flow interfaces: %w", err)
	}
	defer func() { _ = res.Close() }()
	var (
		out   []InterfaceRow
		total uint64
	)
	for res.Next() {
		var (
			r    InterfaceRow
			addr netip.Addr
		)
		if err := res.Scan(
			&addr, &r.SysName, &r.IfIndex, &r.IfDescr, &r.IfAlias,
			&r.LastSeen, &r.InBpsLatest, &r.OutBpsLatest, &r.InBpsPeak, &r.OutBpsPeak,
			&total,
		); err != nil {
			return nil, 0, fmt.Errorf("store: scan flow interface: %w", err)
		}
		r.Exporter = addr.Unmap().String()
		r.Source = "flows"
		out = append(out, r)
	}
	if err := res.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// queryFlowInterfaceTimeseries estimates one interface's rates from
// flow records, one point per whole flowRateStep bucket: bytes that
// entered through it as in, bytes that left through it as out.
// QueryInterfaceTimeseries uses it only when the interface has no
// counter samples in the range.
func queryFlowInterfaceTimeseries(ctx context.Context, conn driver.Conn, exporter netip.Addr, ifindex uint32, tr TimeRange) ([]InterfaceTimeseriesPt, error) {
	step := flowRateStep(tr)
	obsPred, obsArgs := tr.Predicate("observed")
	q := fmt.Sprintf(`
SELECT
    toStartOfInterval(observed, INTERVAL %[1]d SECOND) AS ts,
    toUInt64(sumIf(bytes, input_ifindex = ?) * 8 / %[1]d)  AS in_bps,
    toUInt64(sumIf(bytes, output_ifindex = ?) * 8 / %[1]d) AS out_bps
FROM flows
WHERE exporter = ? AND (input_ifindex = ? OR output_ifindex = ?)
  AND `+obsPred+`
GROUP BY ts
HAVING toUnixTimestamp(ts) <= ?
ORDER BY ts`, step)
	args := append([]any{ifindex, ifindex, toIPv6(exporter), ifindex, ifindex}, obsArgs...)
	args = append(args, flowRateCut(tr, step))
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: query flow interface timeseries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []InterfaceTimeseriesPt
	for rows.Next() {
		var p InterfaceTimeseriesPt
		if err := rows.Scan(&p.Ts, &p.InBps, &p.OutBps); err != nil {
			return nil, fmt.Errorf("store: scan flow ts point: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
