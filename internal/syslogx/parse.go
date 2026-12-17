package syslogx

import (
	"bytes"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// The only errors Parse returns. Each means the datagram is not syslog
// at all; anything with a valid priority is parsed as far as it can be
// and never rejected.
var (
	// ErrEmpty: nothing in the datagram but NUL, CR and LF.
	ErrEmpty = errors.New("syslogx: empty datagram")
	// ErrNoPRI: the datagram does not start with '<'. Every syslog
	// sender writes the priority first, so this is something else on
	// the port (a scan, another protocol, a TCP-style octet count).
	ErrNoPRI = errors.New("syslogx: no priority field")
	// ErrBadPRI: a '<' that is not followed by one to three digits and
	// '>', or a value above 191.
	ErrBadPRI = errors.New("syslogx: bad priority field")
)

// ErrReason maps a Parse error to a short fixed word for a metric
// label. Anything unexpected is "other", so the label set stays
// bounded.
func ErrReason(err error) string {
	switch {
	case errors.Is(err, ErrEmpty):
		return "empty"
	case errors.Is(err, ErrNoPRI):
		return "no_pri"
	case errors.Is(err, ErrBadPRI):
		return "bad_pri"
	default:
		return "other"
	}
}

// maxPRI is the largest valid priority: facility 23, severity 7.
const maxPRI = 191

// ClickHouse's DateTime64 holds 1900..2299. A device stamp outside a
// sane window is treated as unreadable, so one device with a wild clock
// cannot make an insert fail for the whole batch.
const (
	minDeviceYear = 1970
	maxDeviceYear = 2200
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Parse reads one datagram as one syslog message. now is the receive
// time and is used only to give a year-less RFC 3164 stamp a year.
//
// One datagram is one message: on UDP there is no octet-count prefix
// and no splitting on newlines (those are TCP framings), so neither is
// looked for.
//
// Parse never panics and never keeps a reference to buf: every string
// in the result is a copy, so the caller may reuse its read buffer.
// ReceivedAt, Exporter and Seq are left zero for the listener to fill.
func Parse(buf []byte, now time.Time) (Message, error) {
	buf = bytes.TrimRight(buf, "\x00\r\n")
	if len(buf) == 0 {
		return Message{}, ErrEmpty
	}
	pri, rest, err := cutPRI(buf)
	if err != nil {
		return Message{}, err
	}
	m := Message{Facility: uint8(pri >> 3), Severity: uint8(pri & 7)}

	// RFC 5424 puts VERSION ("1") straight after the priority. If the
	// rest of the header then does not fit, the datagram is kept whole
	// as a raw message rather than guessed at.
	if len(rest) >= 2 && rest[0] == '1' && rest[1] == ' ' {
		if parse5424(rest[2:], &m) {
			return m, nil
		}
		m = Message{Facility: m.Facility, Severity: m.Severity, Format: FormatRaw}
		m.Text, m.Truncated = cleanText(rest)
		return m, nil
	}
	parse3164(rest, now.UTC(), &m)
	return m, nil
}

// cutPRI reads "<N>" from the front of buf.
func cutPRI(buf []byte) (pri int, rest []byte, err error) {
	if buf[0] != '<' {
		return 0, nil, ErrNoPRI
	}
	i := 1
	for i < len(buf) && i <= 3 && isDigit(buf[i]) {
		pri = pri*10 + int(buf[i]-'0')
		i++
	}
	if i == 1 || i >= len(buf) || buf[i] != '>' || pri > maxPRI {
		return 0, nil, ErrBadPRI
	}
	return pri, buf[i+1:], nil
}

// parse5424 reads what follows "<PRI>1 ":
//
//	TIMESTAMP HOSTNAME APP-NAME PROCID MSGID STRUCTURED-DATA [MSG]
//
// "-" stands for an absent value. It reports false, leaving m for the
// caller to reset, when the header does not have that shape.
func parse5424(b []byte, m *Message) bool {
	var tok [5][]byte
	for i := range tok {
		sp := bytes.IndexByte(b, ' ')
		if sp <= 0 {
			return false
		}
		tok[i], b = b[:sp], b[sp+1:]
	}
	if !isNilValue(tok[0]) {
		if len(tok[0]) > 64 {
			return false
		}
		t, err := time.Parse(time.RFC3339Nano, string(tok[0]))
		if err != nil {
			return false
		}
		m.DeviceTime = saneDeviceTime(t)
	}

	// Structured data is "-" or one or more [id key="value"] elements.
	// It is not broken into fields: it is kept as text in front of the
	// message, which is where an operator reading the line expects it.
	// A sender that leaves it out altogether (not valid, but seen) has
	// the remainder taken as the message.
	var sd, msg []byte
	switch {
	case len(b) == 0:
		return false
	case b[0] == '-' && (len(b) == 1 || b[1] == ' '):
		msg = b[1:]
	case b[0] == '[':
		end, ok := structuredDataEnd(b)
		if !ok || (end < len(b) && b[end] != ' ') {
			return false
		}
		sd, msg = b[:end], b[end:]
	default:
		msg = b
	}
	if len(msg) > 0 && msg[0] == ' ' {
		msg = msg[1:]
	}
	// A BOM in front of MSG only says "this is UTF-8".
	msg = bytes.TrimPrefix(msg, utf8BOM)

	m.Hostname = cleanField(nilToEmpty(tok[1]), maxHostnameBytes)
	m.App = cleanField(nilToEmpty(tok[2]), maxAppBytes)
	m.ProcID = cleanField(nilToEmpty(tok[3]), maxProcIDBytes)
	m.MsgID = cleanField(nilToEmpty(tok[4]), maxMsgIDBytes)
	if len(sd) > 0 && len(msg) > 0 {
		m.Text, m.Truncated = cleanText(sd, []byte{' '}, msg)
	} else if len(sd) > 0 {
		m.Text, m.Truncated = cleanText(sd)
	} else {
		m.Text, m.Truncated = cleanText(msg)
	}
	m.Format = FormatRFC5424
	return true
}

// structuredDataEnd returns the index just past the last "[...]"
// element at the front of b. Inside a quoted value a backslash escapes
// the next character (\" \\ \]), so a ']' there does not end the
// element.
func structuredDataEnd(b []byte) (end int, ok bool) {
	i := 0
	for i < len(b) && b[i] == '[' {
		inQuote, closed := false, false
		for i++; i < len(b); i++ {
			c := b[i]
			if inQuote && c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inQuote = !inQuote
				continue
			}
			if c == ']' && !inQuote {
				closed = true
				i++
				break
			}
		}
		if !closed {
			return 0, false
		}
	}
	return i, true
}

// stamp is a timestamp found at the front of an RFC 3164 message.
type stamp struct {
	t    time.Time // zero when the digits were there but are not a real date
	host []byte    // set only for the Cisco "host: stamp" form
	rest []byte    // what follows the stamp
}

// parse3164 reads what follows "<PRI>" in a BSD-style message. Real
// devices agree on very little of RFC 3164, so every part is optional
// and each is only accepted when it is unmistakable:
//
//	[seq: ][host: ][*|.]TIMESTAMP[ ZONE][:] [HOSTNAME ]TAG: text
//
// When neither a timestamp nor a tag is found the message is raw.
func parse3164(rest []byte, now time.Time, m *Message) {
	body := rest
	// Cisco "service sequence-numbers" puts "45: " first; NX-OS sends a
	// bare ": ". Only strip it when a stamp or a %MNEMONIC follows, so
	// a free-text message that happens to start "404: " is left alone.
	if after, ok := cutSequence(rest); ok {
		if _, isStamp := leadingStamp(after, now); isStamp || (len(after) > 0 && after[0] == '%') {
			body = after
		}
	}

	st, hasStamp := leadingStamp(body, now)
	p := body
	var host []byte
	if hasStamp {
		p, host = st.rest, st.host
		m.DeviceTime = st.t
		// The next word is the hostname unless it is clearly the tag
		// (ends in ':', or has a '[' or '%'), which is how Cisco IOS
		// writes by default. "last message repeated N times" comes from
		// the syslog daemon itself and has no tag; without this check
		// "last" would be taken for a hostname.
		if host == nil && !bytes.HasPrefix(p, []byte("last message repeated ")) {
			if sp := bytes.IndexByte(p, ' '); sp > 0 && p[sp-1] != ':' && !bytes.ContainsAny(p[:sp], "%[") {
				host, p = p[:sp], p[sp+1:]
			}
		}
	}
	app, pid, text, hasTag := cutTag(p)
	if !hasStamp && !hasTag {
		m.Format = FormatRaw
		m.Text, m.Truncated = cleanText(rest)
		return
	}
	if !hasTag {
		text = p
	}
	m.Format = FormatRFC3164
	m.Hostname = cleanField(host, maxHostnameBytes)
	m.App = cleanField(app, maxAppBytes)
	m.ProcID = cleanField(pid, maxProcIDBytes)
	m.Text, m.Truncated = cleanText(text)
}

// cutSequence strips a leading "digits: " (or a bare ": ").
func cutSequence(p []byte) ([]byte, bool) {
	i := 0
	for i < len(p) && i < 20 && isDigit(p[i]) {
		i++
	}
	if i+1 < len(p) && p[i] == ':' && p[i+1] == ' ' {
		return p[i+2:], true
	}
	return nil, false
}

// leadingStamp finds a timestamp at the front of p, either directly or
// behind a "host: " prefix (Cisco "logging origin-id hostname").
func leadingStamp(p []byte, now time.Time) (stamp, bool) {
	if st, ok := stampAt(p, now); ok {
		return st, true
	}
	sp := bytes.IndexByte(p, ' ')
	if sp > 1 && sp <= maxHostnameBytes+1 && p[sp-1] == ':' && !bytes.ContainsAny(p[:sp-1], "%[") {
		if st, ok := stampAt(p[sp+1:], now); ok {
			st.host = p[:sp-1]
			return st, true
		}
	}
	return stamp{}, false
}

// stampAt reads a timestamp that starts exactly at p[0].
//
// Accepted: an RFC 3339 stamp (Arista EOS "logging format timestamp
// high-resolution"), and the BSD "Mmm dd hh:mm:ss" with the things
// vendors add to it: a leading '*' or '.' (Cisco: clock never set /
// not synchronised), two spaces before a one-digit day, ".mmm", a year
// before the month (NX-OS), after the day or after the time (Cisco
// "year"), a zone word and a trailing ':'.
func stampAt(p []byte, now time.Time) (stamp, bool) {
	if len(p) > 0 && (p[0] == '*' || p[0] == '.') {
		p = p[1:]
	}
	if st, ok := rfc3339At(p); ok {
		return st, true
	}

	i, year := 0, 0
	if y, ok := yearAt(p, 0); ok && len(p) > 4 && p[4] == ' ' {
		year, i = y, 5
	}
	mon, ok := monthAt(p, i)
	if !ok {
		return stamp{}, false
	}
	i += 3
	if i >= len(p) || p[i] != ' ' {
		return stamp{}, false
	}
	i++
	if i < len(p) && p[i] == ' ' {
		i++
	}
	day, n := 0, 0
	for n < 2 && i < len(p) && isDigit(p[i]) {
		day = day*10 + int(p[i]-'0')
		i++
		n++
	}
	if n == 0 || i >= len(p) || p[i] != ' ' {
		return stamp{}, false
	}
	i++
	if year == 0 {
		if y, ok := yearAt(p, i); ok && len(p) > i+4 && p[i+4] == ' ' {
			year, i = y, i+5
		}
	}
	// hh:mm:ss
	if len(p) < i+8 || p[i+2] != ':' || p[i+5] != ':' {
		return stamp{}, false
	}
	hh, ok1 := twoDigits(p, i)
	mm, ok2 := twoDigits(p, i+3)
	ss, ok3 := twoDigits(p, i+6)
	if !ok1 || !ok2 || !ok3 {
		return stamp{}, false
	}
	i += 8
	nanos := 0
	if i < len(p) && p[i] == '.' {
		j, scale := i+1, 100_000_000
		for j < len(p) && j-i <= 9 && isDigit(p[j]) {
			nanos += int(p[j]-'0') * scale
			scale /= 10
			j++
		}
		if j > i+1 {
			i = j
		}
	}
	if year == 0 && i < len(p) && p[i] == ' ' {
		if y, ok := yearAt(p, i+1); ok && (len(p) == i+5 || p[i+5] == ' ' || p[i+5] == ':') {
			year, i = y, i+5
		}
	}
	i = skipZone(p, i)
	if i < len(p) && p[i] == ':' {
		i++
	}
	if i < len(p) {
		if p[i] != ' ' {
			return stamp{}, false
		}
		i++
	}

	st := stamp{rest: p[i:]}
	if day >= 1 && day <= 31 && hh <= 23 && mm <= 59 && ss <= 59 {
		if year != 0 {
			st.t = dateIfReal(year, mon, day, hh, mm, ss, nanos)
		} else {
			st.t = nearestYear(now, mon, day, hh, mm, ss, nanos)
		}
	}
	return st, true
}

// rfc3339At reads an RFC 3339 stamp as the first word of p.
func rfc3339At(p []byte) (stamp, bool) {
	end := bytes.IndexByte(p, ' ')
	if end < 0 {
		end = len(p)
	}
	tok := p[:end]
	if len(tok) < 20 || len(tok) > 40 || tok[4] != '-' || tok[10] != 'T' {
		return stamp{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, string(tok))
	if err != nil {
		return stamp{}, false
	}
	rest := p[end:]
	if len(rest) > 0 {
		rest = rest[1:]
	}
	return stamp{t: saneDeviceTime(t), rest: rest}, true
}

// knownZones are zone words accepted after a stamp wherever they
// appear. Any other short upper-case word is taken for a zone only in
// the Cisco shape "ZONE: %MNEMONIC", because on its own it could as
// well be a hostname.
//
// The zone is recognised so the header parses; it is not applied.
// Abbreviations are ambiguous (IST, CST), so a stamp without a numeric
// offset is read as UTC whatever word follows it.
var knownZones = map[string]struct{}{
	"UTC": {}, "GMT": {}, "EST": {}, "EDT": {}, "CST": {}, "CDT": {}, "MST": {}, "MDT": {},
	"PST": {}, "PDT": {}, "CET": {}, "CEST": {}, "BST": {}, "IST": {}, "JST": {}, "AEST": {}, "AEDT": {},
}

// skipZone returns the index past a " ZONE" word at p[i:], or i.
func skipZone(p []byte, i int) int {
	if i >= len(p) || p[i] != ' ' {
		return i
	}
	j := i + 1
	for j < len(p) && j-i <= 6 && p[j] >= 'A' && p[j] <= 'Z' {
		j++
	}
	if n := j - i - 1; n < 2 || n > 5 {
		return i
	}
	if _, known := knownZones[string(p[i+1:j])]; known {
		if j == len(p) || p[j] == ' ' || p[j] == ':' {
			return j
		}
		return i
	}
	if bytes.HasPrefix(p[j:], []byte(": %")) {
		return j
	}
	return i
}

// nearestYear gives a year-less stamp the year (last, this or next)
// that puts it closest to the receive time. "This year" alone is wrong
// around New Year: a message stamped Dec 31 23:59:58 that arrives on
// Jan 1 belongs to the year before. The stamp is read as UTC.
func nearestYear(now time.Time, mon time.Month, day, hh, mm, ss, nanos int) time.Time {
	var best time.Time
	var bestGap time.Duration
	for y := now.Year() - 1; y <= now.Year()+1; y++ {
		t := dateIfReal(y, mon, day, hh, mm, ss, nanos)
		if t.IsZero() {
			continue
		}
		gap := now.Sub(t)
		if gap < 0 {
			gap = -gap
		}
		if best.IsZero() || gap < bestGap {
			best, bestGap = t, gap
		}
	}
	return best
}

// dateIfReal builds the UTC time, or zero when the date does not exist
// (Feb 30; Feb 29 in the wrong year) or is outside the window a device
// clock is believed in.
func dateIfReal(year int, mon time.Month, day, hh, mm, ss, nanos int) time.Time {
	t := time.Date(year, mon, day, hh, mm, ss, nanos, time.UTC)
	if t.Day() != day || t.Month() != mon {
		return time.Time{}
	}
	return saneDeviceTime(t)
}

func saneDeviceTime(t time.Time) time.Time {
	t = t.UTC()
	if y := t.Year(); y < minDeviceYear || y > maxDeviceYear {
		return time.Time{}
	}
	return t
}

// cutTag reads the tag at the front of p: "app:", "app[pid]:", or a
// Cisco "%FACILITY-SEVERITY-MNEMONIC:" (kept whole, '%' included, as
// the app so messages can be filtered by it).
func cutTag(p []byte) (app, pid, text []byte, ok bool) {
	if len(p) == 0 {
		return nil, nil, nil, false
	}
	i := 0
	if p[0] == '%' {
		dashes := 0
		for i = 1; i < len(p) && i < maxAppBytes; i++ {
			c := p[i]
			if c == '-' {
				dashes++
			} else if !isAlnum(c) && c != '_' {
				break
			}
		}
		if dashes < 2 {
			return nil, nil, nil, false
		}
	} else {
		for i < len(p) && i < maxAppBytes && isTagChar(p[i]) {
			i++
		}
		if i == 0 {
			return nil, nil, nil, false
		}
	}
	app = p[:i]
	if p[0] != '%' && i < len(p) && p[i] == '[' {
		window := p[i+1:]
		if len(window) > maxProcIDBytes+1 {
			window = window[:maxProcIDBytes+1]
		}
		end := bytes.IndexByte(window, ']')
		if end < 0 || bytes.IndexByte(window[:end], ' ') >= 0 {
			return nil, nil, nil, false
		}
		pid = window[:end]
		i += end + 2
	}
	if i >= len(p) || p[i] != ':' || (i+1 < len(p) && p[i+1] != ' ') {
		return nil, nil, nil, false
	}
	text = p[i+1:]
	if len(text) > 0 {
		text = text[1:]
	}
	return app, pid, text, true
}

// cleanText builds the stored message from parts: surrounding spaces
// trimmed, made safe (see cleaner), and cut at MaxMessageBytes.
func cleanText(parts ...[]byte) (string, bool) {
	if n := len(parts); n > 0 {
		parts[0] = bytes.TrimLeft(parts[0], " ")
		parts[n-1] = bytes.TrimRight(parts[n-1], " ")
	}
	c := cleaner{max: MaxMessageBytes}
	for _, p := range parts {
		c.write(p)
	}
	return strings.TrimRight(c.sb.String(), " "), c.truncated
}

// cleanField is cleanText for an identifier: cut at max with no mark.
func cleanField(b []byte, max int) string {
	if len(b) == 0 {
		return ""
	}
	c := cleaner{max: max}
	c.write(b)
	return c.sb.String()
}

// cleaner copies device-supplied bytes into a string that is safe to
// store and show: always valid UTF-8 (a run of invalid bytes becomes
// one U+FFFD), with every control character (C0, DEL and C1; tab and
// newline included) replaced by a space so nothing a device sends can
// carry terminal escapes or line breaks into a screen or a log. It
// stops at max bytes on a character boundary, and works straight from
// the datagram so an oversized message is never copied whole.
type cleaner struct {
	sb        strings.Builder
	max       int
	truncated bool
}

func (c *cleaner) write(b []byte) {
	if c.truncated {
		return
	}
	if grow := min(len(b), c.max-c.sb.Len()); grow > 0 {
		c.sb.Grow(grow)
	}
	lastBad := false
	for len(b) > 0 {
		r, size := rune(b[0]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRune(b)
		}
		b = b[size:]
		if r == utf8.RuneError && size == 1 {
			if lastBad {
				continue
			}
			lastBad = true
		} else {
			lastBad = false
			if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
				r = ' '
			}
		}
		if c.sb.Len()+utf8.RuneLen(r) > c.max {
			c.truncated = true
			return
		}
		c.sb.WriteRune(r)
	}
}

var monthNames = [12]string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}

