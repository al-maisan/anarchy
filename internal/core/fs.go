// SPDX-License-Identifier: AGPL-3.0-or-later

// Package core is anarchy-core's run engine (design 3.5, 3.16): the file
// lock, the four phases in their fixed order and time budget, intake of
// inbox entries, and durable request state. What a request goes through
// (the booking state machine) is plugged in by the caller.
package core

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/al-maisan/anarchy/internal/syncapi"
)

// writeAtomic writes data to dir/name durably: a temp file in the same
// directory, fsync, rename, fsync of the directory (design 3.5).
func writeAtomic(dir, name string, data []byte) error { return WriteAtomic(dir, name, data, 0o600, -1) }

// WriteAtomic writes dir/name durably as writeAtomic does, with the given
// mode and group (gid -1 keeps the process's group); the temp file has
// them before any byte is written. With gid -1 it makes no chown call:
// core's sandbox denies @chown (design 3.12).
func WriteAtomic(dir, name string, data []byte, mode os.FileMode, gid int) error {
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	if gid >= 0 {
		err = tmp.Chown(-1, gid)
	}
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp.Name()) // err is returned; RemoveTemp clears what stays
		return err
	}
	return syncDir(dir)
}

// tempRe is the name writeAtomic gives its temp files (os.CreateTemp puts
// decimal digits in place of the "*").
var tempRe = regexp.MustCompile(`^\..+\.tmp-[0-9]+$`)

// RemoveTemp deletes the temp files a killed run left in the state
// directory (design 3.5: they would use up the small state filesystem).
// Call it at the start of a run, under the lock, before anything writes.
// Only regular files with writeAtomic's name are removed; symlinks are not
// followed.
func RemoveTemp(stateDir string) (int, error) {
	n := 0
	err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && tempRe.MatchString(d.Name()) {
			if err := os.Remove(path); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// readCapped reads a regular file (not a symlink) of at most max bytes.
func readCapped(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", filepath.Base(path))
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s: larger than %d bytes", filepath.Base(path), max)
	}
	return b, nil
}

// ErrLocked: another run (or a CLI command) holds the lock.
var ErrLocked = errors.New("core lock held")

// Lock takes the core lock (an exclusive flock on path) without waiting
// (design 3.5, 3.9). The returned function releases it.
func Lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // no lock was taken; err is returned
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) // the Close below releases it too
		_ = f.Close()                                   // nothing was written; the lock ends with the process at the latest
	}, nil
}

// Caps of core's small state files of other parts (internal/coreapp): a
// tenant's slot state (its slots plus a few fields), the run state, the
// never-mail list (kept for ever; about 60,000 entries) and the day's
// service-wide count of confirm mails per address (about 14,000 entries).
const (
	MaxTenantState = syncapi.MaxPublic + 4<<10
	MaxRunState    = 4 << 10
	MaxNoMailList  = 4 << 20
	MaxAddrDay     = 1 << 20
)

// WriteTenantState writes <state>/tenants/<name>/core.json durably.
func WriteTenantState(stateDir, tenant string, b []byte) error {
	if !tenantRe.MatchString(tenant) || len(b) > MaxTenantState {
		return errors.New("tenant state: bad name or too large")
	}
	dir := filepath.Join(stateDir, "tenants", tenant)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(dir, "core.json", b)
}

// ReadTenantState reads it; a missing file is os.ErrNotExist.
func ReadTenantState(stateDir, tenant string) ([]byte, error) {
	if !tenantRe.MatchString(tenant) {
		return nil, errors.New("tenant state: bad name")
	}
	return readCapped(filepath.Join(stateDir, "tenants", tenant, "core.json"), MaxTenantState)
}

// RequestDirs lists the tenant names under <state>/tenants that have a
// requests directory (also of tenants no longer configured), sorted. A
// symlink or a name that is not a tenant name is skipped.
func RequestDirs(stateDir string) ([]string, error) {
	es, err := os.ReadDir(filepath.Join(stateDir, "tenants"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range es {
		if !e.IsDir() || !tenantRe.MatchString(e.Name()) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(stateDir, "tenants", e.Name(), "requests")); err == nil && fi.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// WriteRunState writes <state>/run.json durably.
func WriteRunState(stateDir string, b []byte) error {
	if len(b) > MaxRunState {
		return errors.New("run state too large")
	}
	return writeAtomic(stateDir, "run.json", b)
}

// ReadRunState reads it; a missing file is os.ErrNotExist.
func ReadRunState(stateDir string) ([]byte, error) {
	return readCapped(filepath.Join(stateDir, "run.json"), MaxRunState)
}

// WriteNoMailList writes <state>/nomail.json durably.
func WriteNoMailList(stateDir string, b []byte) error {
	if len(b) > MaxNoMailList {
		return errors.New("never-mail list too large")
	}
	return writeAtomic(stateDir, "nomail.json", b)
}

// ReadNoMailList reads it; a missing file is os.ErrNotExist.
func ReadNoMailList(stateDir string) ([]byte, error) {
	return readCapped(filepath.Join(stateDir, "nomail.json"), MaxNoMailList)
}

// WriteAddrDay writes <state>/addr-day.json durably.
func WriteAddrDay(stateDir string, b []byte) error {
	if len(b) > MaxAddrDay {
		return errors.New("address count too large")
	}
	return writeAtomic(stateDir, "addr-day.json", b)
}

// ReadAddrDay reads it; a missing file is os.ErrNotExist.
func ReadAddrDay(stateDir string) ([]byte, error) {
	return readCapped(filepath.Join(stateDir, "addr-day.json"), MaxAddrDay)
}
