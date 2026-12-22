// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
)

// coreEnv makes an /etc/anarchy, a credentials directory and a state
// directory from the shipped examples; the sync address is a closed port.
func coreEnv(t *testing.T) (etc, creds, state string) {
	t.Helper()
	root := t.TempDir()
	etc, creds, state = filepath.Join(root, "etc"), filepath.Join(root, "creds"), filepath.Join(root, "state")
	for _, d := range []string{etc, filepath.Join(etc, "tenants"), creds, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	main, err := os.ReadFile("../../examples/anarchy.toml")
	if err != nil {
		t.Fatal(err)
	}
	m := strings.Replace(string(main), `address = "127.0.0.1:900"`, `address = "127.0.0.1:1"`, 1)
	m = strings.Replace(m, "# source_url = ", "source_url = ", 1)
	m = strings.Replace(m, `url = "http://127.0.0.1:5232"`, `url = "http://127.0.0.1:1"`, 1)
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(etc, "anarchy.toml"), m)
	tenant, err := os.ReadFile("../../examples/tenant.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"), string(tenant))
	key := strings.Repeat("k", 32)
	for n, v := range map[string]string{"master_1": key, "nomail.key": key, "sync.key": key, "smtp.user": "u\n",
		"smtp.password": "p\n", "radicale_svc_anna-k7q2x9": "s\n"} {
		write(filepath.Join(creds, n), v)
	}
	old := etcDir
	etcDir = etc
	t.Cleanup(func() { etcDir = old })
	t.Setenv("STATE_DIRECTORY", state)
	t.Setenv("CREDENTIALS_DIRECTORY", creds)
	return etc, creds, state
}

// A second run while the lock is held exits with success and does
// nothing (#12).
func TestCoreLockHeld(t *testing.T) {
	_, _, state := coreEnv(t)
	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != exitOK || !strings.Contains(out.String(), "holds the lock") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(state, "incoming")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a run under a held lock touched the state")
	}
}

// A run with the api down: every phase runs, nothing fails the process.
func TestCoreRun(t *testing.T) {
	_, _, state := coreEnv(t)
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != exitOK {
		t.Fatalf("code %d, err %q", code, errb.String())
	}
	if !strings.Contains(out.String(), "pull failed") || !strings.Contains(out.String(), "push failed") {
		t.Errorf("out %q", out.String())
	}
	if !strings.Contains(out.String(), "turn failed") || strings.Contains(out.String(), "anna") {
		t.Errorf("the log names a tenant (labels only): %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(state, "incoming")); err != nil {
		t.Error("no intake directory")
	}
}

// Core refuses to start on a broken main config, credentials or
// environment; each refusal names its rule.
func TestCoreRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(etc, creds string)
		want string
	}{
		"no state dir":   {func(string, string) { os.Setenv("STATE_DIRECTORY", "") }, "STATE_DIRECTORY"},
		"two state dirs": {func(string, string) { os.Setenv("STATE_DIRECTORY", "/a:/b") }, "STATE_DIRECTORY"},
		"relative creds": {func(string, string) { os.Setenv("CREDENTIALS_DIRECTORY", "creds") }, "CREDENTIALS_DIRECTORY"},
		"broken config":  {func(etc, _ string) { os.WriteFile(filepath.Join(etc, "anarchy.toml"), []byte("x = 1\n"), 0o600) }, "main config"},
		"no source_url":  {func(etc, _ string) { edit(t, filepath.Join(etc, "anarchy.toml"), "source_url = ", "# source_url = ") }, "source_url"},
		"no sync key":    {func(_, creds string) { os.Remove(filepath.Join(creds, "sync.key")) }, "sync.key is missing"},
		"four masters":   {func(_, creds string) { addMasters(t, creds, 2, 3, 4) }, "at most 3"},
		"no tenants dir": {func(etc, _ string) { os.RemoveAll(filepath.Join(etc, "tenants")) }, "tenant files"},
		"101 tenants": {func(etc, _ string) {
			for i := 0; i < 100; i++ {
				os.WriteFile(filepath.Join(etc, "tenants", fmt.Sprintf("t-%06d.toml", i)), nil, 0o600)
			}
		}, "at most 100"},
		"unknown cred": {func(_, creds string) { os.WriteFile(filepath.Join(creds, "x"), []byte("1"), 0o600) }, "unknown file"},
	} {
		t.Run(name, func(t *testing.T) {
			etc, creds, _ := coreEnv(t)
			c.edit(etc, creds)
			var out, errb bytes.Buffer
			if code := runCore(nil, &out, &errb); code != 1 || !strings.Contains(errb.String(), c.want) {
				t.Errorf("code %d, err %q, want %q", code, errb.String(), c.want)
			}
		})
	}
	var out, errb bytes.Buffer
	if code := runCore([]string{"x"}, &out, &errb); code != exitUsage {
		t.Errorf("extra arg: %d", code)
	}
}

// The replace-all record allows a fourth master key.
func TestCoreReplaceAll(t *testing.T) {
	etc, creds, _ := coreEnv(t)
	addMasters(t, creds, 2, 3, 4)
	os.WriteFile(filepath.Join(etc, "replace-all"), nil, 0o600)
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != exitOK {
		t.Errorf("code %d, err %q", code, errb.String())
	}
}

// A tenant that does not fit is switched off, the run goes on.
func TestCoreTenant(t *testing.T) {
	etc, creds, _ := coreEnv(t)
	m, err := config.LoadMain(filepath.Join(etc, "anarchy.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cr, err := config.LoadCoreCredentials(creds, false)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := config.LoadTenants(filepath.Join(etc, "tenants"), m)
	if err != nil || len(ts) != 1 || ts[0].Err != nil {
		t.Fatalf("tenants %v %v", ts, err)
	}
	good := coreTenant(m, cr, ts[0])
	if good.Err != nil || good.Book.Busy != "anna-k7q2x9/calendar" || good.Book.Bookings != "anna-k7q2x9/bookings" ||
		good.Book.Epoch != 1 || good.Book.Sender != "booking@example.org" || good.Book.Params.Loc.String() != "Europe/Berlin" {
		t.Errorf("tenant %+v", good.Book)
	}
	delete(cr.Service, "anna-k7q2x9")
	if bad := coreTenant(m, cr, ts[0]); bad.Err == nil || !strings.Contains(bad.Err.Error(), "no service password") {
		t.Errorf("no service password: %v", bad.Err)
	}
	ts[0].Err = errors.New("bad file")
	if bad := coreTenant(m, cr, ts[0]); bad.Err == nil || bad.Cal != nil {
		t.Error("a broken tenant file got a calendar")
	}
}

func edit(t *testing.T, p, from, to string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), from, to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func addMasters(t *testing.T, creds string, epochs ...int) {
	t.Helper()
	for _, e := range epochs {
		if err := os.WriteFile(filepath.Join(creds, "master_"+string(rune('0'+e))), []byte(strings.Repeat("m", 32)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
