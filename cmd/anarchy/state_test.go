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

// migrate refuses a copy directory inside the state directory, also
// through a symlink; with all files current it changes nothing.
func TestMigrateCommand(t *testing.T) {
	dir := stateEnv(t)
	var out, errb bytes.Buffer
	if code := runMigrate([]string{"--copy-to", filepath.Join(dir, "copy")}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "outside the state directory") {
		t.Errorf("inside: code %d, err %q", code, errb.String())
	}
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(dir, link)
	errb.Reset()
	if code := runMigrate([]string{"--copy-to", filepath.Join(link, "copy")}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "outside the state directory") {
		t.Errorf("through a symlink: code %d, err %q", code, errb.String())
	}
	priv := filepath.Join(t.TempDir(), "private")
	os.Mkdir(priv, 0o700)
	privLink := filepath.Join(t.TempDir(), "privlink")
	os.Symlink(priv, privLink)
	defer func(old []string) { privateDirs = old }(privateDirs)
	privateDirs = []string{privLink} // a private dir that is itself a symlink
	s, _ := core.OpenStore(dir, "anna-k7q2x9")
	s.Save(&core.Request{ID: "0f8fad5b-d9cb-469f-a165-70867728950e", Epoch: 1, State: "new", IntakeMS: 1})
	copyTo := filepath.Join(t.TempDir(), "copy")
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
// through a symlink, a trailing slash or "..".
func TestMigratePrivateDirs(t *testing.T) {
	if !slices.Equal(privateDirs, []string{"/tmp", "/var/tmp", "/dev/shm"}) {
		t.Fatalf("private dirs %v", privateDirs)
	}
	stateEnv(t)
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	os.Mkdir(priv, 0o700)
	link := filepath.Join(base, "link")
	os.Symlink(priv, link)
	var out, errb bytes.Buffer
	for _, to := range []string{"/tmp/x", "/var/tmp/x/", "/dev/shm/x", "/tmp", "/var/tmp/a/../x"} {
		errb.Reset()
		if code := runMigrate([]string{"--copy-to", to}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "copies vanish") {
			t.Errorf("%s: code %d, err %q", to, code, errb.String())
		}
	}
	defer func(old []string) { privateDirs = old }(privateDirs)
	privateDirs = []string{priv}
	for _, to := range []string{filepath.Join(link, "x"), priv, filepath.Join(base, "y", "..", "private", "x")} {
		errb.Reset()
		if code := runMigrate([]string{"--copy-to", to}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "must not be under "+priv) {
			t.Errorf("%s: code %d, err %q", to, code, errb.String())
		}
	}
	privateDirs = []string{link} // a private dir that is a symlink itself
	for _, to := range []string{filepath.Join(priv, "x"), link} {
		errb.Reset()
		if code := runMigrate([]string{"--copy-to", to}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "must not be under "+link) {
			t.Errorf("%s under a symlinked private dir: code %d, err %q", to, code, errb.String())
		}
	}
}
