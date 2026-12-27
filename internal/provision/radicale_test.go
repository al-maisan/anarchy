// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/config"
)

// TestRadicaleProbe runs the live probe against the Radicale of
// scripts/radicale-test.sh (design 6), which sets ANARCHY_RADICALE_URL and
// ANARCHY_RADICALE_USERS (the users file it reads, autodetect with one
// bcrypt line from its start). Without them the test is skipped. The first
// probe makes the probe user (a bcrypt line Radicale must check), the
// second reuses it; a lost credential makes it again. Its other users
// (synthetic, not tenants) must all give the probe user 403. Every other
// line stays as it was.
func TestRadicaleProbe(t *testing.T) {
	url, users := os.Getenv("ANARCHY_RADICALE_URL"), os.Getenv("ANARCHY_RADICALE_USERS")
	if url == "" || users == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	etc := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(etc, "tenants"), 0o750))
	must(t, os.MkdirAll(filepath.Join(etc, "credentials"), 0o700))
	main, err := os.ReadFile("../../examples/anarchy.toml")
	must(t, err)
	m := strings.Replace(string(main), `users_file = "/etc/radicale/users"`, `users_file = "`+users+`"`, 1)
	m = strings.Replace(m, `url = "http://127.0.0.1:5232"`, `url = "`+url+`"`, 1)
	if !strings.Contains(m, users) || !strings.Contains(m, url) {
		t.Fatal("users_file or url not found in the example")
	}
	must(t, os.WriteFile(filepath.Join(etc, "anarchy.toml"), []byte(m), 0o600))
	// The svc_ lines of the other Go tests' users would fail the probe as
	// no tenant's: list those users as tenants being added (no service
	// read, no probe target).
	l := &config.TenantList{V: 1}
	for _, line := range strings.Split(mustRead(t, users), "\n") {
		if u, ok := strings.CutPrefix(strings.SplitN(line, ":", 2)[0], "svc_"); ok {
			l.Tenants = append(l.Tenants, config.ListEntry{Name: u, Status: config.StatusAdding, RadicaleUser: u, AccountManaged: true, BusyCollection: u + "/calendar"})
		}
	}
	b, err := l.Marshal()
	must(t, err)
	must(t, os.WriteFile(filepath.Join(etc, "tenants.list"), b, 0o640))
	others := func() string { // the users file without the probe user's line
		var keep []string
		for _, l := range strings.Split(mustRead(t, users), "\n") {
			if !strings.HasPrefix(l, ProbeUser+":") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	before := others()
	out, log := &bytes.Buffer{}, &bytes.Buffer{}
	e := &Env{Etc: etc, Gid: os.Getgid(), Rand: rand.Reader, Out: out, Log: log}
	cred := filepath.Join(etc, "credentials", "probe")
	var lines []string
	for i, lose := range []bool{false, false, true} {
		if lose {
			must(t, os.Remove(cred))
		}
		if err := e.Probe(); err != nil {
			t.Fatalf("probe %d: %v (log: %s)", i, err, log)
		}
		if !strings.Contains(out.String(), "anarchy-provision: live probe: ok") {
			t.Fatalf("probe %d: %s", i, out)
		}
		line := ""
		for _, l := range strings.Split(mustRead(t, users), "\n") {
			if strings.HasPrefix(l, ProbeUser+":$2a$10$") {
				line = l
			}
		}
		if line == "" {
			t.Fatalf("probe %d: no bcrypt line of the probe user", i)
		}
		lines = append(lines, line)
	}
	switch {
	case lines[0] != lines[1]:
		t.Error("the second probe made the probe user again")
	case lines[1] == lines[2]:
		t.Error("a lost credential did not make the probe user again")
	case others() != before:
		t.Error("the probe changed another line of the users file")
	case log.Len() > 0:
		t.Errorf("alerts: %s", log)
	}
}
