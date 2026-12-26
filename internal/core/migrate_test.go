// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldFixture is a request file in a made-up version 0 that named the
// state "status"; step0 is its upgrade to version 1, then the build's own
// step1 runs (old0 holds both).
const oldFixture = `{"state_version":0,"id":"` + reqID + `","epoch":1,"status":"booked","intake_ms":5}`

func step0(b []byte) ([]byte, error) {
	b = bytes.Replace(b, []byte(`"state_version":0`), []byte(`"state_version":1`), 1)
	return bytes.Replace(b, []byte(`"status"`), []byte(`"state"`), 1), nil
}

var old0 = map[int]Step{0: step0, 1: step1}

func migrateDir(t *testing.T, files map[string]string) (state string, s *Store) {
	t.Helper()
	state = t.TempDir()
	s, err := OpenStore(state, "anna-k7q2x9")
	if err != nil {
		t.Fatal(err)
	}
	for id, b := range files {
		if err := os.WriteFile(filepath.Join(s.dir, id+".json"), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return state, s
}

// An older file is upgraded and loads; a copy of the old bytes is kept;
// current files are left alone.
func TestMigrate(t *testing.T) {
	cur := `{"state_version":2,"id":"1b4e28ba-2fa1-41d2-883f-0016d3cca427","epoch":1,"state":"new","intake_ms":1}`
	state, s := migrateDir(t, map[string]string{reqID: oldFixture, "1b4e28ba-2fa1-41d2-883f-0016d3cca427": cur})
	copyTo := filepath.Join(t.TempDir(), "copy")
	rep, err := Migrate(state, copyTo, old0)
	if err != nil || rep.Checked != 2 || rep.Migrated != 1 {
		t.Fatalf("migrate: %+v %v", rep, err)
	}
	r, err := s.Load(reqID)
	if err != nil || r.State != "booked" || r.StateVersion != StateVersion {
		t.Fatalf("after migrate: %+v %v", r, err)
	}
	if b, err := os.ReadFile(filepath.Join(copyTo, "anna-k7q2x9", reqID+".json")); err != nil || string(b) != oldFixture {
		t.Fatalf("copy: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(copyTo, "anna-k7q2x9", "1b4e28ba-2fa1-41d2-883f-0016d3cca427.json")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a current file was copied")
	}
	// Run again: nothing to do, no copy directory needed.
	rep, err = Migrate(state, filepath.Join(t.TempDir(), "copy2"), old0)
	if err != nil || rep.Migrated != 0 {
		t.Fatalf("second run: %+v %v", rep, err)
	}
}

// Every refusal happens before anything is written: no file changes and
// no copy directory appears.
func TestMigrateRefused(t *testing.T) {
	bad := func(b []byte) ([]byte, error) { return []byte(`{"state_version":2}`), nil }
	big := func(b []byte) ([]byte, error) { return bytes.Repeat([]byte(" "), maxRequestFile+1), nil }
	failing := func(b []byte) ([]byte, error) { return nil, errors.New("no") }
	for _, c := range []struct {
		name, file string
		steps      map[int]Step
		want       string
	}{
		{"newer", strings.Replace(oldFixture, `"state_version":0`, `"state_version":3`, 1), old0, "newer version"},
		{"no step", oldFixture, nil, "no upgrade from state version 0"},
		{"no step 1", oldFixture, map[int]Step{0: step0}, "no upgrade from state version 1"},
		{"bad result", oldFixture, map[int]Step{0: step0, 1: bad}, "does not load"},
		{"too large", oldFixture, map[int]Step{0: step0, 1: big}, "too large"},
		{"step fails", oldFixture, map[int]Step{0: failing}, "upgrade from version 0"},
		{"no version", `{"id":"x"}`, old0, "malformed"},
		{"other ID", strings.Replace(oldFixture, reqID, "1b4e28ba-2fa1-41d2-883f-0016d3cca427", 1), old0, "does not load"},
	} {
		state, s := migrateDir(t, map[string]string{reqID: c.file})
		copyTo := filepath.Join(t.TempDir(), "copy")
		_, err := Migrate(state, copyTo, c.steps)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if b, _ := os.ReadFile(filepath.Join(s.dir, reqID+".json")); string(b) != c.file {
			t.Errorf("%s: the file changed", c.name)
		}
		if _, err := os.Stat(copyTo); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a copy directory was made", c.name)
		}
	}
}

// A copy directory that exists already, a relative one, or a symlinked
// request file stop it; nothing is replaced.
func TestMigrateCopyAndLinks(t *testing.T) {
	state, s := migrateDir(t, map[string]string{reqID: oldFixture})
	exists := t.TempDir()
	if _, err := Migrate(state, exists, old0); err == nil || !strings.Contains(err.Error(), "must not exist") {
		t.Errorf("existing copy directory: %v", err)
	}
	if _, err := Migrate(state, "copy", old0); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative copy directory: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.dir, reqID+".json")); string(b) != oldFixture {
		t.Error("the file changed")
	}
	os.Remove(filepath.Join(s.dir, reqID+".json"))
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	os.WriteFile(target, []byte(oldFixture), 0o600)
	os.Symlink(target, filepath.Join(s.dir, reqID+".json"))
	if _, err := Migrate(state, filepath.Join(t.TempDir(), "c"), old0); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("symlinked request: %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != oldFixture {
		t.Error("the symlink's target changed")
	}
	state2 := t.TempDir()
	os.MkdirAll(filepath.Join(state2, "tenants"), 0o700)
	os.Symlink(filepath.Dir(s.dir), filepath.Join(state2, "tenants", "bob-a1b2c3"))
	if _, err := Migrate(state2, filepath.Join(t.TempDir(), "c"), old0); err == nil || !strings.Contains(err.Error(), "a symlink") {
		t.Errorf("symlinked tenant: %v", err)
	}
}

