// Package syslogx receives device syslog: the RFC 5424 and RFC 3164
// (BSD) parsers, the per-sender rate limiter and the single fan-out
// point for parsed messages.
//
// Syslog here is device event context beside flows and counters (link
// flaps, BGP changes, config commits, reloads). It is not a log search
// product: retention is short and the only reader is one device's Logs
// tab.
//
// The package is named syslogx, like snmpx and gnmix, so it is never
// confused with the standard library's log/syslog.
package syslogx

import (
	"net/netip"
	"time"
)

// MaxMessageBytes caps the stored message text. A longer message is cut
// on a character boundary and marked Truncated. 2048 is the size RFC
// 5424 (section 6.1) recommends every receiver accept; it is a constant
// rather than a setting because a larger value mostly buys room for a
// debugging device to fill the table faster.
const MaxMessageBytes = 2048

// Caps for the identifier fields. A value longer than this is cut
// without a mark: these are names, not content, and the RFC 5424 limits
// are no larger (HOSTNAME 255, APP-NAME 48, PROCID 128, MSGID 32). App
// is wider than the RFC says because Cisco mnemonics
// (%FACILITY-SEV-MNEMONIC) go there.
const (
	maxHostnameBytes = 255
	maxAppBytes      = 128
	maxProcIDBytes   = 128
	maxMsgIDBytes    = 64
)

// Format values: which parser understood the datagram.
const (
	FormatRFC5424 = "rfc5424"
	FormatRFC3164 = "rfc3164"
	// FormatRaw is a datagram with a valid priority and nothing else
	// that could be recognised: everything after the priority is the
	// message.
	FormatRaw = "raw"
)

// Message is one syslog message from a device.
//
// Parse fills the fields that come from the datagram. ReceivedAt,
// Exporter and Seq are set by the listener, which is the only place
// that knows them.
type Message struct {
	// ReceivedAt is the ingest clock when the datagram was read. It is
	// the time messages are ordered, partitioned and expired by: device
	// clocks drift, and an RFC 3164 stamp has no year or zone.
	ReceivedAt time.Time
	// Exporter is the UDP source address (unmapped), the same form a
	// flow's exporter takes.
	Exporter netip.Addr
	// Seq orders messages received in the same millisecond. Assigned by
	// the listener.
	Seq uint64

	Facility uint8 // 0..23
	Severity uint8 // 0 (emergency) .. 7 (debug)

	Hostname string // as the device wrote it; often empty on Cisco IOS
	App      string // RFC 5424 APP-NAME, RFC 3164 tag, or a Cisco %FAC-SEV-MNEMONIC
	ProcID   string
	MsgID    string
	Text     string

	// DeviceTime is the device's own timestamp, in UTC. Zero when the
	// message carried none or it could not be read. Never used for
	// ordering.
	DeviceTime time.Time
	// Truncated is true when Text was cut at MaxMessageBytes.
	Truncated bool
	Format    string
}

var severityNames = [8]string{"emergency", "alert", "critical", "error", "warning", "notice", "info", "debug"}

// SeverityName returns the word for a severity number, or "unknown"
// for a number outside 0..7.
func SeverityName(s uint8) string {
	if int(s) < len(severityNames) {
		return severityNames[s]
	}
	return "unknown"
}
