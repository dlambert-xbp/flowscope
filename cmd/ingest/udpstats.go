package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/obs"
)

// errUDPStatsUnsupported is returned where the kernel's per-socket UDP
// counters cannot be read (any OS but Linux, or a Linux without /proc).
var errUDPStatsUnsupported = errors.New("udp socket stats unsupported on this platform")

// udpSockStat is the kernel's view of one UDP socket: one line of
// /proc/net/udp or /proc/net/udp6.
type udpSockStat struct {
	rxQueue uint64 // bytes waiting in the receive queue right now
	drops   uint64 // datagrams dropped on this socket since it was created (32-bit, wraps)
}

// parseProcNetUDP adds every socket line of a /proc/net/udp or
// /proc/net/udp6 file to into, keyed by socket inode. Both files share
// one layout (udp4_format_sock / __ip6_dgram_sock_seq_show):
//
//	sl local rem st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode ref pointer drops
//
// The header line and anything malformed are skipped.
func parseProcNetUDP(r io.Reader, into map[uint64]udpSockStat) error {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		// Socket lines start with "<slot>:"; the header starts with "sl".
		if len(f) < 13 || !strings.HasSuffix(f[0], ":") {
			continue
		}
		_, rxHex, ok := strings.Cut(f[4], ":")
		if !ok {
			continue
		}
		rx, err := strconv.ParseUint(rxHex, 16, 64)
		if err != nil {
			continue
		}
		inode, err := strconv.ParseUint(f[9], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		drops, err := strconv.ParseUint(f[12], 10, 64)
		if err != nil {
			continue
		}
		into[inode] = udpSockStat{rxQueue: rx, drops: drops}
	}
	return sc.Err()
}

// dropsDelta returns how many drops happened between two readings of the
// kernel's 32-bit per-socket drop counter, allowing for one wrap.
func dropsDelta(prev, cur uint64) uint64 {
	if cur >= prev {
		return cur - prev
	}
	return cur + (1 << 32) - prev
}

// udpListenerStats turns the kernel's per-socket counters for the
// ingest listeners into flowscope_udp_socket_drops_total and
// flowscope_udp_rx_queue_bytes. Listeners register their socket after
// binding; run samples /proc on a ticker.
type udpListenerStats struct {
	read func() (map[uint64]udpSockStat, error) // readUDPSockStats; replaced in tests

	mu    sync.Mutex          // guards socks and the udpSock values in it
	socks map[string]*udpSock // by listener name
}

type udpSock struct {
	inode     uint64
	lastDrops uint64
	sampled   bool
}

func newUDPListenerStats() *udpListenerStats {
	return &udpListenerStats{read: readUDPSockStats, socks: map[string]*udpSock{}}
}

// track registers a bound listener socket for sampling. On platforms
// without per-socket stats it does nothing, and the drop series never
// appears; the Overview then shows kernel drops as unavailable rather
// than as a reassuring zero.
func (u *udpListenerStats) track(listener string, conn *net.UDPConn) {
	inode, err := socketInode(conn)
	if err != nil {
		if !errors.Is(err, errUDPStatsUnsupported) {
			slog.Warn("udp: cannot identify listener socket; kernel drop counter disabled for it",
				"listener", listener, "err", err)
		}
		return
	}
	u.mu.Lock()
	u.socks[listener] = &udpSock{inode: inode}
	u.mu.Unlock()
	// Materialise the series at 0 so "no drops" reads as a measured 0.
	obs.UDPSocketDrops.WithLabelValues(listener).Add(0)
}

// sample reads the kernel counters once and folds them into the metrics.
// The sockets were created by this process, so every drop the kernel
// reports for them on the first sample happened during this process's
// lifetime and is counted in full.
func (u *udpListenerStats) sample() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.socks) == 0 {
		return nil
	}
	stats, err := u.read()
	if err != nil {
		return err
	}
	for name, s := range u.socks {
		st, ok := stats[s.inode]
		if !ok {
			continue
		}
		delta := st.drops
		if s.sampled {
			delta = dropsDelta(s.lastDrops, st.drops)
		}
		if delta > 0 {
			obs.UDPSocketDrops.WithLabelValues(name).Add(float64(delta))
		}
		s.lastDrops = st.drops
		s.sampled = true
		obs.UDPRxQueueBytes.WithLabelValues(name).Set(float64(st.rxQueue))
	}
	return nil
}

// run samples every interval until ctx is cancelled. A failing read is
// logged when it starts failing and when it recovers, not every tick.
func (u *udpListenerStats) run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			err := u.sample()
			switch {
			case errors.Is(err, errUDPStatsUnsupported):
				slog.Info("udp: kernel socket stats unavailable on this platform; drop counters disabled")
				return
			case err != nil && !failing:
				slog.Warn("udp: reading kernel socket stats failed; drop counters are stale", "err", err)
				failing = true
			case err == nil && failing:
				slog.Info("udp: kernel socket stats readable again")
				failing = false
			}
		}
	}
}

// sizeRcvBuf asks the kernel for a want-byte receive buffer on conn and
// reports what it granted. Linux caps the request at net.core.rmem_max
// and then doubles it for bookkeeping, so getsockopt reports 2 × the
// granted request; anything below 2 × want means the host limit cut it
// short, which is logged with the fix. A buffer the kernel already made
// at least that large is left alone rather than shrunk.
func sizeRcvBuf(listener string, conn *net.UDPConn, want int) {
	cur, err := socketRcvBuf(conn)
	if err == nil && (want <= 0 || cur >= 2*want) {
		obs.UDPRcvBufBytes.WithLabelValues(listener).Set(float64(cur))
		return
	}
	if want <= 0 {
		return // unsupported platform and nothing requested
	}
	if err := conn.SetReadBuffer(want); err != nil {
		slog.Warn("udp: setting the receive buffer failed", "listener", listener,
			"requested_bytes", want, "err", err)
	}
	got, err := socketRcvBuf(conn)
	if err != nil {
		return // unsupported platform: nothing to report
	}
	obs.UDPRcvBufBytes.WithLabelValues(listener).Set(float64(got))
	if got < 2*want {
		slog.Warn("udp: kernel capped the receive buffer; raise net.core.rmem_max on the host so bursts are not dropped",
			"listener", listener, "requested_bytes", want, "granted_bytes", got,
			"rmem_max_needed", want)
		return
	}
	slog.Info("udp: receive buffer sized", "listener", listener, "granted_bytes", got)
}
