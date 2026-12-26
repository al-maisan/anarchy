// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
)

// defaultState is the core unit's StateDirectory= (examples/systemd).
const defaultState = "/var/lib/anarchy"

// cliState is the state directory for the operator commands that change
// core's state: $STATE_DIRECTORY if set, else the unit's default. It must
// be a real directory owned by the caller, so files written here stay
// readable by core; root runs these commands through anarchyctl, which
// runs them as anarchy-core (design 3.12, 3.13).
func cliState() (string, error) {
	dir := os.Getenv("STATE_DIRECTORY")
	if dir == "" {
		dir = defaultState
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("STATE_DIRECTORY must be an absolute path")
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok {
		return "", fmt.Errorf("%s: not a directory", dir)
	}
	if int(st.Uid) != os.Geteuid() {
		return "", fmt.Errorf("%s belongs to another user: run this through anarchyctl", dir)
	}
	return dir, nil
}

// withLock runs f under core's lock; a held lock is an error here (a run
// is working: try again in a minute).
func withLock(name string, stderr io.Writer, f func(state string) error) int {
	state, err := cliState()
	if err == nil {
		var unlock func()
		if unlock, err = core.Lock(filepath.Join(state, "lock")); err == nil {
			err = f(state)
			unlock()
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "anarchy %s: %v\n", name, err)
		return 1
	}
	return exitOK
}

// runResume is `anarchy resume --accept-clock` (design 3.13): after the
// operator checked the host's clock, it ends the clock pause.
func runResume(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "--accept-clock" {
		fmt.Fprintln(stderr, "usage: anarchy resume --accept-clock")
		return exitUsage
	}
	return withLock("resume", stderr, func(state string) error {
		was, err := core.AcceptClock(state, time.Now())
		if err != nil {
			return err
		}
		if was {
			fmt.Fprintln(stdout, "anarchy resume: clock accepted, the next run works again")
		} else {
			fmt.Fprintln(stdout, "anarchy resume: no clock pause was on; the clock record now starts at this time")
		}
		return nil
	})
}

// runMigrate is `anarchy migrate --copy-to <dir>` (design 3.5): it upgrades
// older request state files, after copying them to <dir>, a new directory
// directly in migrateDir (symlinks resolved), and never in the state
// directory or a private temp directory. The copies hold guest data:
// delete them once the new build works.
func runMigrate(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "--copy-to" || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(stderr, "usage: anarchy migrate --copy-to "+migrateDir+"/<new directory>")
		return exitUsage
	}
	arg := filepath.Clean(args[1])
	return withLock("migrate", stderr, func(state string) error {
		root, err := copyPlace()
		if err != nil {
			return err
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(arg))
		if err != nil || parent != root {
			return fmt.Errorf("the copy directory must be a new directory directly in %s", migrateDir)
		}
		stateReal, err := filepath.EvalSymlinks(state)
		if err != nil {
			return err
		}
		to := filepath.Join(parent, filepath.Base(arg))
		if within(stateReal, to) {
			return errors.New("the copy directory must be outside the state directory")
		}
		for _, tmp := range privateDirs {
			if real, err := filepath.EvalSymlinks(tmp); within(tmp, to) || err == nil && within(real, to) {
				return fmt.Errorf("the copy directory must not be under %s: the core sandbox makes it private, so the copies vanish when the unit stops", tmp)
			}
		}
		rep, err := core.Migrate(state, to, core.Steps)
		if err != nil {
			return err
		}
		if rep.Migrated == 0 {
			fmt.Fprintf(stdout, "anarchy migrate: %d request files checked, all current (state version %d)\n", rep.Checked, core.StateVersion)
			return nil
		}
		fmt.Fprintf(stdout, "anarchy migrate: %d of %d request files upgraded to state version %d; the old ones are in %s (guest data: delete them once the new build works)\n",
			rep.Migrated, rep.Checked, core.StateVersion, to)
		return nil
	})
}

// migrateDir is the one place for migrate's copies (design 3.5): root
// makes it (examples/tmpfiles.d), outside the state's filesystem, and
// anarchyctl makes it writable for migrate only.
var migrateDir = "/var/lib/anarchy-migrate"

// copyPlace checks the copy place (it holds guest data): a real directory,
// not a symlink, of this user, mode 0700, as examples/tmpfiles.d makes it.
// It returns its path with symlinks in its parents resolved.
func copyPlace() (string, error) {
	bad := fmt.Errorf("the copy place %s must be a directory of this user with mode 0700, not a symlink", migrateDir)
	fi, err := os.Lstat(migrateDir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", bad, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm() != 0o700 {
		return "", bad
	}
	return filepath.EvalSymlinks(migrateDir)
}

// privateDirs are private to the core sandbox (PrivateTmp=, PrivateDevices=
// in examples/systemd), so nothing written there outlives the unit.
var privateDirs = []string{"/tmp", "/var/tmp", "/dev/shm"}

// within reports whether path is dir or below it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}
