// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/probe"
)

func TestProbeOK(t *testing.T) {
	e, out, f := testEnvF(t)
	before := mustRead(t, e.usersPath(t))
	must(t, e.Probe())
	if out.String() != "anarchy-provision: live probe: ok\n" || f.itemCount() != 0 || mustRead(t, e.usersPath(t)) != before {
		t.Errorf("output %q, items %d", out.String(), f.itemCount())
	}
	// The read checks send only PROPFIND with depth 0 (design 3.17); the
	// probe user writes only its probe item: into the tenant's bookings (the
	// write probe, answered 403, also into the calendar of every other
	// login) and in its own control collection.
	for _, r := range f.reqs {
		u, m, p, d := splitReq(r)
		if u != ProbeUser || m == "PROPFIND" && d == "0" ||
			m == "PUT" && (p == "anna-k7q2x9/bookings/"+probe.Name || p == "operator_1/calendar/"+probe.Name) ||
			p == ProbeUser+"/control" || p == ProbeUser+"/control/"+probe.Name {
			continue
		}
		t.Errorf("probe request %q", r)
	}
	// A login with characters a URL must escape is probed too.
	appendUsers(t, e, "john@example.org:"+hashOf(t, "j")+"\n")
	must(t, e.Probe())
}

func splitReq(r string) (user, method, path, depth string) {
	f := strings.SplitN(r, " ", 4)
	return f[0], f[1], f[2], f[3]
}

