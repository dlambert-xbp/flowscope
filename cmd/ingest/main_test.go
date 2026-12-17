package main

import (
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

// A listener that cannot bind must stop the whole process (so the
// orchestrator restarts it) instead of leaving ingest running without
// that listener. Before this, run() logged the error and carried on
// with the port silently unserved.
func TestRun_ListenerFailureStopsProcess(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	hog, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hog.Close() }()

	t.Setenv("FLOWSCOPE_NETFLOW_ADDR", hog.LocalAddr().String())
	t.Setenv("FLOWSCOPE_SFLOW_ADDR", "127.0.0.1:0")
	t.Setenv("FLOWSCOPE_IPFIX_ADDR", "off")
	// Off, so the test never binds the default syslog port on the host.
	t.Setenv("FLOWSCOPE_SYSLOG_ADDR", "off")
	t.Setenv("FLOWSCOPE_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("FLOWSCOPE_CLICKHOUSE_DSN", "")
	t.Setenv("FLOWSCOPE_LOG_LEVEL", "error")

	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "netflow listener") {
			t.Fatalf("run() = %v; want an error naming the netflow listener", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run() kept running after its netflow listener failed to bind")
	}
}

// The syslog listener follows the same rule: if it cannot bind, the
// process stops rather than running on without it. This is why the
// default is an unprivileged port (see defaultSyslogAddr): a refused
// bind to 514 would take flow ingestion down with it.
func TestRun_SyslogBindFailureStopsProcess(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	hog, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hog.Close() }()

	t.Setenv("FLOWSCOPE_NETFLOW_ADDR", "127.0.0.1:0")
	t.Setenv("FLOWSCOPE_SFLOW_ADDR", "127.0.0.1:0")
	t.Setenv("FLOWSCOPE_IPFIX_ADDR", "off")
	t.Setenv("FLOWSCOPE_SYSLOG_ADDR", hog.LocalAddr().String())
	t.Setenv("FLOWSCOPE_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("FLOWSCOPE_CLICKHOUSE_DSN", "")
	t.Setenv("FLOWSCOPE_LOG_LEVEL", "error")

	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "syslog listener") {
			t.Fatalf("run() = %v; want an error naming the syslog listener", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run() kept running after its syslog listener failed to bind")
	}
}

func TestRun_RejectsMalformedSyslogRate(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	t.Setenv("FLOWSCOPE_SYSLOG_RATE_PER_SENDER", "20/s")
	t.Setenv("FLOWSCOPE_LOG_LEVEL", "error")
	if err := run(); err == nil || !strings.Contains(err.Error(), "FLOWSCOPE_SYSLOG_RATE_PER_SENDER") {
		t.Fatalf("run() = %v; want a FLOWSCOPE_SYSLOG_RATE_PER_SENDER error", err)
	}
}

func TestRun_RejectsMalformedNumericEnv(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	t.Setenv("FLOWSCOPE_UDP_RCVBUF_BYTES", "8MiB")
	t.Setenv("FLOWSCOPE_LOG_LEVEL", "error")
	if err := run(); err == nil || !strings.Contains(err.Error(), "FLOWSCOPE_UDP_RCVBUF_BYTES") {
		t.Fatalf("run() = %v; want a FLOWSCOPE_UDP_RCVBUF_BYTES error", err)
	}
}
