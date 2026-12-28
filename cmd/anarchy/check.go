// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/probe"
)

// How long check waits for a core run to free the lock: a run ends after
// at most 75 s (TimeoutStartSec=70 plus TimeoutStopSec=5, design 3.16).
var (
	lockWait  = 90 * time.Second
	lockRetry = time.Second
)

// probeLimit bounds one tenant's probe (eight CalDAV calls, each capped).
const probeLimit = 60 * time.Second

// runCheck is `anarchy check` (design 3.5, 4): under core's file lock it
// reads the main config, the credentials, the tenant list and every tenant file with all
// their checks (3.20), then probes the four CalDAV features in each
// tenant's bookings collection as its service user. Any failure exits 1.
// Started by root through anarchyctl, as anarchy-core.
func runCheck(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: anarchy check")
		return exitUsage
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "anarchy check:", err)
		return 1
	}
	state, creds := os.Getenv("STATE_DIRECTORY"), os.Getenv("CREDENTIALS_DIRECTORY")
	if !filepath.IsAbs(state) || strings.Contains(state, ":") || !filepath.IsAbs(creds) {
		return fail(errors.New("STATE_DIRECTORY (one path) and CREDENTIALS_DIRECTORY must be absolute paths"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	unlock, err := waitLock(ctx, filepath.Join(state, "lock"))
	if err != nil {
		return fail(err)
	}
	defer unlock()
	app, err := loadCore(state, creds)
	if err != nil {
		return fail(fmt.Errorf("settings: %w", err))
	}
	bad, cut := 0, false
	for _, t := range app.Tenants {
		err := t.Err
		if err == nil {
			cal, ok := t.Cal.(probe.Calendar)
			if !ok {
				err = errors.New("no CalDAV client")
			} else {
				pctx, cancel := context.WithTimeout(ctx, probeLimit)
				err = probe.Run(pctx, cal, t.Book.Bookings)
				cancel()
			}
		}
		if err != nil {
			bad++
			fmt.Fprintf(stderr, "anarchy check: tenant %s: %v\n", t.Name, err)
			continue
		}
		fmt.Fprintf(stdout, "anarchy check: tenant %s: ok\n", t.Name)
		cut = checkSize(ctx, t.Cal, t.Name, t.Book.Busy, cut, stdout)
	}
	for _, n := range app.Adding {
		bad++
		fmt.Fprintf(stderr, "anarchy check: tenant %s: tenant add has not finished, no page\n", n)
	}
	for _, n := range app.Unlisted { // a tenant name: safe to print
		bad++
		fmt.Fprintf(stderr, "anarchy check: tenant file %s: not in the tenant list, no page\n", n)
	}
	for _, n := range app.BadFiles { // untrusted file names: quoted, ASCII only
		bad++
		fmt.Fprintf(stderr, "anarchy check: tenant file %+q: file name is not a tenant name\n", n)
	}
	if bad > 0 {
		return fail(fmt.Errorf("%d of %d tenants and files failed", bad, len(app.Tenants)+len(app.Adding)+len(app.Unlisted)+len(app.BadFiles)))
	}
	fmt.Fprintf(stdout, "anarchy check: ok (%d tenants)\n", len(app.Tenants))
	return exitOK
}

// checkSize prints a busy calendar above the size guideline (design
// 3.17). It reads with the normal cap: a cold calendar is not counted and
// the line says to run warm. After one read was cut (cut), it reads no
// more (the cold cache rule of 3.16): cold reads would pile up in Radicale
// while check holds core's lock. Neither is a failure: the guideline is
// not enforced. It returns whether a read was cut.
func checkSize(ctx context.Context, cal any, tenant, busy string, cut bool, stdout io.Writer) bool {
	c, ok := cal.(counter)
	if !ok {
		return cut
	}
	if cut {
		fmt.Fprintf(stdout, "anarchy check: tenant %s: busy calendar not counted (an earlier read was cut); after `anarchyctl warm` it is\n", tenant)
		return cut
	}
	n, err := c.Count(ctx, strings.Split(busy, "/"))
	if err != nil {
		fmt.Fprintf(stdout, "anarchy check: tenant %s: busy calendar not counted (%v); after `anarchyctl warm --tenant %s` it is\n", tenant, err, tenant)
		return errors.Is(err, caldav.ErrCut)
	}
	sizeWarning(stdout, "anarchy check", tenant, n)
	return false
}

// waitLock takes core's lock, waiting for a running core to finish.
func waitLock(ctx context.Context, path string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		unlock, err := core.Lock(path)
		if !errors.Is(err, core.ErrLocked) {
			return unlock, err
		}
		if time.Now().After(deadline) {
			return nil, errors.New("core's lock is still held")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockRetry):
		}
	}
}
