package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// With nothing stored, temperatures are shown in Fahrenheit.
func TestEffectiveConfig_TemperatureUnitDefaultsToFahrenheit(t *testing.T) {
	h := &handlers{}
	rec := httptest.NewRecorder()
	h.effectiveConfig(rec, httptest.NewRequest(http.MethodGet, "/api/config/effective", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["temperature_unit"] != "F" {
		t.Errorf("temperature_unit = %v, want F", body["temperature_unit"])
	}
}

func TestTemperatureUnitIsAGeneralSetting(t *testing.T) {
	if !validGeneralKey("temperature_unit") {
		t.Error(`validGeneralKey("temperature_unit") = false`)
	}
	for u, want := range map[string]bool{"F": true, "C": true, "f": false, "K": false, "": false, "celsius": false} {
		if got := validTemperatureUnit(u); got != want {
			t.Errorf("validTemperatureUnit(%q) = %v, want %v", u, got, want)
		}
	}
}
