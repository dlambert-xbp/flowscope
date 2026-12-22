package store

import "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

// SetFlowsExportSettingForTest overrides one ClickHouse setting of the
// export query and returns a func that puts the old value back. Not for
// tests that run in parallel: the settings are a package variable.
func SetFlowsExportSettingForTest(name string, value any) (restore func()) {
	prev, had := flowsExportSettings[name]
	flowsExportSettings[name] = value
	return func() {
		if had {
			flowsExportSettings[name] = prev
		} else {
			delete(flowsExportSettings, name)
		}
	}
}

// ResetRollupCoverageForTest forgets what readers last read of the
// counter rollup backfill's progress, so a test that changes it is read
// at once.
func ResetRollupCoverageForTest() {
	coverageCache.mu.Lock()
	defer coverageCache.mu.Unlock()
	coverageCache.entries = map[driver.Conn]rollupCoverage{}
}