// Every way the probe must fail, each with its rule.
func TestProbeRefused(t *testing.T) {
	cases := map[string]struct {
		prep  func(t *testing.T, e *Env, f *fakeRadicale)
		want  string
		alert string
	}{
		"other tenant's bookings readable": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "r", u == ProbeUser && c == "anna-k7q2x9/bookings" }
		}, "PROPFIND anna-k7q2x9/bookings/ as the probe user: want 403, got 207: a rule of the rights file is too wide", ""},
		"other tenant's home readable": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "R", u == ProbeUser && c == "anna-k7q2x9" }
		}, "PROPFIND anna-k7q2x9/ as the probe user: want 403, got 207", ""},
		"operator's calendar readable": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "r", u == ProbeUser && c == "operator_1/calendar" }
		}, "PROPFIND operator_1/calendar/ as the probe user: want 403, got 207", ""},
		"operator's calendar writable": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "rw", u == ProbeUser && c == "operator_1/calendar" }
			f.fail = hidePropfind("operator_1/calendar")
		}, "PUT operator_1/calendar/anarchy-probe.ics as the probe user: want 403, got 201", "alert probe_write: the probe user could write operator_1/calendar/anarchy-probe.ics (removed again)"},
		"old item, writable (412)": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.items["anna-k7q2x9/bookings/anarchy-probe.ics"] = `"old"`
			f.data["anna-k7q2x9/bookings/anarchy-probe.ics"] = probe.Object()
			f.rights = func(u, c string) (string, bool) { return "rw", u == ProbeUser && c == "anna-k7q2x9/bookings" }
			f.fail = hidePropfind("anna-k7q2x9/bookings")
		}, "want 403, got 412", "alert probe_write: the probe user could write anna-k7q2x9/bookings/anarchy-probe.ics (removed again)"},
		"someone else's item (412)": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.items["anna-k7q2x9/bookings/anarchy-probe.ics"] = `"old"`
			f.data["anna-k7q2x9/bookings/anarchy-probe.ics"] = "BEGIN:VCALENDAR\r\nUID:a-guest\r\nEND:VCALENDAR\r\n"
			f.rights = func(u, c string) (string, bool) { return "rw", u == ProbeUser && c == "anna-k7q2x9/bookings" }
			f.fail = hidePropfind("anna-k7q2x9/bookings")
		}, "want 403, got 412", "which holds an item that is not anarchy's probe: kept; fix the rights rule"},
		"delete fails": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "rw", u == ProbeUser && c == "operator_1/calendar" }
			hide := hidePropfind("operator_1/calendar")
			f.fail = func(m, p, u string) int {
				if m == "DELETE" && p == "operator_1/calendar/anarchy-probe.ics" {
					return 500
				}
				return hide(m, p, u)
			}
		}, "want 403, got 201", "deleting it failed (DELETE: status 500): delete it by hand"},
		"write-only rule": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "w", u == ProbeUser && c == "operator_1/calendar" }
		}, "want 403, got 201", "could write operator_1/calendar/anarchy-probe.ics (removed again)"},
		"positive control": {func(t *testing.T, e *Env, f *fakeRadicale) {
			f.rights = func(u, c string) (string, bool) { return "", u == ProbeUser && c == ProbeUser+"/control" }
		}, "positive control: PROPFIND anarchy_probe/control/ as anarchy_probe: status 403", ""},
		"not htpasswd": {func(t *testing.T, e *Env, f *fakeRadicale) { f.open = true },
			"a wrong password must get 401, got 207", ""},
		"service user cannot read": {func(t *testing.T, e *Env, f *fakeRadicale) {
			must(t, os.WriteFile(e.svcCred("anna-k7q2x9"), []byte("wrong\n"), 0o600))
		}, "tenant anna-k7q2x9: the service user must read the busy calendar: login as svc_anna-k7q2x9 failed (401): a wrong password", ""},
		"service password missing": {func(t *testing.T, e *Env, f *fakeRadicale) {
			must(t, os.Remove(e.svcCred("anna-k7q2x9")))
		}, "tenant anna-k7q2x9: service password", ""},
		"other login's missing home readable (404)": {func(t *testing.T, e *Env, f *fakeRadicale) {
			appendUsers(t, e, "zed_1:"+hashOf(t, "z")+"\n")
			f.rights = func(u, c string) (string, bool) { return "r", u == ProbeUser && strings.HasPrefix(c, "zed_1") }
			f.fail = func(m, p, u string) int { // zed_1 never logged in
				if u == "zed_1" {
					return 401
				}
				return 0
			}
		}, "PROPFIND zed_1/ as the probe user: want 403, got 404", ""},
		"unknown svc_ line": {func(t *testing.T, e *Env, f *fakeRadicale) {
			appendUsers(t, e, "SVC_Ghost:"+hashOf(t, "g")+"\n")
		}, `users file: login "svc_ghost" starts with svc_ but is not the service user of a tenant in the tenant list`, ""},
		"login a URL cannot hold": {func(t *testing.T, e *Env, f *fakeRadicale) {
			appendUsers(t, e, "john doe:"+hashOf(t, "j")+"\n")
		}, "caldav: bad path", ""},
		"Radicale elsewhere": {func(t *testing.T, e *Env, f *fakeRadicale) {
			p := e.Etc + "/anarchy.toml"
			must(t, os.WriteFile(p, []byte(strings.Replace(mustRead(t, p), f.srv.URL, "https://caldav.example.org", 1)), 0o600))
		}, "the helper reaches only a Radicale on this host", ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e, _, f := testEnvF(t)
			c.prep(t, e, f)
			err := e.Probe()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
			log := e.Log.(*bytes.Buffer).String()
			if c.alert != "" && !strings.Contains(log, c.alert) || c.alert == "" && log != "" {
				t.Errorf("log %q, want %q", log, c.alert)
			}
			if c.alert != "" && !strings.Contains(c.alert, "by hand") && !strings.Contains(c.alert, "kept") && f.itemCount() != 0 {
				t.Error("the probe item was not removed")
			}
			if strings.Contains(c.alert, "not anarchy's probe") && (f.itemCount() != 1 || strings.Contains(log, "by hand")) {
				t.Error("someone else's item was deleted")
			}
		})
	}
}

