package main

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// synthSyslogHost is the hostname the generated messages carry.
const synthSyslogHost = "synth-sw1.example.com"

// runSyslog sends device syslog messages to target at rate messages a
// second, cycling through the formats real devices use, so the
// receiver, the device Logs tab and the syslog health counters can be
// exercised without a switch.
//
// The messages leave from this host's own address: synth cannot choose
// the UDP source, and the receiver keys logs by it. They therefore show
// up under the address of the machine running synth, which is a device
// (and has a Logs tab) only if flows are stored under that address too.
// synth's NetFlow v5 mode does that when run from the same machine
// (NetFlow is keyed by UDP source); its sFlow mode does not, because
// sFlow is stored under the made-up agent addresses in the datagrams.
// Either way the messages can be read back by address:
// GET /api/devices/<this host's address>/logs.
//
// Now and then it sends one datagram that is not syslog and one message
// over the length cap, so the "malformed" and "truncated" counters
// move.
func runSyslog(target string, rate int, deadline time.Time) {
	conn, err := dial(target)
	if err != nil {
		log.Fatalf("synth.syslog: dial %s: %v", target, err)
	}
	defer func() { _ = conn.Close() }()

	if rate < 1 {
		rate = 1
	}
	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()

	log.Printf("synth.syslog: emitting %d messages/s to %s", rate, target)
	var sent int
	for range ticker.C {
		if !deadline.IsZero() && time.Now().After(deadline) {
			log.Printf("synth.syslog: done — emitted %d messages", sent)
			return
		}
		if _, err := conn.Write([]byte(syslogLine(sent, time.Now().UTC()))); err != nil {
			log.Printf("synth.syslog: write: %v", err)
		}
		sent++
	}
}

// syslogLine returns the n-th datagram. Priorities are facility local7
// (23) unless the form says otherwise.
func syslogLine(n int, now time.Time) string {
	bsd := now.Format(time.Stamp) // "Jan _2 15:04:05", the RFC 3164 stamp
	iface := fmt.Sprintf("Ethernet%d", 1+n%8)
	switch n % 50 {
	case 49:
		// Not syslog: no priority field. Counted as malformed.
		return "synth: this datagram has no priority field"
	case 24:
		// Over the receiver's 2048-byte cap: stored cut and marked.
		return "<190>" + bsd + " " + synthSyslogHost + " Synth: long message " + strings.Repeat("0123456789", 300)
	}
	switch n % 6 {
	case 0: // Arista EOS, link down
		return "<187>" + bsd + " " + synthSyslogHost + " Ebra: %LINEPROTO-5-UPDOWN: Line protocol on Interface " + iface + ", changed state to down"
	case 1: // Arista EOS, link up
		return "<189>" + bsd + " " + synthSyslogHost + " Ebra: %LINEPROTO-5-UPDOWN: Line protocol on Interface " + iface + ", changed state to up"
	case 2: // Arista EOS, BGP adjacency change
		return "<189>" + bsd + " " + synthSyslogHost + " Bgp: %BGP-5-ADJCHANGE: peer 192.0.2.1 (VRF default AS 64512) old state Established event Stop new state Idle"
	case 3: // Arista EOS, config session commit
		return "<189>" + bsd + " " + synthSyslogHost + " ConfigAgent: %SYS-5-CONFIG_SESSION_COMMIT_SUCCESS: User admin committed configuration session synth-" + fmt.Sprint(n) + " successfully on vty5 (192.0.2.7)"
	case 4: // RFC 5424
		return "<166>1 " + now.Format("2006-01-02T15:04:05.000Z07:00") + " " + synthSyslogHost + " synth " + fmt.Sprint(1000+n%100) + " HEARTBEAT [synth@32473 n=\"" + fmt.Sprint(n) + "\"] periodic message " + fmt.Sprint(n)
	default: // Cisco IOS: sequence number, no hostname, milliseconds
		return fmt.Sprintf("<187>%d: %s: %%LINK-3-UPDOWN: Interface GigabitEthernet0/%d, changed state to down", n, now.Format("Jan _2 15:04:05.000"), 1+n%4)
	}
}
