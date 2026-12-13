package settings

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// seedConn answers every QueryRow with a row whose Scan fails with
// scanErr, and records Exec calls (EnsureSeed's only write path). Any
// other method panics via the nil embedded interface.
type seedConn struct {
	driver.Conn
	scanErr error
	execs   int
}

func (c *seedConn) QueryRow(context.Context, string, ...any) driver.Row {
	return failingRow{err: c.scanErr}
}

func (c *seedConn) Exec(context.Context, string, ...any) error {
	c.execs++
	return nil
}

type failingRow struct {
	driver.Row
	err error
}

func (r failingRow) Scan(...any) error { return r.err }
func (r failingRow) Err() error        { return r.err }

// A read that fails for any reason other than "no such row" must not
// write the defaults: the newest updated_at wins in the
// ReplacingMergeTree, so a write would overwrite an operator-edited
// seed after a single ClickHouse hiccup.
func TestEnsureSeed_ReadErrorWritesNothing(t *testing.T) {
	conn := &seedConn{scanErr: errors.New("clickhouse: read timeout")}
	s := newAlertInstancesStore(conn)
	got, err := s.EnsureSeed(context.Background(), "exporter_silent", "Default · exporter_silent",
		map[string]any{"silent_seconds": 60}, "critical")
	if err == nil {
		t.Fatalf("EnsureSeed returned %+v and no error on a failed read", got)
	}
	if conn.execs != 0 {
		t.Fatalf("EnsureSeed wrote %d rows after a failed read, want 0", conn.execs)
	}
}

// A missing seed is created.
func TestEnsureSeed_MissingSeedIsWritten(t *testing.T) {
	conn := &seedConn{scanErr: sql.ErrNoRows}
	s := newAlertInstancesStore(conn)
	got, err := s.EnsureSeed(context.Background(), "exporter_silent", "Default · exporter_silent",
		map[string]any{"silent_seconds": 60}, "critical")
	if err != nil {
		t.Fatalf("EnsureSeed: %v", err)
	}
	if conn.execs != 1 {
		t.Fatalf("EnsureSeed wrote %d rows for a missing seed, want 1", conn.execs)
	}
	if got.InstanceID != "seed_exporter_silent" || got.UpdatedBy != "system" {
		t.Fatalf("seed = %s by %s, want seed_exporter_silent by system", got.InstanceID, got.UpdatedBy)
	}
}
