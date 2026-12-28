// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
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
	listTenants(t, etc, "anna-k7q2x9")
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
	t.Setenv("ANARCHY_BOOT_ID", "0123456789abcdef0123456789abcdef")
	return etc, creds, state
}

// listTenants writes the tenant list of etc: active tenants with managed
// accounts.
func listTenants(t *testing.T, etc string, names ...string) {
	t.Helper()
	l := &config.TenantList{V: 1}
	for _, n := range names {
		l.Tenants = append(l.Tenants, config.ListEntry{Name: n, Status: config.StatusActive, RadicaleUser: n, AccountManaged: true, BusyCollection: n + "/calendar"})
	}
	writeList(t, etc, l)
}

func writeList(t *testing.T, etc string, l *config.TenantList) {
	t.Helper()
	b, err := l.Marshal()
	if err == nil {
		err = os.WriteFile(filepath.Join(etc, "tenants.list"), b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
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

// Faults that the run line does not count get their own line: a copy in
// incoming/ that cannot be read, temp files that cannot be removed. A clean
// run prints neither.
func TestCoreRunFaults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files and directories of mode 0")
	}
	_, _, state := coreEnv(t)
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != exitOK || strings.Contains(out.String(), "incoming:") || strings.Contains(out.String(), "temp files") {
		t.Fatalf("clean run: code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if err := os.WriteFile(filepath.Join(state, "incoming", strings.Repeat("a", 64)+".json"), nil, 0); err != nil {
		t.Fatal(err)
	}
	closed := filepath.Join(state, "closed")
	if err := os.Mkdir(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o700) })
	out.Reset()
	if code := runCore(nil, &out, &errb); code != exitOK {
		t.Fatalf("code %d, err %q", code, errb.String())
	}
	for _, want := range []string{"anarchy core: incoming: 1 copies cannot be read or removed\n", "anarchy core: temp files of a killed run: not all removed\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no line %q in %q", want, out.String())
		}
	}
}

