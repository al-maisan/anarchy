// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
)

func stateEnv(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATE_DIRECTORY", dir)
	return dir
}

// resume --accept-clock ends a clock pause, under the lock.
func TestResumeAcceptClock(t *testing.T) {
	dir := stateEnv(t)
	now := time.Now()
	core.CheckClock(dir, now.Add(-4*24*time.Hour))
	if ok, _ := core.CheckClock(dir, now); ok {
		t.Fatal("no clock pause set up")
	}
	var out, errb bytes.Buffer
	if code := runResume([]string{"--accept-clock"}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "clock accepted") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if ok, err := core.CheckClock(dir, time.Now()); !ok || err != nil {
		t.Fatalf("still paused: %v", err)
	}
	unlock, err := core.Lock(filepath.Join(dir, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	errb.Reset()
	if code := runResume([]string{"--accept-clock"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "lock held") {
		t.Errorf("under a held lock: code %d, err %q", code, errb.String())
	}
}

// The operator commands refuse bad arguments and a state directory that
// is a symlink or not absolute.
func TestStateCommandsRefused(t *testing.T) {
	var out, errb bytes.Buffer
	for _, args := range [][]string{nil, {"--accept"}, {"--accept-clock", "x"}} {
		if code := runResume(args, &out, &errb); code != exitUsage {
			t.Errorf("resume %q: code %d", args, code)
		}
	}
	for _, args := range [][]string{nil, {"--copy-to"}, {"--copy-to", "rel"}, {"--copy", "/x"}, {"--copy-to", "/x", "y"}} {
		if code := runMigrate(args, &out, &errb); code != exitUsage {
			t.Errorf("migrate %q: code %d", args, code)
		}
	}
	dir := stateEnv(t)
	link := filepath.Join(filepath.Dir(dir), "link")
	os.Symlink(dir, link)
	t.Setenv("STATE_DIRECTORY", link)
	errb.Reset()
	if code := runResume([]string{"--accept-clock"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "not a directory") {
		t.Errorf("symlinked state: code %d, err %q", code, errb.String())
	}
	t.Setenv("STATE_DIRECTORY", "rel/state")
	errb.Reset()
	if code := runResume([]string{"--accept-clock"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "absolute") {
		t.Errorf("relative state: code %d, err %q", code, errb.String())
	}
}

// setPlace points migrateDir at dir for the test.
func setPlace(t *testing.T, dir string) {
	t.Helper()
	old := migrateDir
	migrateDir = dir
	t.Cleanup(func() { migrateDir = old })
}

// place makes a copy place as tmpfiles does (0700, this user) and uses it.
func place(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	setPlace(t, dir)
	return dir
}

// migrate refuses a copy directory inside the state directory, also when
// the copy place itself lies there; with all files current it changes
// nothing and makes no copy directory.
func TestMigrateCommand(t *testing.T) {
	dir := stateEnv(t)
	p := place(t, filepath.Join(dir, "place"))
	var out, errb bytes.Buffer
	if code := runMigrate([]string{"--copy-to", filepath.Join(p, "copy")}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "outside the state directory") {
		t.Errorf("inside: code %d, err %q", code, errb.String())
	}
	defer func(old []string) { privateDirs = old }(privateDirs)
	privateDirs = nil // the test's directories lie under /tmp
	s, _ := core.OpenStore(dir, "anna-k7q2x9")
	s.Save(&core.Request{ID: "0f8fad5b-d9cb-469f-a165-70867728950e", Epoch: 1, State: "new", IntakeMS: 1})
	p = place(t, filepath.Join(t.TempDir(), "place"))
	copyTo := filepath.Join(p, "copy")
	out.Reset()
	if code := runMigrate([]string{"--copy-to", copyTo}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "1 request files checked, all current") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(copyTo); err == nil {
		t.Error("a copy directory with nothing to copy")
	}
}

// migrate refuses a copy directory under a directory that the core
// sandbox makes private (its copies would vanish with the unit), also
// when that directory is reached through a symlink, a trailing slash or
// "..".
func TestMigratePrivateDirs(t *testing.T) {
	if !slices.Equal(privateDirs, []string{"/tmp", "/var/tmp", "/dev/shm"}) {
		t.Fatalf("private dirs %v", privateDirs)
	}
	stateEnv(t)
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	p := place(t, filepath.Join(priv, "place"))
	link := filepath.Join(base, "link")
	os.Symlink(priv, link)
	defer func(old []string) { privateDirs = old }(privateDirs)
	var out, errb bytes.Buffer
	for _, pd := range []string{priv, link, priv + "/"} {
		privateDirs = []string{pd}
		for _, to := range []string{filepath.Join(p, "x"), filepath.Join(p, "x") + "/", filepath.Join(p, "a", "..", "x")} {
			errb.Reset()
			if code := runMigrate([]string{"--copy-to", to}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "copies vanish") {
				t.Errorf("private %s, %s: code %d, err %q", pd, to, code, errb.String())
			}
		}
	}
}

// migrate writes its copies only to a new directory directly in the copy
// place (design 3.5, #133). The place must be a real directory of this
// user with mode 0700 (not missing, not a symlink, not another mode); the
// copy directory anywhere else (the status export, a sibling, nested,
// escaping, a symlink out of the place, the place itself) is refused with
// its rule before anything is read. Then a real migrate works.
func TestMigrateCopyPlace(t *testing.T) {
	if migrateDir != "/var/lib/anarchy-migrate" {
		t.Fatalf("copy place %s", migrateDir)
	}
	dir := stateEnv(t)
	base := t.TempDir()
	var out, errb bytes.Buffer
	run := func(to string) (int, string) {
		errb.Reset()
		return runMigrate([]string{"--copy-to", to}, &out, &errb), errb.String()
	}
	const placeRule = "must be a directory of this user with mode 0700, not a symlink"
	real := place(t, filepath.Join(base, "real"))
	ln := filepath.Join(base, "placelink")
	os.Symlink(real, ln)
	wide := filepath.Join(base, "wide")
	os.Mkdir(wide, 0o700)
	os.Chmod(wide, 0o750)
	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o700) // the mode fits: refused as no directory
	for _, pl := range []string{filepath.Join(base, "missing"), ln, wide, file} {
		setPlace(t, pl)
		if code, err := run(filepath.Join(pl, "x")); code != 1 || !strings.Contains(err, "the copy place "+pl+" "+placeRule) {
			t.Errorf("place %s: code %d, err %q", pl, code, err)
		}
	}
	other := filepath.Join(base, "other")
	os.Mkdir(other, 0o700)
	os.Symlink(other, filepath.Join(real, "out"))
	setPlace(t, real)
	for _, to := range []string{"/var/lib/anarchy-export/status/x", filepath.Join(other, "x"), filepath.Join(real, "a", "b"),
		filepath.Join(real, "..", "x"), filepath.Join(real, "out", "x"), real, "/"} {
		if code, err := run(to); code != 1 || !strings.Contains(err, "must be a new directory directly in "+real) {
			t.Errorf("%s: code %d, err %q", to, code, err)
		}
	}
	s, _ := core.OpenStore(dir, "anna-k7q2x9")
	id := "0f8fad5b-d9cb-469f-a165-70867728950e"
	if err := os.WriteFile(filepath.Join(dir, "tenants", "anna-k7q2x9", "requests", id+".json"),
		[]byte(`{"state_version":1,"id":"`+id+`","epoch":1,"state":"new","intake_ms":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func(old []string) { privateDirs = old }(privateDirs)
	privateDirs = nil // the test's place lies under /tmp
	out.Reset()
	if code, err := run(filepath.Join(real, "c1")); code != exitOK || !strings.Contains(out.String(), "1 of 1 request files upgraded to state version 2") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), err)
	}
	if r, err := s.Load(id); err != nil || r.StateVersion != 2 {
		t.Fatalf("after migrate: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(real, "c1", "anna-k7q2x9", id+".json")); err != nil {
		t.Errorf("copy: %v", err)
	}
}