// The probe user is made when its line or its credential is missing or
// its login fails; nothing else in the users file changes.
func TestProbeUserMade(t *testing.T) {
	for name, prep := range map[string]func(t *testing.T, e *Env){
		"no credential": func(t *testing.T, e *Env) { must(t, os.Remove(e.probeCred())) },
		"no line": func(t *testing.T, e *Env) {
			p := e.usersPath(t)
			must(t, os.WriteFile(p, []byte(strings.Replace(mustRead(t, p), "anarchy_probe:"+lineHash(mustRead(t, p), ProbeUser)+"\n", "", 1)), 0o640))
		},
		"wrong credential": func(t *testing.T, e *Env) {
			must(t, os.WriteFile(e.probeCred(), []byte(strings.Repeat("y", 32)+"\n"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _ := testEnvF(t)
			prep(t, e)
			before := mustRead(t, e.usersPath(t))
			must(t, e.Probe())
			after := mustRead(t, e.usersPath(t))
			pw := strings.TrimSuffix(mustRead(t, e.probeCred()), "\n")
			if !bcryptOK(lineHash(after, ProbeUser), pw) || len(pw) != 32 {
				t.Error("probe user not made")
			}
			for _, u := range []string{"anna-k7q2x9", "svc_anna-k7q2x9", "operator_1"} {
				if lineHash(after, u) != lineHash(before, u) {
					t.Errorf("%s changed", u)
				}
			}
			if fi, _ := os.Stat(e.probeCred()); fi.Mode().Perm() != 0o600 {
				t.Errorf("credential mode %v", fi.Mode())
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(e.usersPath(t)), ".users.anarchy-old")); !os.IsNotExist(err) {
				t.Errorf("the old copy is left: %v", err)
			}
		})
	}
}

// An item left in the probe user's own collection by a crash is removed.
// A Radicale not on this host is refused before anything is written, also
// when the probe user would be made again.
func TestProbeURLBeforeWrite(t *testing.T) {
	e, _, f := testEnvF(t)
	must(t, os.Remove(e.probeCred()))
	p := e.Etc + "/anarchy.toml"
	must(t, os.WriteFile(p, []byte(strings.Replace(mustRead(t, p), f.srv.URL, "https://caldav.example.org", 1)), 0o600))
	before, users := snapshot(t, e.Etc), mustRead(t, e.usersPath(t))
	if err := e.Probe(); err == nil || !strings.Contains(err.Error(), "the helper reaches only a Radicale on this host") {
		t.Fatalf("%v", err)
	}
	if !reflect.DeepEqual(snapshot(t, e.Etc), before) || mustRead(t, e.usersPath(t)) != users {
		t.Error("a refused probe wrote")
	}
}

// A probe user whose credential cannot be written is not kept: the old
// users file is put back.
func TestProbeUserCredentialFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	e, _, _ := testEnvF(t)
	must(t, os.WriteFile(e.probeCred(), []byte(strings.Repeat("y", 32)+"\n"), 0o600))
	dir := filepath.Dir(e.probeCred())
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	before := mustRead(t, e.usersPath(t))
	if err := e.Probe(); err == nil || !strings.Contains(err.Error(), "live probe: probe user: credential:") {
		t.Fatalf("%v", err)
	}
	if mustRead(t, e.usersPath(t)) != before {
		t.Error("users file not put back")
	}
}

func TestProbeControlLeftover(t *testing.T) {
	e, _, f := testEnvF(t)
	f.colls[ProbeUser+"/control"] = true
	f.items[ProbeUser+"/control/anarchy-probe.ics"] = `"old"`
	f.data[ProbeUser+"/control/anarchy-probe.ics"] = probe.Object()
	must(t, e.Probe())
	if f.itemCount() != 0 {
		t.Error("leftover kept")
	}
}

// hidePropfind makes the probe user's PROPFIND of coll answer 403, so a
// test reaches the write probe of a collection it may read and write.
func hidePropfind(coll string) func(m, p, u string) int {
	return func(m, p, u string) int {
		if m == "PROPFIND" && p == coll && u == ProbeUser {
			return 403
		}
		return 0
	}
}
