package store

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
