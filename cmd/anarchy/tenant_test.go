// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/core"
)

func tenantCmd(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := runTenant(args, &out, &errb)
	return code, out.String(), errb.String()
}

// tenant pause sets the manual pause in the tenant's core.json, tenant
// resume clears it; each is idempotent, and a no-op writes nothing.
func TestTenantPauseResume(t *testing.T) {
	_, _, state := coreEnv(t)
	p := filepath.Join(state, "tenants", "anna-k7q2x9", "core.json")
	if code, out, errb := tenantCmd("resume", "anna-k7q2x9"); code != exitOK || !strings.Contains(out, "tenant anna-k7q2x9: no manual pause was on, nothing changed") {
		t.Fatalf("resume, not paused: code %d, out %q, err %q", code, out, errb)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a resume without a pause wrote core.json")
	}
	if code, out, errb := tenantCmd("pause", "anna-k7q2x9"); code != exitOK || !strings.Contains(out, "tenant anna-k7q2x9: paused (manual)") {
		t.Fatalf("pause: code %d, out %q, err %q", code, out, errb)
	}
	manual := func() any {
		t.Helper()
		var m map[string]any
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &m) != nil {
			t.Fatalf("core.json: %v %s", err, b)
		}
		return m["manual"]
	}
	if manual() != true {
		t.Fatal("pause did not set manual")
	}
	before, _ := os.ReadFile(p)
	fi0, _ := os.Stat(p)
	if code, out, _ := tenantCmd("pause", "anna-k7q2x9"); code != exitOK || !strings.Contains(out, "already paused (manual), nothing changed") {
		t.Fatalf("pause twice: code %d, out %q", code, out)
	}
	if fi, _ := os.Stat(p); !sameFile(t, p, before) || !fi.ModTime().Equal(fi0.ModTime()) {
		t.Error("a second pause rewrote core.json")
	}
	if code, out, _ := tenantCmd("resume", "anna-k7q2x9"); code != exitOK || !strings.Contains(out, "tenant anna-k7q2x9: manual pause cleared") {
		t.Fatalf("resume: code %d, out %q", code, out)
	}
	if manual() != nil {
		t.Error("resume did not clear manual")
	}
	if code, out, _ := tenantCmd("resume", "anna-k7q2x9"); code != exitOK || !strings.Contains(out, "no manual pause was on") {
		t.Fatalf("resume twice: code %d, out %q", code, out)
	}
}

func sameFile(t *testing.T, p string, b []byte) bool {
	t.Helper()
	now, err := os.ReadFile(p)
	return err == nil && bytes.Equal(now, b)
}