// monthAt reads a three-letter month name at p[i:], in any case.
func monthAt(p []byte, i int) (time.Month, bool) {
	if i < 0 || len(p) < i+3 {
		return 0, false
	}
	var low [3]byte
	for k := 0; k < 3; k++ {
		c := p[i+k]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		low[k] = c
	}
	for n, name := range monthNames {
		if string(low[:]) == name {
			return time.Month(n + 1), true
		}
	}
	return 0, false
}

// yearAt reads four digits at p[i:] that make a believable year.
func yearAt(p []byte, i int) (int, bool) {
	if i < 0 || len(p) < i+4 {
		return 0, false
	}
	y := 0
	for k := 0; k < 4; k++ {
		if !isDigit(p[i+k]) {
			return 0, false
		}
		y = y*10 + int(p[i+k]-'0')
	}
	if y < minDeviceYear || y > maxDeviceYear {
		return 0, false
	}
	return y, true
}

func twoDigits(p []byte, i int) (int, bool) {
	if !isDigit(p[i]) || !isDigit(p[i+1]) {
		return 0, false
	}
	return int(p[i]-'0')*10 + int(p[i+1]-'0'), true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAlnum(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// isTagChar: printable ASCII that can be part of a program name. ':'
// and '[' end the name; '%' never starts one here (Cisco mnemonics are
// handled apart).
func isTagChar(c byte) bool {
	return c > 0x20 && c < 0x7f && c != ':' && c != '[' && c != ']' && c != '%'
}

func isNilValue(b []byte) bool { return len(b) == 1 && b[0] == '-' }

func nilToEmpty(b []byte) []byte {
	if isNilValue(b) {
		return nil
	}
	return b
}
