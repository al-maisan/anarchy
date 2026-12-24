// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ClockJump is how far "now" may be after the last run (design 3.13): a
// host that was off longer comes back paused until the operator checked
// the clock.
const ClockJump = 3 * 24 * time.Hour

// MaxClockState caps clock.json.
const MaxClockState = 256

// clockState is <state>/clock.json: the time of the last run that saw a
// sane clock, and whether a step was seen since (it stays until
// `anarchy resume --accept-clock`).
type clockState struct {
	LastMS  int64 `json:"last_ms"`
	Stepped bool  `json:"stepped"`
}

func readClock(stateDir string) (*clockState, error) {
	b, err := readCapped(filepath.Join(stateDir, "clock.json"), MaxClockState)
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var c clockState
	if d.Decode(&c) != nil || c.LastMS <= 0 {
		return nil, errors.New("clock.json is malformed")
	}
	return &c, nil
}

func writeClock(stateDir string, c *clockState) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return writeAtomic(stateDir, "clock.json", b)
}

// CheckClock is the clock guard of design 3.13, called at the start of a
// run under the lock. It reports false when "now" is before the last run
// or more than ClockJump after it, or when such a step was seen before and
// not yet accepted: then the run changes nothing (no intake, no turns, no
// clean-up, no mail) and the tenants are paused with reason "clock". The
// time of the last run is kept as it was, so the step stays visible. A
// sane run moves it to now. The first run ever starts the record. A
// broken record is an error, never a silent reset.
func CheckClock(stateDir string, now time.Time) (bool, error) {
	c, err := readClock(stateDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return true, writeClock(stateDir, &clockState{LastMS: now.UnixMilli()})
	case err != nil:
		return false, err
	}
	if !c.sane(now) {
		if !c.Stepped {
			c.Stepped = true
			if err := writeClock(stateDir, c); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	return true, writeClock(stateDir, &clockState{LastMS: now.UnixMilli()})
}

// sane: no step seen before, and now is not before the last run nor more
// than ClockJump after it.
func (c *clockState) sane(now time.Time) bool {
	last := time.UnixMilli(c.LastMS)
	return !c.Stepped && !now.Before(last) && now.Sub(last) <= ClockJump
}

// ClockOK is CheckClock without the write, for an operator command that
// acts on "now" under the lock: it reports false during a clock pause or
// when now would start one. A missing record (core never ran) is an
// error, like a broken one.
func ClockOK(stateDir string, now time.Time) (bool, error) {
	c, err := readClock(stateDir)
	if err != nil {
		return false, err
	}
	return c.sane(now), nil
}

// AcceptClock ends a clock pause (`anarchy resume --accept-clock`): the
// operator checked the clock, so now becomes the time of the last run.
// It reports whether a pause was on. A broken record is replaced too: this
// is the operator's explicit step.
func AcceptClock(stateDir string, now time.Time) (bool, error) {
	c, err := readClock(stateDir)
	was := err == nil && c.Stepped
	return was, writeClock(stateDir, &clockState{LastMS: now.UnixMilli()})
}
