// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/coreapp"
	"github.com/al-maisan/anarchy/internal/keys"
)

// runCancel is `anarchy cancel --request <id>` (design 3.16): the operator
// cancels one booking, under core's lock, by the rule of a cancel link
// (booked, before the start), as a host cancel. It refuses during a clock
// pause (its "before the start" needs a sane clock) and for a tenant whose
// settings do not load (core would not act on it). It only writes
// cancelling; core's next turn of the tenant removes the event and sends
// the mails. Started by root through anarchyctl, as anarchy-core.
func runCancel(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "--request" || !keys.ValidRequestID(args[1]) {
		fmt.Fprintln(stderr, "usage: anarchy cancel --request <request id>")
		return exitUsage
	}
	id := args[1]
	return withLock("cancel", stderr, func(state string) error {
		creds := os.Getenv("CREDENTIALS_DIRECTORY")
		if !filepath.IsAbs(creds) {
			return errors.New("CREDENTIALS_DIRECTORY must be an absolute path")
		}
		now := time.Now()
		switch ok, err := core.ClockOK(state, now); {
		case err != nil:
			return fmt.Errorf("clock record: %w", err)
		case !ok:
			return errors.New("core is paused for a clock step: check the clock, then `anarchyctl resume --accept-clock`")
		}
		app, err := loadCore(state, creds)
		if err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		t, store, err := findRequest(state, app.Tenants, id)
		if err != nil {
			return err
		}
		if t.Err != nil {
			return fmt.Errorf("tenant %s: its settings do not load, fix them first: %v", t.Name, t.Err)
		}
		m := booking.Machine{T: t.Book, Store: store, Now: func() time.Time { return now }}
		if err := m.CancelRequest(id); err != nil {
			return fmt.Errorf("tenant %s: %w", t.Name, err)
		}
		fmt.Fprintf(stdout, "anarchy cancel: tenant %s: cancelling; core's next turn of the tenant removes the event and mails the guest and the tenant\n", t.Name)
		return nil
	})
}

// findRequest finds the one tenant whose state holds the request.
func findRequest(state string, ts []*coreapp.Tenant, id string) (*coreapp.Tenant, *core.Store, error) {
	var t *coreapp.Tenant
	var store *core.Store
	for _, x := range ts {
		s, err := core.OpenStore(state, x.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("tenant %s: %w", x.Name, err)
		}
		switch _, err := s.Load(id); {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("tenant %s: %w", x.Name, err)
		case t != nil:
			return nil, nil, errors.New("the request ID is in more than one tenant")
		}
		t, store = x, s
	}
	if t == nil {
		return nil, nil, errors.New("no tenant has this request")
	}
	return t, store, nil
}