// Core's log never names a tenant (design 3.14), also when core cannot
// start: a service password that does not load is reported under the
// tenant's label, without the file's name or path. `anarchy check` is an
// operator command and names the file.
func TestCoreStartNamesNoTenant(t *testing.T) {
	_, creds, _ := coreEnv(t)
	const rule = "service password: want one non-empty line"
	const tenant = "anna-k7q2x9"
	svc := filepath.Join(creds, "radicale_svc_"+tenant)
	if err := os.WriteFile(svc, []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nm, err := keys.NewNoMail([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	run := func(want string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := runCore(nil, &out, &errb)
		if log := out.String() + errb.String(); code != 1 || errb.String() != "anarchy core: "+want+": "+rule+"\n" ||
			strings.Contains(log, "anna") || strings.Contains(log, "radicale_svc") || strings.Contains(log, creds) {
			t.Errorf("code %d, out %q, err %q; want %q with the rule and no tenant name, file name or path", code, out.String(), errb.String(), want)
		}
	}
	run(nm.Label(tenant))
	var out, errb bytes.Buffer
	if code := runCheck(nil, &out, &errb); code != 1 || !strings.Contains(errb.String(), "settings: credential radicale_svc_"+tenant+": want one non-empty line") {
		t.Errorf("check: code %d, err %q", code, errb.String())
	}
	// Without the never-mail key there is no label: still no name.
	if err := os.Remove(filepath.Join(creds, "nomail.key")); err != nil {
		t.Fatal(err)
	}
	run("a tenant (no label: the never-mail key does not load)")
}

// An unknown file in the credentials directory stops core without its
// name in the log: a mis-named service password file holds a tenant name.
func TestCoreStartUnknownFile(t *testing.T) {
	_, creds, _ := coreEnv(t)
	const name = "radicale_svc_anna-k7q2x9.bak"
	if err := os.WriteFile(filepath.Join(creds, name), []byte("s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != 1 || errb.String() != "anarchy core: "+errUnknownCred.Error()+"\n" || strings.Contains(out.String()+errb.String(), "anna") {
		t.Errorf("core: code %d, out %q, err %q; want the fixed text without the name", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := runCheck(nil, &out, &errb); code != 1 || !strings.Contains(errb.String(), `settings: credentials: unknown file "`+name+`"`) {
		t.Errorf("check: code %d, err %q; want the file named", code, errb.String())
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
		"no boot ID":     {func(string, string) { os.Unsetenv("ANARCHY_BOOT_ID") }, "ANARCHY_BOOT_ID=%b"},
		"bad boot ID":    {func(string, string) { os.Setenv("ANARCHY_BOOT_ID", "01234567-89ab-cdef-0123-456789abcdef") }, "boot ID: want 32"},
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
		"101 with a bad name": {func(etc, _ string) {
			for i := 0; i < 99; i++ {
				os.WriteFile(filepath.Join(etc, "tenants", fmt.Sprintf("t-%06d.toml", i)), nil, 0o600)
			}
			os.WriteFile(filepath.Join(etc, "tenants", "Bad.toml"), nil, 0o600)
		}, "tenant files: 101, at most 100"},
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
	set, err := config.LoadTenants(filepath.Join(etc, "tenants"), listOne("anna-k7q2x9"), m)
	if err != nil || len(set.Tenants) != 1 || set.Tenants[0].Err != nil || len(set.BadNames)+len(set.Unlisted)+len(set.Adding) != 0 {
		t.Fatalf("tenants %+v %v", set, err)
	}
	ts := set.Tenants
	good := coreTenant(m, cr, ts[0])
	if good.Err != nil || good.Book.Busy != "anna-k7q2x9/calendar" || good.Book.Bookings != "anna-k7q2x9/bookings" ||
		good.Book.Epoch != 1 || good.Book.Sender != "booking@example.org" || good.Book.Params.Loc.String() != "Europe/Berlin" {
		t.Errorf("tenant %+v", good.Book)
	}
	if s := ts[0].Settings; good.Book.Caps != (booking.Caps{ConfirmsPerAddressDay: s.ConfirmsPerAddressDay, FutureBookingsPerAddress: s.FutureBookingsPerAddress,
		SharePercent: s.BookingSharePercent, PerDay: s.BookingsPerDay, PerWeek: s.BookingsPerWeek}) || good.Book.Caps.PerWeek == 0 {
		t.Errorf("caps %+v", good.Book.Caps)
	}
	// An existing Radicale user (design 3.17): its password, its busy
	// calendar, its bookings; the tenant name is only the page.
	ex := ts[0]
	ex.Entry = config.ListEntry{Name: ex.Name, Status: config.StatusActive, RadicaleUser: "operator_1", BusyCollection: "operator_1/Work"}
	if e := coreTenant(m, cr, ex); e.Err == nil || !strings.Contains(e.Err.Error(), "no service password") {
		t.Errorf("existing user took the tenant name's password: %v", e.Err)
	}
	cr.Service["operator_1"] = "s"
	if e := coreTenant(m, cr, ex); e.Err != nil || e.Book.Busy != "operator_1/Work" || e.Book.Bookings != "operator_1/bookings" || e.Book.Name != "anna-k7q2x9" {
		t.Errorf("existing user: %v %+v", e.Err, e.Book)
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

func listOne(n string) *config.TenantList {
	return &config.TenantList{V: 1, Tenants: []config.ListEntry{{Name: n, Status: config.StatusActive, RadicaleUser: n, AccountManaged: true, BusyCollection: n + "/calendar"}}}
}

// A tenant file with a bad name next to a good tenant (#101): the summary
// push works, the good tenant is served, the bad name is in no summary,
// and the log has a count but never the untrusted name.
func TestCoreBadTenantFile(t *testing.T) {
	etc, _, _ := coreEnv(t)
	api := syncapi.NewStore()
	srv, err := syncapi.NewServer([]byte(strings.Repeat("k", 32)), api, buildinfo.Info{Version: "v1", Commit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	edit(t, filepath.Join(etc, "anarchy.toml"), `address = "127.0.0.1:1"`, `address = "`+strings.TrimPrefix(ts.URL, "http://")+`"`)
	tenant, err := os.ReadFile(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"Bad", "bad\x1b[2Jname"} {
		if err := os.WriteFile(filepath.Join(etc, "tenants", n+".toml"), tenant, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	if code := runCore(nil, &out, &errb); code != exitOK || !strings.Contains(out.String(), "push ok") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if st, pub, ok := api.Tenant("anna-k7q2x9"); !ok || pub == nil || len(st.Paused) != 0 {
		t.Errorf("good tenant not served: %+v %v %v", st, pub, ok)
	}
	for _, n := range []string{"Bad", "bad\x1b[2Jname"} {
		if _, _, ok := api.Tenant(n); ok {
			t.Errorf("%q is in the summary", n)
		}
	}
	if strings.Count(out.String(), "tenant files with a bad name: 2, no page") != 1 || strings.Contains(out.String(), "Bad") ||
		strings.Contains(out.String(), "\x1b") {
		t.Errorf("log %q", out.String())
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
