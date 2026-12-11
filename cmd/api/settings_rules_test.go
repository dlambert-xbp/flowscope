package main

import (
	"fmt"
	"testing"

	"github.com/dlambert-xbp/flowscope/internal/alerteng"
)

// The settings editors show availableRules' defaults and limits, while
// the engine seeds each instance from its template's DefaultParams. The
// two must name the same parameters with the same defaults, and each
// default must be a value the editors accept.
func TestAvailableRules_DefaultsMatchTemplates(t *testing.T) {
	specs := map[string][]map[string]any{}
	for _, m := range availableRules().([]map[string]any) {
		specs[m["rule_id"].(string)] = m["params"].([]map[string]any)
	}
	for _, tpl := range alerteng.BuiltinTemplates() {
		params, ok := specs[tpl.ID()]
		if !ok {
			t.Errorf("availableRules has no entry for template %q", tpl.ID())
			continue
		}
		defaults := tpl.DefaultParams()
		if len(params) != len(defaults) {
			t.Errorf("%s: availableRules lists %d params, DefaultParams has %d", tpl.ID(), len(params), len(defaults))
		}
		for _, p := range params {
			name, _ := p["name"].(string)
			want, ok := defaults[name]
			if !ok {
				t.Errorf("%s: param %q is not in DefaultParams", tpl.ID(), name)
				continue
			}
			if got := fmt.Sprint(p["default"]); got != fmt.Sprint(want) {
				t.Errorf("%s.%s: availableRules default %s, DefaultParams %v", tpl.ID(), name, got, want)
			}
			def, lo, hi := asFloat(t, p["default"]), asFloat(t, p["min"]), asFloat(t, p["max"])
			if def < lo || def > hi {
				t.Errorf("%s.%s: default %v outside the editors' range [%v, %v]", tpl.ID(), name, def, lo, hi)
			}
		}
	}
}

func asFloat(t *testing.T, v any) float64 {
	t.Helper()
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case uint64:
		return float64(n)
	case float64:
		return n
	}
	t.Fatalf("param value %v (%T) is not a number", v, v)
	return 0
}