// What tenant pause and resume refuse, each by its rule, with no core.json
// written or changed.
func TestTenantRefused(t *testing.T) {
	for _, args := range [][]string{nil, {"pause"}, {"resume"}, {"anna-k7q2x9"}, {"pause", "anna-k7q2x9", "x"},
		{"stop", "anna-k7q2x9"}, {"Pause", "anna-k7q2x9"}, {"--pause", "anna-k7q2x9"}, {"status", "anna-k7q2x9"},
		{"pause", "ab"}, {"pause", strings.Repeat("a", 31)}, {"pause", "Anna-k7q2x9"}, {"pause", "../anna-k7q2x9"},
		{"pause", "anna_k7q2x9"}, {"pause", " anna-k7q2x9"}, {"pause", "anna-k7q2x9\n"}, {"pause", "anna-k7q2x9/"},
		{"resume", "anna.k7q2x9"}, {"pause", ""}, {"pause", "annä-k7q2x9"}, {"pause", "api"}} {
		if code, _, errb := tenantCmd(args...); code != exitUsage || !strings.Contains(errb, "usage: anarchy tenant pause|resume <tenant>") {
			t.Errorf("%q: code %d, err %q", args, code, errb)
		}
	}

	etc, creds, state := coreEnv(t)
	tenants := filepath.Join(state, "tenants")
	p := filepath.Join(tenants, "anna-k7q2x9", "core.json")
	refused := func(name, verb, tenant, part string) {
		t.Helper()
		before, _ := os.ReadFile(p)
		if code, _, errb := tenantCmd(verb, tenant); code != 1 || !strings.Contains(errb, part) {
			t.Errorf("%s: code %d, err %q, want %q", name, code, errb, part)
		}
		if after, _ := os.ReadFile(p); !bytes.Equal(before, after) {
			t.Errorf("%s: core.json changed", name)
		}
		if es, _ := os.ReadDir(tenants); before == nil && len(es) != 0 {
			t.Errorf("%s: tenant state written", name)
		}
	}

	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	refused("lock held", "pause", "anna-k7q2x9", "lock held")
	unlock()

	t.Setenv("CREDENTIALS_DIRECTORY", "rel")
	refused("relative credentials", "pause", "anna-k7q2x9", "CREDENTIALS_DIRECTORY must be an absolute path")
	t.Setenv("CREDENTIALS_DIRECTORY", creds)
	os.Rename(filepath.Join(creds, "sync.key"), filepath.Join(creds, "sync.off"))
	refused("credentials missing", "pause", "anna-k7q2x9", "settings: ")
	os.Rename(filepath.Join(creds, "sync.off"), filepath.Join(creds, "sync.key"))

	t.Setenv("STATE_DIRECTORY", "rel")
	refused("relative state", "pause", "anna-k7q2x9", "STATE_DIRECTORY must be an absolute path")
	t.Setenv("STATE_DIRECTORY", state)

	refused("unknown tenant", "pause", "zora-x1y2z3", "tenant zora-x1y2z3: not a configured tenant")
	refused("unknown tenant, resume", "resume", "zora-x1y2z3", "tenant zora-x1y2z3: not a configured tenant")
	if _, err := core.OpenStore(state, "zora-x1y2z3"); err != nil { // state of a tenant no longer configured
		t.Fatal(err)
	}
	if code, _, errb := tenantCmd("pause", "zora-x1y2z3"); code != 1 || !strings.Contains(errb, "not a configured tenant") {
		t.Errorf("tenant without a file: code %d, err %q", code, errb)
	}
	if _, err := os.Stat(filepath.Join(tenants, "zora-x1y2z3", "core.json")); !errors.Is(err, os.ErrNotExist) {
		t.Error("core.json written for a tenant without a file")
	}
	os.RemoveAll(tenants)

	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"manual":true,"x":1}`, `{"manual":"yes"}`, `[]`, `{`} {
		os.WriteFile(p, []byte(bad), 0o600)
		refused("malformed core.json "+bad, "pause", "anna-k7q2x9", "core.json is malformed")
		refused("malformed core.json, resume "+bad, "resume", "anna-k7q2x9", "core.json is malformed")
	}
	os.Remove(p)
	if err := os.Symlink(filepath.Join(state, "elsewhere.json"), p); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(state, "elsewhere.json"), []byte(`{"refreshed_ms":0,"slots":{"runs":[]}}`), 0o600)
	if code, _, errb := tenantCmd("pause", "anna-k7q2x9"); code != 1 || !strings.Contains(errb, "symbolic links") {
		t.Errorf("symlinked core.json: code %d, err %q", code, errb)
	}
	if b, _ := os.ReadFile(filepath.Join(state, "elsewhere.json")); strings.Contains(string(b), "manual") {
		t.Error("pause wrote through a symlink")
	}
	os.RemoveAll(tenants)

	// A tenant whose settings do not load: its page is off, core does not act on it.
	edit(t, filepath.Join(etc, "tenants", "anna-k7q2x9.toml"), `time_zone = "Europe/Berlin"`, `time_zone = "Nowhere/City"`)
	refused("tenant off", "pause", "anna-k7q2x9", "tenant anna-k7q2x9: its settings do not load")
	refused("tenant off, resume", "resume", "anna-k7q2x9", "tenant anna-k7q2x9: its settings do not load")
}