// The build's own table: every version below the current one has a step.
func TestStepsComplete(t *testing.T) {
	for v := 1; v < StateVersion; v++ {
		if Steps[v] == nil {
			t.Errorf("no upgrade from state version %d", v)
		}
	}
}

// step1 only raises the version: a version-1 file as v0.2.0 wrote it (in
// rescheduling, with its move) loads as version 2 with the same data. A
// file that is not clean version-1 state is refused.
func TestStep1(t *testing.T) {
	data := `{"email":"guest@example.net","slot":"2027-01-05T13:00Z/30","move":{"from":"2027-01-05T13:00Z/30","to":"2027-01-05T11:00Z/30","put_attempts":1},"move_tries":[1]}`
	v1 := `{"state_version":1,"id":"` + reqID + `","epoch":1,"state":"rescheduling","intake_ms":5,"data":` + data + `}`
	state, s := migrateDir(t, map[string]string{reqID: v1})
	if rep, err := Migrate(state, filepath.Join(t.TempDir(), "copy"), Steps); err != nil || rep.Migrated != 1 {
		t.Fatalf("migrate: %+v %v", rep, err)
	}
	r, err := s.Load(reqID)
	if err != nil || r.StateVersion != 2 || r.State != "rescheduling" || r.Epoch != 1 || r.IntakeMS != 5 || string(r.Data) != data {
		t.Fatalf("after step1: %+v %v", r, err)
	}
	for name, b := range map[string]string{
		"version 0":     strings.Replace(v1, `"state_version":1`, `"state_version":0`, 1),
		"version 2":     strings.Replace(v1, `"state_version":1`, `"state_version":2`, 1),
		"unknown field": strings.Replace(v1, `"epoch":1`, `"epoch":1,"x":1`, 1),
		"trailing data": v1 + `{}`,
		"trailing }":    v1 + `}`,
		"malformed":     `{`,
	} {
		if _, err := step1([]byte(b)); err == nil || !strings.Contains(err.Error(), "not a version-1 request state") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
