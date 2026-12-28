// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Killed runs (design 3.16): before each turn core writes the marker
// "working on <name>" and removes it when the turn ends. A run stopped by
// its time limit, a crash or the OOM killer leaves it; the next run turns
// it into a hold record for that tenant. A hold ends when the same boot
// shows HoldFor or more elapsed, or at once when the boot differs. No wall
// clock is used, so a clock jump can neither stretch nor cut it.
const (
	HoldFor    = time.Hour
	markerFile = "working"
	holdFile   = "hold.json"
	maxMarker  = 64
	maxHold    = 256
)

// Boot is the boot a run is in: the kernel's boot ID (32 lowercase hex
// characters; the unit passes systemd's %b, since the sandbox hides
// /proc/sys) and the time since boot, suspend included (CLOCK_BOOTTIME).
type Boot struct {
	ID string
	Up time.Duration
}

var bootIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// NewBoot checks the boot ID and reads CLOCK_BOOTTIME.
func NewBoot(id string) (Boot, error) {
	if !bootIDRe.MatchString(id) {
		return Boot{}, errors.New("boot ID: want 32 lowercase hex characters (the unit sets ANARCHY_BOOT_ID=%b)")
	}
	up, err := bootTime()
	if err != nil {
		return Boot{}, fmt.Errorf("CLOCK_BOOTTIME: %w", err)
	}
	return Boot{ID: id, Up: up}, nil
}

// ErrBadMarker: the marker file does not hold a tenant name. It is
// removed; there is no tenant to hold.
var ErrBadMarker = errors.New("marker of a killed run without a tenant name: removed")

// TakeMarker hands the tenant of the marker a killed run left to hold,
// then removes the marker; a failing hold keeps it, for the next run. It
// returns the tenant's name, or "" when there is none.
func TakeMarker(stateDir string, hold func(tenant string) error) (string, error) {
	b, err := readCapped(filepath.Join(stateDir, markerFile), maxMarker)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !tenantRe.Match(b) {
		if rerr := removeMarker(stateDir); rerr != nil {
			return "", rerr
		}
		return "", ErrBadMarker
	}
	if err := hold(string(b)); err != nil {
		return "", err
	}
	return string(b), removeMarker(stateDir)
}

func writeMarker(stateDir, tenant string) error {
	return writeAtomic(stateDir, markerFile, []byte(tenant))
}

// removeMarker removes the marker, if any, durably.
func removeMarker(stateDir string) error {
	err := os.Remove(filepath.Join(stateDir, markerFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDir(stateDir)
}

type holdRecord struct {
	BootID string `json:"boot_id"`
	UpMS   int64  `json:"up_ms"`
}

// PutHold starts a hold of a tenant at boot b (one small file per tenant).
func PutHold(stateDir, tenant string, b Boot) error {
	if !tenantRe.MatchString(tenant) {
		return errors.New("hold: not a tenant name")
	}
	data, err := json.Marshal(holdRecord{BootID: b.ID, UpMS: b.Up.Milliseconds()})
	if err != nil {
		return err
	}
	dir := filepath.Join(stateDir, "tenants", tenant)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(dir, holdFile, data)
}

// Held reports whether a tenant is on hold at boot b; ended is true when
// a hold ended now (its record is removed). A record that does not parse,
// or that shows the same boot going back, starts the hold again at b (fail
// closed: it still ends within HoldFor).
func Held(stateDir, tenant string, b Boot) (held, ended bool, err error) {
	if !tenantRe.MatchString(tenant) {
		return false, false, errors.New("hold: not a tenant name")
	}
	dir := filepath.Join(stateDir, "tenants", tenant)
	data, err := readCapped(filepath.Join(dir, holdFile), maxHold)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	var r holdRecord
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err != nil || d.Decode(&r) != nil || !bootIDRe.MatchString(r.BootID) || r.UpMS < 0 ||
		(r.BootID == b.ID && b.Up < time.Duration(r.UpMS)*time.Millisecond) {
		return true, false, PutHold(stateDir, tenant, b)
	}
	if r.BootID == b.ID && b.Up-time.Duration(r.UpMS)*time.Millisecond < HoldFor {
		return true, false, nil
	}
	if err := os.Remove(filepath.Join(dir, holdFile)); err != nil {
		return true, false, err
	}
	return false, true, syncDir(dir)
}
