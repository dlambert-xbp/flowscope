//go:build !linux

package main

import "net"

// Per-socket UDP drop counters come from Linux's /proc/net/udp{,6}.
// Elsewhere (developer laptops) the listeners still work and still ask
// for a larger receive buffer; only the kernel-side metrics are absent.

func readUDPSockStats() (map[uint64]udpSockStat, error) { return nil, errUDPStatsUnsupported }

func socketInode(*net.UDPConn) (uint64, error) { return 0, errUDPStatsUnsupported }

func socketRcvBuf(*net.UDPConn) (int, error) { return 0, errUDPStatsUnsupported }
