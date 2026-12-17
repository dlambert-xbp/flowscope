package syslogx

import (
	"bytes"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

// checkParsed asserts what must hold for any input at all: no panic
// (the caller got here), fields within their caps, valid UTF-8 and no
// control characters, and an error only ever with an empty message.
func checkParsed(t testing.TB, in []byte) {
	t.Helper()
	m, err := Parse(in, recv)
	if err != nil {
		if m != (Message{}) {
			t.Fatalf("error %v with a non-empty message for %q", err, clip(in))
		}
		if r := ErrReason(err); r == "other" {
			t.Fatalf("Parse returned an error outside its documented set: %v", err)
		}
		return
	}
	if m.Facility > 23 || m.Severity > 7 {
		t.Fatalf("facility %d severity %d out of range for %q", m.Facility, m.Severity, clip(in))
	}
	if m.Format != FormatRFC5424 && m.Format != FormatRFC3164 && m.Format != FormatRaw {
		t.Fatalf("format %q for %q", m.Format, clip(in))
	}
	if len(m.Text) > MaxMessageBytes {
		t.Fatalf("len(Text) = %d for %q", len(m.Text), clip(in))
	}
	if len(m.Hostname) > maxHostnameBytes || len(m.App) > maxAppBytes || len(m.ProcID) > maxProcIDBytes || len(m.MsgID) > maxMsgIDBytes {
		t.Fatalf("identifier over its cap for %q", clip(in))
	}
	for name, s := range map[string]string{"hostname": m.Hostname, "app": m.App, "procid": m.ProcID, "msgid": m.MsgID, "text": m.Text} {
		if !utf8.ValidString(s) {
			t.Fatalf("%s is not valid UTF-8 for %q", name, clip(in))
		}
		for _, r := range s {
			if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
				t.Fatalf("%s holds control character %U for %q", name, r, clip(in))
			}
		}
	}
	if !m.DeviceTime.IsZero() {
		if y := m.DeviceTime.Year(); y < minDeviceYear || y > maxDeviceYear {
			t.Fatalf("device time %v outside the believed window for %q", m.DeviceTime, clip(in))
		}
	}
	if !m.ReceivedAt.IsZero() || m.Exporter.IsValid() || m.Seq != 0 {
		t.Fatalf("Parse set a listener field for %q", clip(in))
	}
}

func clip(b []byte) string {
	if len(b) > 80 {
		return string(b[:80]) + "..."
	}
	return string(b)
}

func TestParse_HostileInputs(t *testing.T) {
	var inputs [][]byte
	// Every prefix of every fixture: a datagram cut anywhere.
	for _, f := range goldenFixtures {
		for i := 0; i <= len(f.in); i++ {
			inputs = append(inputs, []byte(f.in[:i]))
		}
	}
	const big = 64 << 10
	for _, s := range []string{"<", "1", "[", "]", "\"", "\\", ":", " ", "%", "-", "\xff", "\x00", "\n", "é"} {
		inputs = append(inputs,
			bytes.Repeat([]byte(s), big),
			append([]byte("<13>"), bytes.Repeat([]byte(s), big)...),
			append([]byte("<13>1 "), bytes.Repeat([]byte(s), big)...),
			append([]byte("<13>1 - - - - - "), bytes.Repeat([]byte(s), big)...),
			append([]byte("<13>Dec 17 10:15:02 "), bytes.Repeat([]byte(s), big)...),
			append([]byte("<13>Dec 17 10:15:02 sw1 app["), bytes.Repeat([]byte(s), big)...),
		)
	}
	inputs = append(inputs,
		[]byte("<13>1 2026-12-17T10:15:02Z h a p m [unterminated \"quote"),
		[]byte("<13>1 2026-12-17T10:15:02Z h a p m [a b=\"\\"),
		[]byte("<13>1 9999-99-99T99:99:99Z h a p m - x"),
		[]byte("<13>1 0001-01-01T00:00:00Z h a p m - x"),
		[]byte("<13>Dec 17 10:15:"),
		[]byte("<13>Dec 17 99:99:99 h a: x"),
		[]byte("<13>Dec 17 10:15:02."),
		[]byte("<13>Dec 17 10:15:02.1234567890123 h a: x"),
		[]byte("<13>9999 Dec 17 10:15:02 h a: x"),
		[]byte("<13>: "),
		[]byte("<13>*"),
		[]byte("<13>%"),
		[]byte("<13>%-"),
		[]byte("<13>%A-1-B"),
		[]byte("<13>a["),
		[]byte("<13>a[]"),
		[]byte("<13>a[]:"),
		[]byte("<13>"+strings.Repeat("9", 30)+": Dec 17 10:15:02 h a: x"),
	)
	// Random bytes, with and without a valid priority in front. Fixed
	// seed so a failure repeats.
	rng := rand.New(rand.NewSource(514))
	for i := 0; i < 2000; i++ {
		b := make([]byte, rng.Intn(600))
		rng.Read(b)
		inputs = append(inputs, b, append([]byte("<34>"), b...), append([]byte("<34>1 "), b...), append([]byte("<34>Dec 17 10:15:02 "), b...))
	}
	for _, in := range inputs {
		checkParsed(t, in)
	}
}

// FuzzParse runs its seeds under plain `go test`; `go test -fuzz` goes
// looking for more.
func FuzzParse(f *testing.F) {
	for _, tc := range goldenFixtures {
		f.Add([]byte(tc.in))
	}
	f.Add([]byte(""))
	f.Add([]byte("57 <13>x"))
	f.Fuzz(func(t *testing.T, in []byte) {
		checkParsed(t, in)
	})
}
