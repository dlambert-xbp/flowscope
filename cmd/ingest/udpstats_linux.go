//go:build linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"syscall"
)

// procNetUDPFiles hold this network namespace's UDP sockets. Go's
// default ":port" listeners are dual-stack AF_INET6 sockets listed in
// udp6; an IPv4-only address (or a kernel booted without IPv6) lands in
// udp. Both are read and matched by inode.
var procNetUDPFiles = []string{"/proc/self/net/udp6", "/proc/self/net/udp"}

func readUDPSockStats() (map[uint64]udpSockStat, error) {
	out := map[uint64]udpSockStat{}
	read := 0
	for _, path := range procNetUDPFiles {
		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		err = parseProcNetUDP(f, out)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		read++
	}
	if read == 0 {
		return nil, errUDPStatsUnsupported
	}
	return out, nil
}

// socketInode returns the inode of conn's socket, the key the kernel
// lists it under in /proc/net/udp{,6}.
func socketInode(conn *net.UDPConn) (uint64, error) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		ino  uint64
		serr error
	)
	if err := rc.Control(func(fd uintptr) {
		var st syscall.Stat_t
		if serr = syscall.Fstat(int(fd), &st); serr == nil {
			ino = uint64(st.Ino)
		}
	}); err != nil {
		return 0, err
	}
	return ino, serr
}

// socketRcvBuf returns conn's SO_RCVBUF as the kernel reports it.
func socketRcvBuf(conn *net.UDPConn) (int, error) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		n    int
		serr error
	)
	if err := rc.Control(func(fd uintptr) {
		n, serr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	}); err != nil {
		return 0, err
	}
	return n, serr
}
