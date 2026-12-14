package store

import (
	"encoding/json"
	"testing"
)

// The web matches an alert to a device by comparing Alert.Exporter with
// Device.Exporter, so the field has to come out in that one form
// whatever a rule wrote into the label.
func TestAlertExporter(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"ipv4", map[string]string{"exporter": "192.0.2.10"}, "192.0.2.10"},
		{"ipv4 mapped in ipv6", map[string]string{"exporter": "::ffff:192.0.2.10"}, "192.0.2.10"},
		{"ipv6 is compressed", map[string]string{"exporter": "2001:0db8:0000:0000:0000:0000:0000:0001"}, "2001:db8::1"},
		{"ipv6 upper case", map[string]string{"exporter": "2001:DB8::1"}, "2001:db8::1"},
		{"surrounding space", map[string]string{"exporter": " 192.0.2.10 "}, "192.0.2.10"},
		{"other labels are not read", map[string]string{"exporter": "192.0.2.10", "ifindex": "7", "peer_addr": "198.51.100.1"}, "192.0.2.10"},
		{"flow pair alert has no device", map[string]string{"src_addr": "198.51.100.7", "dst_addr": "203.0.113.9"}, ""},
		{"empty label", map[string]string{"exporter": ""}, ""},
		{"not an address", map[string]string{"exporter": "edge-01"}, ""},
		{"no labels", nil, ""},
	}
	for _, c := range cases {
		if got := alertExporter(c.labels); got != c.want {
			t.Errorf("%s: alertExporter(%v) = %q, want %q", c.name, c.labels, got, c.want)
		}
	}
}

// The api writes the field as "exporter", present even when empty, so a
// client can tell "not about one device" from an api without the field.
func TestAlert_ExporterJSON(t *testing.T) {
	for _, want := range []string{"192.0.2.10", ""} {
		raw, err := json.Marshal(Alert{ID: "0000000000000001", Exporter: want})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		v, ok := got["exporter"]
		if !ok {
			t.Fatalf("alert JSON has no \"exporter\" key: %s", raw)
		}
		if v != want {
			t.Errorf("exporter = %v, want %q", v, want)
		}
	}
}
