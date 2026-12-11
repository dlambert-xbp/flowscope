//go:build linux

package main

import (
	"net"
	"testing"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

func listenLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The inode from fstat must be the key /proc/self/net/udp lists the
// socket under, or no listener would ever be matched.
func TestReadUDPSockStats_FindsOwnSocket(t *testing.T) {
	conn := listenLoopback(t)
	ino, err := socketInode(conn)
	if err != nil || ino == 0 {
		t.Fatalf("socketInode = %d, %v", ino, err)
	}
	stats, err := readUDPSockStats()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := stats[ino]; !ok {
		t.Fatalf("socket inode %d not found among %d sockets in /proc/self/net/udp{,6}", ino, len(stats))
	}
}

// End to end against the real kernel: a socket with a minimal receive
// buffer that nobody reads overflows, and the overflow must show up in
// flowscope_udp_socket_drops_total.
func TestUDPListenerStats_CountsRealKernelDrops(t *testing.T) {
	rx := listenLoopback(t)
	if err := rx.SetReadBuffer(1); err != nil { // kernel rounds up to its minimum
		t.Fatal(err)
	}
	u := newUDPListenerStats()
	u.track("test_kernel_drops", rx)
	drops := obs.UDPSocketDrops.WithLabelValues("test_kernel_drops")
	base := counterValue(t, drops)

	tx, err := net.DialUDP("udp", nil, rx.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Close() }()
	payload := make([]byte, 1200)
	for i := 0; i < 200; i++ {
		_, _ = tx.Write(payload)
	}

	// Loopback delivery normally completes inside the send, but allow
	// the softirq a moment on a busy runner.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := u.sample(); err != nil {
			t.Fatal(err)
		}
		if counterValue(t, drops) > base {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("200 datagrams into a minimal buffer produced no counted kernel drops")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSizeRcvBuf_ReportsGrantedSize(t *testing.T) {
	conn := listenLoopback(t)
	sizeRcvBuf("test_rcvbuf", conn, 64<<10)
	got := gaugeValue(t, obs.UDPRcvBufBytes.WithLabelValues("test_rcvbuf"))
	n, err := socketRcvBuf(conn)
	if err != nil {
		t.Fatal(err)
	}
	if got != float64(n) {
		t.Errorf("gauge = %v, kernel reports %d", got, n)
	}
	// Either the kernel default was already larger, or the 64 KiB
	// request was granted (and doubled); never smaller than asked.
	if n < 64<<10 {
		t.Errorf("SO_RCVBUF = %d after asking for 64 KiB", n)
	}
}
