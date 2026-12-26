// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/al-maisan/anarchy/internal/api"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// runAPI is anarchy-api: the public routes on the "public" socket and the
// sync API on the "sync" socket, both handed over by systemd. It reads
// only sync.key and opens no connection of its own (design 3.4, 3.9).
func runAPI(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: anarchy api")
		return exitUsage
	}
	key, err := api.ReadSyncKey(os.Getenv("CREDENTIALS_DIRECTORY"))
	if err != nil {
		fmt.Fprintln(stderr, "anarchy api:", err)
		return 1
	}
	pubL, syncL, err := api.Listeners(os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "anarchy api:", err)
		return 1
	}
	store := syncapi.NewStore()
	syncH, err := syncapi.NewServer(key, store, buildinfo.Get())
	if err != nil {
		fmt.Fprintln(stderr, "anarchy api:", err)
		return 1
	}
	// Each refused public request is counted (for core's status) and
	// logged as its kind only, never with input (design 3.15).
	reject := func(kind string) {
		store.Reject(kind)
		fmt.Fprintln(stderr, "anarchy api: rejected", kind)
	}
	pubH, err := api.NewServer(store, reject)
	if err != nil {
		fmt.Fprintln(stderr, "anarchy api:", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errs := make(chan error, 2)
	servers := []*http.Server{newHTTPServer(pubH), newHTTPServer(syncH)}
	// One request per public connection, so the raw pre-check sees every
	// header block Go parses (design 3.15).
	servers[0].SetKeepAlivesEnabled(false)
	for i, l := range []net.Listener{api.PreCheck(api.LimitListener(pubL, api.MaxPublicConns), reject), api.LimitListener(syncL, api.MaxSyncConns)} {
		go func(s *http.Server, l net.Listener) { errs <- s.Serve(l) }(servers[i], l)
	}
	fmt.Fprintln(stdout, "anarchy api: serving", buildinfo.Get())
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(stderr, "anarchy api:", err)
			return 1
		}
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx) // the process ends here: a connection still open is cut by the exit
	}
	return exitOK
}

// newHTTPServer has the limits of design 3.13/3.15 (the proxy's are an
// extra layer): HTTP/1.1 only, short timeouts, 8 KB of headers.
func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
}
