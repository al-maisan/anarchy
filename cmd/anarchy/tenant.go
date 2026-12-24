// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/coreapp"
)

// runTenant is `anarchy tenant pause <tenant>` and `anarchy tenant resume
// <tenant>` (design 3.13, 3.18): the operator's pause of one page, reason
// manual. New bookings go off, cancel and reschedule still work; core's
// next run tells the api. Under core's lock, without waiting for it; a
// tenant whose settings do not load is refused (its page is off anyway).
// Started by root through anarchyctl, as anarchy-core.
func runTenant(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "pause" && args[0] != "resume" || !config.ValidTenantName(args[1]) {
		fmt.Fprintln(stderr, "usage: anarchy tenant pause|resume <tenant>")
		return exitUsage
	}
	verb, name := args[0], args[1] // the name is [a-z0-9-] only: safe to print
	return withLock("tenant "+verb, stderr, func(state string) error {
		app, err := cliCore(state)
		if err != nil {
			return err
		}
		changed, err := app.SetManual(name, verb == "pause")
		if err != nil {
			return fmt.Errorf("tenant %s: %w", name, err)
		}
		switch {
		case verb == "pause" && changed:
			fmt.Fprintf(stdout, "anarchy tenant pause: tenant %s: paused (manual); core's next run turns new bookings off, cancel and reschedule still work\n", name)
		case verb == "pause":
			fmt.Fprintf(stdout, "anarchy tenant pause: tenant %s: already paused (manual), nothing changed\n", name)
		case changed:
			fmt.Fprintf(stdout, "anarchy tenant resume: tenant %s: manual pause cleared; core's next run turns new bookings on unless another pause reason holds\n", name)
		default:
			fmt.Fprintf(stdout, "anarchy tenant resume: tenant %s: no manual pause was on, nothing changed\n", name)
		}
		return nil
	})
}

// cliCore loads core's config and credentials for an operator command.
func cliCore(state string) (*coreapp.App, error) {
	creds := os.Getenv("CREDENTIALS_DIRECTORY")
	if !filepath.IsAbs(creds) {
		return nil, errors.New("CREDENTIALS_DIRECTORY must be an absolute path")
	}
	app, err := loadCore(state, creds)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	return app, nil
}
