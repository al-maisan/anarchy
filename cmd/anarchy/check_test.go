// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/probe"
	"github.com/al-maisan/anarchy/internal/probe/probetest"
)

// checkEnv is coreEnv with Radicale at a fake server for anna's bookings.
func checkEnv(t *testing.T, f *probetest.Fake) (etc, state string) {
	t.Helper()
	etc, _, state = coreEnv(t)
	f.Coll = "/anna-k7q2x9/bookings/"
	serveRadicale(t, etc, f)
	return etc, state
}

// serveRadicale points the test config's Radicale at h.
func serveRadicale(t *testing.T, etc string, h http.Handler) {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	p := filepath.Join(etc, "anarchy.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := strings.Replace(string(b), `url = "http://127.0.0.1:1"`, `url = "`+s.URL+`"`, 1)
	if m == string(b) {
		t.Fatal("radicale url not found in the test config")
	}
	if err := os.WriteFile(p, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheck(t *testing.T) {
	f := &probetest.Fake{}
	checkEnv(t, f)
	f.Set(probe.Name, probetest.Leftover)
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "tenant anna-k7q2x9: ok") || !strings.Contains(out.String(), "ok (1 tenants)") {
		t.Errorf("stdout: %q", out.String())
	}
	if f.Has(probe.Name) {
		t.Error("probe left behind")
	}
}

// check fails against a server without expand (#22), naming the reason.
func TestCheckNoExpand(t *testing.T) {
	f := &probetest.Fake{NoExpand: true}
	checkEnv(t, f)
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errb.String(), "tenant anna-k7q2x9: calendar-query: no server-side expand") ||
		!strings.Contains(errb.String(), "1 of 1 tenants and files failed") {
		t.Errorf("stderr: %q", errb.String())
	}
	if f.Has(probe.Name) {
		t.Error("probe left behind")
	}
}

// A broken tenant file fails check with its reason; the other tenants are
// still probed. A broken main config fails at once.
func TestCheckSettings(t *testing.T) {
	f := &probetest.Fake{}
	etc, _ := checkEnv(t, f)
	if err := os.WriteFile(filepath.Join(etc, "tenants", "bad-x1y2z3.toml"), []byte("slot_length = \"7m\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	listTenants(t, etc, "anna-k7q2x9", "bad-x1y2z3")
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errb.String(), "tenant bad-x1y2z3: slot_length: 7m0s is outside") || !strings.Contains(out.String(), "tenant anna-k7q2x9: ok") ||
		!strings.Contains(errb.String(), "1 of 2 tenants and files failed") {
		t.Errorf("stdout %q, stderr %q", out.String(), errb.String())

	}

	if err := os.WriteFile(filepath.Join(etc, "anarchy.toml"), []byte("nonsense = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"check"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "anarchy check: settings: ") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
}

// A tenant file with a bad name fails check, named quoted and in ASCII
// only (an untrusted file name must not reach the terminal raw); the good
// tenant is still probed (#101). A reserved name is a bad name too.
func TestCheckBadTenantFile(t *testing.T) {
	f := &probetest.Fake{}
	etc, _ := checkEnv(t, f)
	for _, n := range []string{"Bad", "x\x1b[2J\u202e\xff\u0430", "api"} {
		if err := os.WriteFile(filepath.Join(etc, "tenants", n+".toml"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	e := errb.String()
	if !strings.Contains(e, `tenant file "Bad.toml": file name is not a tenant name`) ||
		!strings.Contains(e, `tenant file "x\x1b[2J\u202e\xff\u0430.toml": file name is not a tenant name`) ||
		!strings.Contains(e, `tenant file "api.toml": file name is not a tenant name`) ||
		!strings.Contains(e, "3 of 4 tenants and files failed") || !strings.Contains(out.String(), "tenant anna-k7q2x9: ok") {
		t.Errorf("stdout %q, stderr %q", out.String(), e)
	}
	for _, r := range e {
		if r != '\n' && (r < 0x20 || r > 0x7e) {
			t.Errorf("stderr holds %U", r)
		}
	}
}

func TestCheckUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"check", "x"}, &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "usage: anarchy check") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	t.Setenv("STATE_DIRECTORY", "relative")
	t.Setenv("CREDENTIALS_DIRECTORY", "/c")
	if code := run([]string{"check"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "must be absolute paths") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
}

// check waits for a core run to free the lock, and gives up after lockWait.
func TestCheckWaitsForLock(t *testing.T) {
	f := &probetest.Fake{}
	_, state := checkEnv(t, f)
	oldWait, oldRetry := lockWait, lockRetry
	lockWait, lockRetry = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { lockWait, lockRetry = oldWait, oldRetry })

	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "core's lock is still held") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if f.Has(probe.Name) || out.Len() != 0 {
		t.Error("check worked without the lock")
	}
	time.AfterFunc(50*time.Millisecond, unlock)
	if code := run([]string{"check"}, &out, &errb); code != exitOK {
		t.Fatalf("after the run: exit %d, stderr %q", code, errb.String())
	}
}

// A timer-started core exits cleanly while a CLI command holds the lock
// (#22): check is held inside its first CalDAV call, core runs, check ends.
func TestCoreWhileCheckHoldsLock(t *testing.T) {
	f := &probetest.Fake{Hold: make(chan struct{}), Seen: make(chan struct{}, 1)}
	_, state := checkEnv(t, f)
	done := make(chan int)
	go func() {
		var out, errb bytes.Buffer
		done <- run([]string{"check"}, &out, &errb)
	}()
	<-f.Seen // check holds the lock and waits in its probe
	var out, errb bytes.Buffer
	if code := run([]string{"core"}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "another run holds the lock") {
		t.Fatalf("core: exit %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
	close(f.Hold)
	if code := <-done; code != exitOK {
		t.Fatalf("check: exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(state, "incoming")); err == nil {
		t.Error("core worked while check held the lock")
	}
}

// No subcommand but version runs as root, and a refused one writes
// nothing (#22).
func TestRootRefused(t *testing.T) {
	_, _, state := coreEnv(t)
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })
	for _, args := range [][]string{{"check"}, {"core"}, {"api"}, {"check", "x"}, {"resume", "--accept-clock"}, {"cancel", "--request", "00000000-0000-4000-8000-000000000001"},
		{"tenant", "pause", "anna-k7q2x9"}, {"tenant", "resume", "anna-k7q2x9"},
		{"nomail", "--remove", "-"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != exitRoot || !strings.Contains(errb.String(), "refusing to run as root; use anarchyctl") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errb.String())
		}
	}
	if es, err := os.ReadDir(state); err != nil || len(es) != 0 {
		t.Errorf("state written as root: %v %v", es, err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, &out, &errb); code != exitOK {
		t.Errorf("version as root: exit %d", code)
	}
}

// A tenant file not in the tenant list and a tenant whose add has not
// finished have no page: check fails and names them; the listed tenant is
// still probed.
func TestCheckUnlistedAndAdding(t *testing.T) {
	f := &probetest.Fake{}
	etc, _ := checkEnv(t, f)
	tf, err := os.ReadFile(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"lost-a1b2c3", "new-d4e5f6"} {
		if err := os.WriteFile(filepath.Join(etc, "tenants", n+".toml"), tf, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := &config.TenantList{V: 1, Tenants: []config.ListEntry{
		{Name: "anna-k7q2x9", Status: config.StatusActive, RadicaleUser: "anna-k7q2x9", AccountManaged: true, BusyCollection: "anna-k7q2x9/calendar"},
		{Name: "new-d4e5f6", Status: config.StatusAdding, RadicaleUser: "new-d4e5f6", AccountManaged: true, BusyCollection: "new-d4e5f6/calendar"},
	}}
	writeList(t, etc, l)
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != 1 {
		t.Fatalf("exit %d", code)
	}
	e := errb.String()
	if !strings.Contains(e, "tenant file lost-a1b2c3.toml: not in the tenant list, no page") ||
		!strings.Contains(e, "tenant new-d4e5f6: tenant add has not finished, no page") ||
		!strings.Contains(e, "2 of 3 tenants and files failed") || !strings.Contains(out.String(), "tenant anna-k7q2x9: ok") {
		t.Errorf("stdout %q, stderr %q", out.String(), e)
	}
	// A list that does not parse stops check before any probe.
	if err := os.WriteFile(filepath.Join(etc, "tenants.list"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"check"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "settings: tenant list: version 0") || out.Len() != 0 {
		t.Errorf("broken list: exit %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}
