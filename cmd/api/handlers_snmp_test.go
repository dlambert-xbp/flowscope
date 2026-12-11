package main

import (
	"encoding/json"
	"testing"

	"github.com/dlambert-xbp/flowscope/internal/snmpx"
)

// A running scan whose first probe hasn't finished has no results yet.
// They must encode as [] — the Bulk discovery panel filters them on
// every poll, and null throws in its render.
func TestScanJobSnapshot_NoResultsYetEncodesEmptyArray(t *testing.T) {
	for name, results := range map[string][]snmpx.ScanResult{
		"nil":   nil,
		"empty": make([]snmpx.ScanResult, 0, 4),
	} {
		t.Run(name, func(t *testing.T) {
			j := &scanJob{ID: "x", State: "running", Total: 4, Results: results}
			b, err := json.Marshal(j.snapshot())
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Results json.RawMessage `json:"results"`
			}
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if string(got.Results) != "[]" {
				t.Fatalf("results = %s, want []", got.Results)
			}
		})
	}
}

// The snapshot is encoded after the job's lock is released, so it must
// not share a backing array that record() keeps appending to.
func TestScanJobSnapshot_ResultsAreACopy(t *testing.T) {
	j := &scanJob{ID: "x", State: "running", Total: 4, Results: make([]snmpx.ScanResult, 0, 4)}
	j.record(snmpx.ScanResult{IP: "10.0.0.1"})
	snap := j.snapshot()["results"].([]snmpx.ScanResult)
	j.mu.Lock()
	j.Results[0].IP = "10.0.0.9"
	j.mu.Unlock()
	if len(snap) != 1 || snap[0].IP != "10.0.0.1" {
		t.Fatalf("snapshot results = %+v, want one result for 10.0.0.1 unchanged", snap)
	}
}
