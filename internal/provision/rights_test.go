// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/probe"
)

const rightsTenant = "anna-k7q2x9"

// ownRadicale starts a Radicale of its own (the Python of
// scripts/radicale-test.sh, ANARCHY_RADICALE_PYTHON) with the rights given,
// on a free port of 127.0.0.1, with the operator (bcrypt), one tenant and
// its service user, and the tenant's busy calendar and bookings. It returns
// its URL, users file and the users' password.
func ownRadicale(t *testing.T, rights string) (url, users, pw string) {
	t.Helper()
	py := os.Getenv("ANARCHY_RADICALE_PYTHON")
	if py == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	dir := t.TempDir()
	b := make([]byte, 16)
	must(t, readRand(b))
	pw = hex.EncodeToString(b)
	hash := exec.Command(py, "-I", "-c", "import sys, bcrypt; print(bcrypt.hashpw(sys.stdin.buffer.read(), bcrypt.gensalt(4)).decode())")
	hash.Stdin = strings.NewReader(pw)
	bc, err := hash.Output()
	must(t, err)
	users = filepath.Join(dir, "users")
	must(t, os.WriteFile(users, []byte(fmt.Sprintf("op-r4t6y8:%s%s:%s\nsvc_%s:%s\n", bc, rightsTenant, pw, rightsTenant, pw)), 0o600))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := ln.Addr().String()
	must(t, ln.Close())
	conf := filepath.Join(dir, "config")
	must(t, os.WriteFile(conf, []byte(fmt.Sprintf("[server]\nhosts = %s\n[auth]\ntype = htpasswd\nhtpasswd_filename = %s\nhtpasswd_encryption = autodetect\n%s\n[storage]\nfilesystem_folder = %s\n[web]\ntype = none\n[logging]\nlevel = error\n",
		addr, users, rights, filepath.Join(dir, "collections"))), 0o600))
	cmd := exec.Command(py, "-m", "radicale", "--config", conf)
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	url = "http://" + addr
	for i := 0; ; i++ { // ready: our own Radicale answers our own login
		if code, _ := do(url, rightsTenant, pw, "PROPFIND", "/"+rightsTenant+"/", "", "Depth", "0"); code == http.StatusMultiStatus {
			break
		}
		if i == 100 {
			t.Fatal("Radicale did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, c := range []string{"calendar", "bookings"} {
		if code, _ := do(url, rightsTenant, pw, "MKCALENDAR", "/"+rightsTenant+"/"+c+"/", ""); code != http.StatusCreated {
			t.Fatalf("MKCALENDAR %s: %d", c, code)
		}
	}
	return url, users, pw
}

func readRand(b []byte) error { _, err := rand.Read(b); return err }

func do(base, user, pw, method, path, body string, hdr ...string) (int, error) {
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(user, pw)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// probeEnv is an /etc/anarchy for the Radicale at url: the tenant active,
// its service password in place.
func probeEnv(t *testing.T, url, users, pw string) (*Env, *bytes.Buffer) {
	t.Helper()
	etc := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(etc, "tenants"), 0o750))
	must(t, os.MkdirAll(filepath.Join(etc, "credentials", "radicale"), 0o700))
	main, err := os.ReadFile("../../examples/anarchy.toml")
	must(t, err)
	m := strings.Replace(string(main), `users_file = "/etc/radicale/users"`, `users_file = "`+users+`"`, 1)
	m = strings.Replace(m, `url = "http://127.0.0.1:5232"`, `url = "`+url+`"`, 1)
	if !strings.Contains(m, users) || !strings.Contains(m, url) {
		t.Fatal("users_file or url not found in the example")
	}
	must(t, os.WriteFile(filepath.Join(etc, "anarchy.toml"), []byte(m), 0o600))
	l := &config.TenantList{V: 1, Tenants: []config.ListEntry{{Name: rightsTenant, Status: config.StatusActive, RadicaleUser: rightsTenant,
		AccountManaged: true, BusyCollection: rightsTenant + "/calendar"}}}
	b, err := l.Marshal()
	must(t, err)
	must(t, os.WriteFile(filepath.Join(etc, "tenants.list"), b, 0o640))
	e := &Env{Etc: etc, Gid: os.Getgid(), Rand: rand.Reader, Out: &bytes.Buffer{}, Log: &bytes.Buffer{}}
	must(t, os.WriteFile(e.svcCred(rightsTenant), []byte(pw+"\n"), 0o600))
	return e, e.Log.(*bytes.Buffer)
}

// The live probe against a real Radicale with wrong rights (design 6,
// "Tenants"): "authenticated" rights, a too-wide read rule, a rule that
// lets the probe user write (the item answers 201, or 412 when an old item
// is there), and a broken positive control are all refused, each with its
// reason; the shipped rights pass.
func TestRadicaleProbeRights(t *testing.T) {
	shipped, err := os.ReadFile("../../examples/radicale/rights")
	must(t, err)
	// before and after: own rules around the shipped ones (the first match
	// wins; the file says own rules go after rule 3).
	rules := func(before, after string) func(dir string) string {
		return func(dir string) string {
			p := filepath.Join(dir, "rights")
			must(t, os.WriteFile(p, []byte(before+"\n"+string(shipped)+"\n"+after), 0o600))
			return "[rights]\ntype = from_file\nfile = " + p
		}
	}
	file := func(before string) func(dir string) string { return rules(before, "") }
	writes := func(perm string) string {
		return "[w]\nuser: " + ProbeUser + "\ncollection: " + rightsTenant + "/bookings\npermissions: " + perm + "\n"
	}
	const wrote = "anarchy-provision: alert probe_write: the probe user could write " + rightsTenant + "/bookings/" + probe.Name
	for name, c := range map[string]struct {
		rights   func(dir string) string
		leftover bool   // an item under the probe's name in the tenant's bookings
		want     string // "" passes
		alert    string // the whole alert line, without its newline
		item     int    // the tenant's GET of the probe's name in its bookings afterwards (0: not checked)
	}{
		"shipped":       {rights: file(""), want: ""},
		"authenticated": {rights: func(string) string { return "[rights]\ntype = authenticated" }, want: "too wide"},
		"too wide":      {rights: rules("", "[wide]\nuser: .+\ncollection: .+\npermissions: Rr\n"), want: "want 403, got 207: a rule of the rights file is too wide"},
		"probe writes":  {rights: file(writes("w")), want: "want 403, got 201: a rule of the rights file is too wide", alert: wrote + " (removed again)", item: 404},
		"old item, 412": {rights: file(writes("w")), leftover: true, want: "want 403, got 412: a rule of the rights file is too wide", alert: wrote + ", and deleting it failed (GET: status 403): delete it by hand", item: 200},
		"no control":    {rights: file("[noctl]\nuser: " + ProbeUser + "\ncollection: " + ProbeUser + "/control(/.*)?\npermissions: r\n"), want: "positive control"},
	} {
		t.Run(name, func(t *testing.T) {
			url, users, pw := ownRadicale(t, c.rights(t.TempDir()))
			if c.leftover {
				if code, _ := do(url, rightsTenant, pw, "PUT", "/"+rightsTenant+"/bookings/"+probe.Name, probe.Object(), "Content-Type", "text/calendar"); code != http.StatusCreated {
					t.Fatalf("leftover: %d", code)
				}
			}
			e, log := probeEnv(t, url, users, pw)
			err := e.Probe()
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v (log: %s)", err, log)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("got %v, want %q", err, c.want)
			case log.String() != c.alert+map[bool]string{true: "\n"}[c.alert != ""]:
				t.Errorf("log %q, want %q", log, c.alert)
			}
			if c.item != 0 {
				if code, _ := do(url, rightsTenant, pw, "GET", "/"+rightsTenant+"/bookings/"+probe.Name, ""); code != c.item {
					t.Errorf("GET of the probe's item: %d, want %d", code, c.item)
				}
			}
		})
	}
}
