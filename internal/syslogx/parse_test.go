package syslogx

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// recv is the receive time every fixture is parsed at.
var recv = time.Date(2026, 12, 17, 10, 15, 3, 0, time.UTC)

func utc(y int, mo time.Month, d, h, mi, s, ms int) time.Time {
	return time.Date(y, mo, d, h, mi, s, ms*int(time.Millisecond), time.UTC)
}

// goldenFixtures are datagrams byte for byte as a device would send
// them, with the record each must parse to.
//
// They are constructed from RFC 5424, RFC 3164 and the message formats
// in the Arista EOS and Cisco IOS / NX-OS documentation. They are not
// captures from real devices.
var goldenFixtures = []struct {
	name string
	in   string
	now  time.Time // zero = recv
	want Message
}{
	{
		name: "rfc5424 with fraction and zone offset",
		in:   "<165>1 2026-12-17T05:15:02.003-05:00 sw1.example.com evntslog 8710 ID47 - An application event log entry",
		want: Message{
			Facility: 20, Severity: 5, Hostname: "sw1.example.com", App: "evntslog", ProcID: "8710", MsgID: "ID47",
			Text: "An application event log entry", DeviceTime: utc(2026, 12, 17, 10, 15, 2, 3), Format: FormatRFC5424,
		},
	},
	{
		name: "rfc5424 with every field absent",
		in:   "<14>1 - - - - - -",
		want: Message{Facility: 1, Severity: 6, Format: FormatRFC5424},
	},
	{
		name: "rfc5424 structured data with an escaped bracket, and a BOM before the message",
		in:   "<165>1 2026-12-17T10:15:02Z sw1.example.com evntslog - ID47 [exampleSDID@32473 iut=\"3\" note=\"a \\] b \\\" c\"][examplePriority@32473 class=\"high\"] \xef\xbb\xbfAn application event log entry",
		want: Message{
			Facility: 20, Severity: 5, Hostname: "sw1.example.com", App: "evntslog", MsgID: "ID47",
			Text:       "[exampleSDID@32473 iut=\"3\" note=\"a \\] b \\\" c\"][examplePriority@32473 class=\"high\"] An application event log entry",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC5424,
		},
	},
	{
		name: "rfc5424 structured data only",
		in:   "<165>1 2026-12-17T10:15:02Z sw1.example.com evntslog - ID47 [exampleSDID@32473 iut=\"3\"]",
		want: Message{
			Facility: 20, Severity: 5, Hostname: "sw1.example.com", App: "evntslog", MsgID: "ID47",
			Text: "[exampleSDID@32473 iut=\"3\"]", DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC5424,
		},
	},
	{
		name: "arista eos rfc5424 format",
		in:   "<189>1 2026-12-17T10:15:02.123456+00:00 sw1 Ebra 2104 - - %LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Ebra", ProcID: "2104",
			Text:       "%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down",
			DeviceTime: time.Date(2026, 12, 17, 10, 15, 2, 123456000, time.UTC), Format: FormatRFC5424,
		},
	},
	{
		name: "arista eos default (rfc3164) link down",
		in:   "<189>Dec 17 10:15:02 sw1 Ebra: %LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Ebra",
			Text:       "%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to down",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "arista eos bgp adjacency change",
		in:   "<189>Dec 17 10:15:02 sw1 Bgp: %BGP-5-ADJCHANGE: peer 192.0.2.1 (VRF default AS 64512) old state Established event Stop new state Idle",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Bgp",
			Text:       "%BGP-5-ADJCHANGE: peer 192.0.2.1 (VRF default AS 64512) old state Established event Stop new state Idle",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "arista eos high-resolution rfc3339 stamp in bsd framing",
		in:   "<189>2026-12-17T10:15:02.123456+00:00 sw1 Ebra: %LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to up",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Ebra",
			Text:       "%LINEPROTO-5-UPDOWN: Line protocol on Interface Ethernet1, changed state to up",
			DeviceTime: time.Date(2026, 12, 17, 10, 15, 2, 123456000, time.UTC), Format: FormatRFC3164,
		},
	},
	{
		name: "cisco ios, no hostname, sequence number, clock not set",
		in:   "<189>45: *Mar  1 00:00:36.123: %LINK-3-UPDOWN: Interface GigabitEthernet0/1, changed state to up",
		now:  time.Date(2026, 3, 1, 0, 0, 40, 0, time.UTC),
		want: Message{
			Facility: 23, Severity: 5, App: "%LINK-3-UPDOWN",
			Text:       "Interface GigabitEthernet0/1, changed state to up",
			DeviceTime: utc(2026, 3, 1, 0, 0, 36, 123), Format: FormatRFC3164,
		},
	},
	{
		name: "cisco ios, clock not synchronised, year and zone",
		in:   "<189>.Mar  1 2026 00:00:36.123 UTC: %SYS-5-CONFIG_I: Configured from console by admin on vty0 (192.0.2.7)",
		want: Message{
			Facility: 23, Severity: 5, App: "%SYS-5-CONFIG_I",
			Text:       "Configured from console by admin on vty0 (192.0.2.7)",
			DeviceTime: utc(2026, 3, 1, 0, 0, 36, 123), Format: FormatRFC3164,
		},
	},
	{
		name: "cisco ios, year after the time, unknown zone word",
		in:   "<187>Dec 17 10:15:02 2026 AKDT: %LINK-3-UPDOWN: Interface GigabitEthernet0/2, changed state to down",
		want: Message{
			Facility: 23, Severity: 3, App: "%LINK-3-UPDOWN",
			Text:       "Interface GigabitEthernet0/2, changed state to down",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "cisco ios with origin-id hostname before the stamp",
		in:   "<189>46: rtr1.example.com: Dec 17 10:15:02.500: %LINEPROTO-5-UPDOWN: Line protocol on Interface GigabitEthernet0/1, changed state to up",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "rtr1.example.com", App: "%LINEPROTO-5-UPDOWN",
			Text:       "Line protocol on Interface GigabitEthernet0/1, changed state to up",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 500), Format: FormatRFC3164,
		},
	},
	{
		name: "cisco sequence number and mnemonic, no stamp",
		in:   "<189>47: %SYS-5-RESTART: System restarted",
		want: Message{Facility: 23, Severity: 5, App: "%SYS-5-RESTART", Text: "System restarted", Format: FormatRFC3164},
	},
	{
		name: "cisco nx-os, year first",
		in:   "<189>: 2026 Dec 17 10:15:02 UTC: %ETHPORT-5-IF_DOWN_LINK_FAILURE: Interface Ethernet1/1 is down (Link failure)",
		want: Message{
			Facility: 23, Severity: 5, App: "%ETHPORT-5-IF_DOWN_LINK_FAILURE",
			Text:       "Interface Ethernet1/1 is down (Link failure)",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "bsd tag with a process id",
		in:   "<38>Dec 17 10:15:02 sw1.example.com sshd[4721]: Accepted publickey for admin from 192.0.2.7 port 51515 ssh2",
		want: Message{
			Facility: 4, Severity: 6, Hostname: "sw1.example.com", App: "sshd", ProcID: "4721",
			Text:       "Accepted publickey for admin from 192.0.2.7 port 51515 ssh2",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "single-digit day padded with two spaces",
		in:   "<13>Dec  7 09:05:01 sw1 Fru: fan tray 2 inserted",
		want: Message{
			Facility: 1, Severity: 5, Hostname: "sw1", App: "Fru", Text: "fan tray 2 inserted",
			DeviceTime: utc(2026, 12, 7, 9, 5, 1, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "last message repeated, after a hostname",
		in:   "<13>Dec 17 10:15:02 sw1 last message repeated 3 times",
		want: Message{
			Facility: 1, Severity: 5, Hostname: "sw1", Text: "last message repeated 3 times",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "last message repeated, no hostname",
		in:   "<13>Dec 17 10:15:02 last message repeated 3 times",
		want: Message{
			Facility: 1, Severity: 5, Text: "last message repeated 3 times",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "priority and free text only",
		in:   "<13>link flap storm on uplink",
		want: Message{Facility: 1, Severity: 5, Text: "link flap storm on uplink", Format: FormatRaw},
	},
	{
		name: "priority only",
		in:   "<13>",
		want: Message{Facility: 1, Severity: 5, Format: FormatRaw},
	},
	{
		name: "version 1 but not an rfc5424 header is kept whole",
		in:   "<13>1 port went down",
		want: Message{Facility: 1, Severity: 5, Text: "1 port went down", Format: FormatRaw},
	},
	{
		name: "a leading number that is not a sequence number is kept",
		in:   "<13>404: not found",
		want: Message{Facility: 1, Severity: 5, App: "404", Text: "not found", Format: FormatRFC3164},
	},
	{
		name: "trailing newline and NUL",
		in:   "<189>Dec 17 10:15:02 sw1 Ebra: port up\n\x00",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Ebra", Text: "port up",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "invalid utf-8, escape and newline bytes are neutralised",
		in:   "<189>Dec 17 10:15:02 sw1 Ebra: bad \xff\xfe bytes \x1b[31mred\x1b[0m line1\nline2\ttab \u0085 end",
		want: Message{
			Facility: 23, Severity: 5, Hostname: "sw1", App: "Ebra",
			Text:       "bad � bytes  [31mred [0m line1 line2 tab   end",
			DeviceTime: utc(2026, 12, 17, 10, 15, 2, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "stamp that is not a real date is recognised but not believed",
		in:   "<13>Feb 30 10:15:02 sw1 Ebra: port up",
		want: Message{Facility: 1, Severity: 5, Hostname: "sw1", App: "Ebra", Text: "port up", Format: FormatRFC3164},
	},
	{
		name: "year rule: Dec 31 stamp received on Jan 1 is last year",
		in:   "<13>Dec 31 23:59:58 sw1 Ebra: port up",
		now:  time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC),
		want: Message{
			Facility: 1, Severity: 5, Hostname: "sw1", App: "Ebra", Text: "port up",
			DeviceTime: utc(2026, 12, 31, 23, 59, 58, 0), Format: FormatRFC3164,
		},
	},
	{
		name: "year rule: Jan 1 stamp received on Dec 31 is next year",
		in:   "<13>Jan  1 00:00:01 sw1 Ebra: port up",
		now:  time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
		want: Message{
			Facility: 1, Severity: 5, Hostname: "sw1", App: "Ebra", Text: "port up",
			DeviceTime: utc(2027, 1, 1, 0, 0, 1, 0), Format: FormatRFC3164,
		},
	},
}

func TestParse_Golden(t *testing.T) {
	for _, tc := range goldenFixtures {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.now
			if now.IsZero() {
				now = recv
			}
			got, err := Parse([]byte(tc.in), now)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !got.DeviceTime.Equal(tc.want.DeviceTime) {
				t.Errorf("DeviceTime = %v, want %v", got.DeviceTime, tc.want.DeviceTime)
			}
			got.DeviceTime, tc.want.DeviceTime = time.Time{}, time.Time{}
			if got != tc.want {
				t.Errorf("Parse(%q)\n got  %+v\n want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParse_Errors(t *testing.T) {
	cases := []struct {
		name, in string
		want     error
		reason   string
	}{
		{"empty", "", ErrEmpty, "empty"},
		{"only newlines", "\r\n\n\x00", ErrEmpty, "empty"},
		{"no opening bracket", "Dec 17 10:15:02 sw1 Ebra: port up", ErrNoPRI, "no_pri"},
		{"octet count before the priority (tcp framing)", "57 <13>Dec 17 10:15:02 sw1 Ebra: port up", ErrNoPRI, "no_pri"},
		{"empty priority", "<>text", ErrBadPRI, "bad_pri"},
		{"letters in priority", "<abc>text", ErrBadPRI, "bad_pri"},
		{"priority above 191", "<192>text", ErrBadPRI, "bad_pri"},
		{"four digits", "<1234>text", ErrBadPRI, "bad_pri"},
		{"priority never closed", "<13", ErrBadPRI, "bad_pri"},
		{"bracket only", "<", ErrBadPRI, "bad_pri"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse([]byte(tc.in), recv)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Parse(%q) err = %v, want %v", tc.in, err, tc.want)
			}
			if got != (Message{}) {
				t.Errorf("Parse(%q) returned a message with its error: %+v", tc.in, got)
			}
			if r := ErrReason(err); r != tc.reason {
				t.Errorf("ErrReason = %q, want %q", r, tc.reason)
			}
		})
	}
	if r := ErrReason(errors.New("something else")); r != "other" {
		t.Errorf("ErrReason(unknown) = %q, want other", r)
	}
}

// A message over the cap is stored cut, marked, and still valid UTF-8
// even when the cap falls inside a multi-byte character.
func TestParse_TruncatesOnACharacterBoundary(t *testing.T) {
	// "é" is two bytes; an odd number of leading ASCII bytes puts the
	// cap in the middle of one.
	long := "x" + strings.Repeat("é", MaxMessageBytes)
	got, err := Parse([]byte("<13>Dec 17 10:15:02 sw1 Ebra: "+long), recv)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated {
		t.Error("Truncated = false for a message over the cap")
	}
	if len(got.Text) > MaxMessageBytes || len(got.Text) < MaxMessageBytes-3 {
		t.Errorf("len(Text) = %d, want just under %d", len(got.Text), MaxMessageBytes)
	}
	if !utf8.ValidString(got.Text) || strings.ContainsRune(got.Text, utf8.RuneError) {
		t.Error("the cut left a broken character")
	}
	if got.App != "Ebra" || got.Hostname != "sw1" {
		t.Errorf("header lost: host %q app %q", got.Hostname, got.App)
	}

	exact, err := Parse([]byte("<13>"+strings.Repeat("a", MaxMessageBytes)), recv)
	if err != nil {
		t.Fatal(err)
	}
	if exact.Truncated || len(exact.Text) != MaxMessageBytes {
		t.Errorf("a message exactly at the cap: truncated %v, len %d", exact.Truncated, len(exact.Text))
	}
}

// Identifier fields are cut at their caps without marking the message.
func TestParse_CapsIdentifierFields(t *testing.T) {
	in := "<13>1 - " + strings.Repeat("h", 400) + " " + strings.Repeat("a", 400) + " " +
		strings.Repeat("p", 400) + " " + strings.Repeat("m", 400) + " - text"
	got, err := Parse([]byte(in), recv)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Hostname) != maxHostnameBytes || len(got.App) != maxAppBytes ||
		len(got.ProcID) != maxProcIDBytes || len(got.MsgID) != maxMsgIDBytes {
		t.Errorf("field lengths = %d/%d/%d/%d", len(got.Hostname), len(got.App), len(got.ProcID), len(got.MsgID))
	}
	if got.Truncated || got.Text != "text" {
		t.Errorf("Text = %q, Truncated = %v", got.Text, got.Truncated)
	}
}

// Parse must copy: the listener reuses its read buffer for the next
// datagram.
func TestParse_DoesNotAliasTheBuffer(t *testing.T) {
	buf := []byte("<189>Dec 17 10:15:02 sw1 Ebra: port up")
	got, err := Parse(buf, recv)
	if err != nil {
		t.Fatal(err)
	}
	for i := range buf {
		buf[i] = 'Z'
	}
	if got.Hostname != "sw1" || got.App != "Ebra" || got.Text != "port up" {
		t.Errorf("message changed with the buffer: %+v", got)
	}
}

func TestSeverityName(t *testing.T) {
	want := []string{"emergency", "alert", "critical", "error", "warning", "notice", "info", "debug"}
	for i, w := range want {
		if got := SeverityName(uint8(i)); got != w {
			t.Errorf("SeverityName(%d) = %q, want %q", i, got, w)
		}
	}
	if got := SeverityName(8); got != "unknown" {
		t.Errorf("SeverityName(8) = %q", got)
	}
}
