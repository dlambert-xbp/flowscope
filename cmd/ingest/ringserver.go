package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/dlambert-xbp/flowscope/internal/record"
	"github.com/dlambert-xbp/flowscope/internal/ringtail"
)

// defaultRingAddr is where ingest serves its hot ring to the api's live
// tail (FLOWSCOPE_RING_ADDR). Not the metrics listener (:9100): the
// compose stack publishes that one on the host for Prometheus, and the
// ring carries flow rows (addresses, ports), which must not be readable
// by anyone who can reach the host. This port is not published; only
// the api, on the same network, reads it.
const defaultRingAddr = ":9110"

// newRingMux is the ring listener's only route: GET /ring/flows.
func newRingMux(ring *record.Ring) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(ringtail.Path, ringtail.NewHandler(ring))
	return mux
}

// serveRing serves the ring on addr until ctx ends. Read-only and
// bounded (ringtail.MaxRows per answer). A listener that cannot bind,
// or stops, is an error, which stops the process like a dead metrics
// server.
func serveRing(ctx context.Context, addr string, ring *record.Ring) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("ring listen: %w", err)
	}
	srv := &http.Server{
		Handler:           newRingMux(ring),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	slog.Info("ring server started", "addr", ln.Addr().String())
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("ring http: %w", err)
	}
	return nil
}
