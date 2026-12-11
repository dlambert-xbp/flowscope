package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func gaugeValue(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

// Captured from the ingest container's network namespace on the test
// appliance (kernel 6.17): the netflow (0x0807 = 2055) and sflow
// (0x18C7 = 6343) listeners, the latter with 1143 kernel drops. The
// sflow rx_queue is edited to a non-zero value to exercise hex parsing.
const procNetUDP6Sample = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
  230: 00000000000000000000000000000000:0807 00000000000000000000000000000000:0000 07 00000000:00000000 00:00000000 00000000 65532        0 64152 2 ffff8d1210a1c200 0
 4518: 00000000000000000000000000000000:18C7 00000000000000000000000000000000:0000 07 00000000:00000A00 00:00000000 00000000 65532        0 64151 2 ffff8d1210a1d280 1143
`

// IPv4 layout plus lines that must be skipped: too few fields, a bad
// hex queue, and a zero inode (a socket being torn down).
const procNetUDPSample = `   sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
  123: 0100007F:1283 00000000:0000 07 00000000:00000100 00:00000000 00000000     0        0 777 2 0000000000000000 5
  garbage line
  124: 0100007F:1284 00000000:0000 07 00000000:zz 00:00000000 00000000     0        0 778 2 0000000000000000 5
  125: 0100007F:1285 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 0 2 0000000000000000 9
`

func TestParseProcNetUDP(t *testing.T) {
	got := map[uint64]udpSockStat{}
	for _, sample := range []string{procNetUDP6Sample, procNetUDPSample} {
		if err := parseProcNetUDP(strings.NewReader(sample), got); err != nil {
			t.Fatal(err)
		}
	}
	want := map[uint64]udpSockStat{
		64152: {rxQueue: 0, drops: 0},
		64151: {rxQueue: 0xA00, drops: 1143},
		777:   {rxQueue: 0x100, drops: 5},
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %d sockets, want %d: %+v", len(got), len(want), got)
	}
	for ino, w := range want {
		if got[ino] != w {
			t.Errorf("inode %d = %+v, want %+v", ino, got[ino], w)
		}
	}
}

func TestDropsDelta(t *testing.T) {
	cases := []struct{ prev, cur, want uint64 }{
		{0, 0, 0},
		{10, 15, 5},
		{1<<32 - 2, 3, 5}, // the kernel's 32-bit counter wrapped
	}
	for _, c := range cases {
		if got := dropsDelta(c.prev, c.cur); got != c.want {
			t.Errorf("dropsDelta(%d, %d) = %d, want %d", c.prev, c.cur, got, c.want)
		}
	}
}

func TestUDPListenerStats_SampleTurnsReadingsIntoCounters(t *testing.T) {
	readings := []map[uint64]udpSockStat{
		{42: {rxQueue: 100, drops: 7}}, // first sample: all 7 drops are ours
		{42: {rxQueue: 0, drops: 10}},  // +3
		{},                             // socket missing from /proc: no change
		{42: {rxQueue: 5, drops: 10}},  // no new drops
	}
	i := 0
	u := &udpListenerStats{
		socks: map[string]*udpSock{"test_sample": {inode: 42}},
		read: func() (map[uint64]udpSockStat, error) {
			r := readings[i]
			i++
			return r, nil
		},
	}
	drops := obs.UDPSocketDrops.WithLabelValues("test_sample")
	rxq := obs.UDPRxQueueBytes.WithLabelValues("test_sample")
	base := counterValue(t, drops)
	steps := []struct{ drops, rxq float64 }{{7, 100}, {10, 0}, {10, 0}, {10, 5}}
	for n, s := range steps {
		if err := u.sample(); err != nil {
			t.Fatal(err)
		}
		if got := counterValue(t, drops) - base; got != s.drops {
			t.Errorf("sample %d: drops = %v, want %v", n, got, s.drops)
		}
		if got := gaugeValue(t, rxq); got != s.rxq {
			t.Errorf("sample %d: rx queue = %v, want %v", n, got, s.rxq)
		}
	}
}

func TestUDPListenerStats_ReadError(t *testing.T) {
	calls := 0
	u := &udpListenerStats{
		socks: map[string]*udpSock{},
		read: func() (map[uint64]udpSockStat, error) {
			calls++
			return nil, errors.New("permission denied")
		},
	}
	if err := u.sample(); err != nil || calls != 0 {
		t.Fatalf("with no sockets: err %v, reads %d; want nil, 0", err, calls)
	}
	u.socks["x"] = &udpSock{inode: 1}
	if err := u.sample(); err == nil {
		t.Fatal("read error was swallowed")
	}
}

func TestServeUDP_ListenerUpWhileServing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := obs.ListenerUp.WithLabelValues("test_up")
	served := false
	err := serveUDP(ctx, "test_up", "127.0.0.1:0", 0, newUDPListenerStats(),
		func(context.Context, *net.UDPConn) error {
			served = true
			if v := gaugeValue(t, up); v != 1 {
				t.Errorf("listener_up while serving = %v, want 1", v)
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !served {
		t.Fatal("serve was not called")
	}
	if v := gaugeValue(t, up); v != 0 {
		t.Errorf("listener_up after serve returned = %v, want 0", v)
	}
}

func TestServeUDP_BindFailureIsReturned(t *testing.T) {
	hog, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hog.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = serveUDP(ctx, "test_bind", hog.LocalAddr().String(), 0, newUDPListenerStats(),
		func(context.Context, *net.UDPConn) error {
			t.Error("serve ran on a socket that should not have bound")
			return nil
		})
	if err == nil {
		t.Fatal("binding an in-use port succeeded")
	}
}

func TestEnvInt(t *testing.T) {
	t.Setenv("FLOWSCOPE_TEST_INT", "")
	if n, err := envInt("FLOWSCOPE_TEST_INT", 7); err != nil || n != 7 {
		t.Errorf("empty: %d, %v; want default 7", n, err)
	}
	t.Setenv("FLOWSCOPE_TEST_INT", "4096")
	if n, err := envInt("FLOWSCOPE_TEST_INT", 7); err != nil || n != 4096 {
		t.Errorf("set: %d, %v; want 4096", n, err)
	}
	for _, bad := range []string{"8M", "-1", "1.5"} {
		t.Setenv("FLOWSCOPE_TEST_INT", bad)
		if _, err := envInt("FLOWSCOPE_TEST_INT", 7); err == nil {
			t.Errorf("%q accepted; want an error", bad)
		}
	}
}
