// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The clock guard of design 3.13: a step back, or more than 3 days
// forward, pauses; the pause stays until it is accepted; the record keeps
// the last sane time.
func TestClockGuard(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	check := func(now time.Time, want bool) {
		t.Helper()
		ok, err := CheckClock(dir, now)
		if err != nil || ok != want {
			t.Fatalf("CheckClock(%v) = %v, %v; want %v", now, ok, err, want)
		}
	}
	check(t0, true) // the first run starts the record
	check(t0.Add(ClockJump), true)
	t1 := t0.Add(ClockJump)
	check(t1.Add(-time.Millisecond), false) // a step back
	check(t1.Add(time.Minute), false)       // stays paused, even with a sane clock
	c, err := readClock(dir)
	if err != nil || c.LastMS != t1.UnixMilli() || !c.Stepped {
		t.Fatalf("record after the step: %+v %v", c, err)
	}
	if was, err := AcceptClock(dir, t1.Add(2*time.Minute)); err != nil || !was {
		t.Fatalf("accept: %v %v", was, err)
	}
	check(t1.Add(3*time.Minute), true)
	t2 := t1.Add(3 * time.Minute)
	check(t2.Add(ClockJump+time.Millisecond), false) // more than 3 days forward
	if was, err := AcceptClock(dir, t2); err != nil || !was {
		t.Fatalf("accept: %v %v", was, err)
	}
	check(t2, true)
}

// A broken or planted clock record stops the run instead of being reset
// silently; accepting the clock replaces it.
func TestClockRecordRefused(t *testing.T) {
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	for name, plant := range map[string]func(p string) error{
		"malformed": func(p string) error { return os.WriteFile(p, []byte(`{"last_ms":"x"}`), 0o600) },
		"zero":      func(p string) error { return os.WriteFile(p, []byte(`{"last_ms":0,"stepped":false}`), 0o600) },
		"unknown":   func(p string) error { return os.WriteFile(p, []byte(`{"last_ms":1,"stepped":false,"x":1}`), 0o600) },
		"too large": func(p string) error { return os.WriteFile(p, bytes.Repeat([]byte(" "), MaxClockState+1), 0o600) },
		"symlink": func(p string) error {
			os.WriteFile(p+".real", []byte(`{"last_ms":1,"stepped":false}`), 0o600)
			return os.Symlink(p+".real", p)
		},
	} {
		dir := t.TempDir()
		p := filepath.Join(dir, "clock.json")
		if err := plant(p); err != nil {
			t.Fatal(err)
		}
		if ok, err := CheckClock(dir, now); err == nil || ok {
			t.Errorf("%s: CheckClock = %v, %v; want an error", name, ok, err)
		}
		if _, err := AcceptClock(dir, now); err != nil {
			t.Errorf("%s: accept: %v", name, err)
		}
		if ok, err := CheckClock(dir, now.Add(time.Minute)); err != nil || !ok {
			t.Errorf("%s: after accept: %v %v", name, ok, err)
		}
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: clock.json is not a regular file after accept", name)
		}
	}
}

const reqID = "0f8fad5b-d9cb-469f-a165-70867728950e"

// Delete removes only a regular request file; a symlink is refused and its
// target stays.
func TestStoreDelete(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir, "anna-k7q2x9")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(&Request{ID: reqID, Epoch: 1, State: "new", IntakeMS: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("../core"); err == nil || !strings.Contains(err.Error(), "not a request ID") {
		t.Errorf("bad ID: %v", err)
	}
	if err := s.Delete(reqID); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.IDs(); len(ids) != 0 {
		t.Errorf("left: %v", ids)
	}
	target := filepath.Join(dir, "precious")
	os.WriteFile(target, []byte("x"), 0o600)
	if err := os.Symlink(target, filepath.Join(s.dir, reqID+".json")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(reqID); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlink: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Error("the symlink's target is gone")
	}
	if err := s.Delete("1b4e28ba-2fa1-41d2-883f-0016d3cca427"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

// The unusable log loses its lines older than 30 days also when nothing
// new comes; a log with nothing old is not rewritten.
func TestPruneUnusable(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 3, 31, 12, 0, 0, 0, time.UTC)
	in, err := NewIntake(dir, func(string) bool { return true }, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := in.PruneUnusable(); err != nil {
		t.Fatalf("no log: %v", err)
	}
	p := filepath.Join(dir, "unusable.log")
	old := now.Add(-unusableFor).Format(time.RFC3339) + " malformed aa\n"
	fresh := now.Add(-unusableFor+time.Second).Format(time.RFC3339) + " unknown_tenant bb\n"
	os.WriteFile(p, []byte(old+fresh), 0o600)
	if err := in.PruneUnusable(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != fresh {
		t.Fatalf("after prune: %q", b)
	}
	fi1, _ := os.Stat(p)
	if err := in.PruneUnusable(); err != nil {
		t.Fatal(err)
	}
	if fi2, _ := os.Stat(p); !os.SameFile(fi1, fi2) {
		t.Error("a log with nothing old was rewritten")
	}
	now = now.Add(time.Minute)
	if err := in.PruneUnusable(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); len(b) != 0 {
		t.Fatalf("all old: %q", b)
	}
	fi3, _ := os.Stat(p)
	if err := in.PruneUnusable(); err != nil {
		t.Fatal(err)
	}
	if fi4, _ := os.Stat(p); !os.SameFile(fi3, fi4) {
		t.Error("an empty log was rewritten")
	}
}

// ClockOK reads the guard without writing: no record is an error; a step
// back, a jump forward and a pause seen before report false, and the
// record is left as it was.
func TestClockOK(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	if ok, err := ClockOK(dir, t0); err == nil || ok {
		t.Fatalf("no record: %v %v", ok, err)
	}
	CheckClock(dir, t0)
	before, _ := os.ReadFile(filepath.Join(dir, "clock.json"))
	for _, c := range []struct {
		now  time.Time
		want bool
	}{{t0, true}, {t0.Add(ClockJump), true}, {t0.Add(-time.Millisecond), false}, {t0.Add(ClockJump + time.Millisecond), false}} {
		if ok, err := ClockOK(dir, c.now); err != nil || ok != c.want {
			t.Errorf("ClockOK(%v) = %v, %v; want %v", c.now, ok, err, c.want)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(dir, "clock.json")); !bytes.Equal(before, after) {
		t.Error("ClockOK wrote the record")
	}
	CheckClock(dir, t0.Add(-time.Hour)) // a step: paused until accepted
	if ok, err := ClockOK(dir, t0.Add(time.Minute)); err != nil || ok {
		t.Errorf("during a pause: %v %v", ok, err)
	}
}
