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
	"github.com/al-maisan/anarchy/internal/coreapp"
)

// warmLimit bounds one collection read of warm: a cold collection of
// 5,000 events takes about a minute on the measured host (design 3.17).
const warmLimit = 15 * time.Minute

// counter is what warm and check need of a tenant's CalDAV client.
type counter interface {
	Count(ctx context.Context, segs []string) (int, error)
}

// runWarm is `anarchy warm [--tenant <name>]` (design 3.17): it reads the
// busy calendar and the bookings of each tenant (or of one) as its
// service user, one after the other, each with a long limit, so that
// Radicale's cache is warm again (after a restore or an upgrade of
// Radicale or vobject). It counts the items and names the busy calendars
// above the size guideline. It takes no lock: while it runs, core's reads
// wait and are cut, and pages go stale (accepted). A failed read exits 1.
func runWarm(args []string, stdout, stderr io.Writer) int {
	name := ""
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--tenant":
		name = args[1]
	default:
		fmt.Fprintln(stderr, "usage: anarchy warm [--tenant <name>]")
		return exitUsage
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, "anarchy warm:", err)
		return 1
	}
	state, creds := os.Getenv("STATE_DIRECTORY"), os.Getenv("CREDENTIALS_DIRECTORY")
	if !filepath.IsAbs(state) || strings.Contains(state, ":") || !filepath.IsAbs(creds) {
		return fail(errors.New("STATE_DIRECTORY (one path) and CREDENTIALS_DIRECTORY must be absolute paths"))
	}
	app, err := loadCore(state, creds)
	if err != nil {
		return fail(fmt.Errorf("settings: %w", err))
	}
	ts := app.Tenants
	if name != "" {
		ts = nil
		for _, t := range app.Tenants {
			if t.Name == name {
				ts = []*coreapp.Tenant{t}
			}
		}
		if ts == nil {
			return fail(errors.New("--tenant: not a configured tenant"))
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	bad := 0
	for _, t := range ts {
		if ctx.Err() != nil {
			return fail(errors.New("stopped"))
		}
		if err := warmTenant(ctx, t, stdout); err != nil {
			bad++
			fmt.Fprintf(stderr, "anarchy warm: tenant %s: %v\n", t.Name, err)
		}
	}
	if bad > 0 {
		return fail(fmt.Errorf("%d of %d tenants not warmed", bad, len(ts)))
	}
	fmt.Fprintf(stdout, "anarchy warm: ok (%d tenants)\n", len(ts))
	return exitOK
}

// warmTenant reads one tenant's two collections with warmLimit each.
func warmTenant(ctx context.Context, t *coreapp.Tenant, stdout io.Writer) error {
	if t.Err != nil {
		return fmt.Errorf("settings do not load: %w", t.Err)
	}
	c, ok := t.Cal.(*caldav.Client)
	if !ok {
		return errors.New("no CalDAV client")
	}
	c = c.WithLimit(warmLimit)
	busy, err := c.Count(ctx, strings.Split(t.Book.Busy, "/"))
	if err != nil {
		return fmt.Errorf("busy calendar: %w", err)
	}
	bookings, err := c.Count(ctx, strings.Split(t.Book.Bookings, "/"))
	if err != nil {
		return fmt.Errorf("bookings: %w", err)
	}
	fmt.Fprintf(stdout, "anarchy warm: tenant %s: busy calendar %d items, bookings %d items\n", t.Name, busy, bookings)
	sizeWarning(stdout, "anarchy warm", t.Name, busy)
	return nil
}

// sizeWarning names a busy calendar above the size guideline.
func sizeWarning(w io.Writer, who, tenant string, n int) {
	if n > caldav.SizeGuideline {
		fmt.Fprintf(w, "%s: tenant %s: the busy calendar holds %d items, above the guideline of %d: a read can pass its cap while a phone syncs; use a smaller calendar as busy calendar or delete old events (design 3.17)\n",
			who, tenant, n, caldav.SizeGuideline)
	}
}

var _ counter = (*caldav.Client)(nil)
