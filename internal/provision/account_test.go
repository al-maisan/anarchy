// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
)

var passRe = regexp.MustCompile(`password \(shown only now; hand it to the tenant\): ([A-Za-z0-9]{32})\n`)

// whole checks that tenant name is complete (design 3.17): active, both
// users lines with bcrypt hashes of the passwords given out (the tenant's
// printed once, the service password in its credential), the home, the
// calendar and bookings made, the default config there, no old copy or
// temp file of the users file left, the users file's mode kept.
func whole(t *testing.T, e *Env, f *fakeRadicale, name, out string) {
	t.Helper()
	if g := loadList(t, e).Entry(name); g == nil || g.Status != config.StatusActive {
		t.Fatalf("entry %+v", g)
	}
	users, err := os.ReadFile(e.usersPath(t))
	must(t, err)
	m := passRe.FindStringSubmatch(out)
	if m == nil || strings.Count(out, m[1]) != 1 {
		t.Fatalf("tenant password not printed once: %q", out)
	}
	if !bcryptOK(lineHash(string(users), name), m[1]) {
		t.Error("the printed password does not log in")
	}
	pw, err := os.ReadFile(e.svcCred(name))
	must(t, err)
	if !bcryptOK(lineHash(string(users), "svc_"+name), strings.TrimSuffix(string(pw), "\n")) {
		t.Error("the service credential does not log in")
	}
	fi, _ := os.Stat(e.svcCred(name))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("service credential mode %v", fi.Mode())
	}
	for _, c := range []string{name, name + "/calendar", name + "/bookings"} {
		if !f.has(c) {
			t.Errorf("collection %s not made", c)
		}
	}
	if b, err := os.ReadFile(e.file(name)); err != nil || !bytes.Equal(b, emptyTenant(name)) {
		t.Errorf("default config: %q %v", b, err)
	}
	if fi, _ := os.Stat(e.usersPath(t)); fi.Mode().Perm() != 0o640 {
		t.Errorf("users file mode %v", fi.Mode())
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(e.usersPath(t)), ".users.*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if f.itemCount() != 0 {
		t.Error("a probe item is left")
	}
}

func TestAddAccount(t *testing.T) {
	e, out, f := testEnvF(t)
	must(t, e.Add("ben", "", ""))
	whole(t, e, f, "ben-bcd234", out.String())
	if l := lineHash(mustRead(t, e.usersPath(t)), "anna-k7q2x9"); !bcryptOK(l, annaPass) {
		t.Error("another tenant's line changed")
	}
}

func mustRead(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	must(t, err)
	return string(b)
}

// Killed after each step of add, then resumed: one whole tenant. Before
// the list entry there is none.
func TestAddKilledAfterEachStep(t *testing.T) {
	for _, step := range []string{"list", "users", "first-login", "bookings", "service-password", "config"} {
		t.Run(step, func(t *testing.T) {
			e, out, f := testEnvF(t)
			killed := errors.New("killed")
			e.hook = func(s string) error {
				if s == step {
					return killed
				}
				return nil
			}
			if err := e.Add("ben", "", ""); !errors.Is(err, killed) {
				t.Fatalf("add: %v", err)
			}
			if g := loadList(t, e).Entry("ben-bcd234"); g == nil || g.Status != config.StatusAdding {
				t.Fatalf("after the kill: %+v", g)
			}
			e.hook = nil
			out.Reset()
			must(t, e.Resume("ben-bcd234"))
			whole(t, e, f, "ben-bcd234", out.String())
		})
	}
	// A failed probe comes before the entry: no tenant at all.
	e, _, f := testEnvF(t)
	f.plain = true
	if err := e.Add("ben", "", ""); err == nil {
		t.Fatal("added without a working probe")
	}
	if loadList(t, e).Entry("ben-bcd234") != nil {
		t.Error("an entry without a working probe")
	}
}

// password skips the bytes 248 to 255 (they would favour A to H) and maps
// the rest modulo 62.
func TestPassword(t *testing.T) {
	in := []byte{248, 255, 0, 61, 62, 247}
	for len(in) < 6+passLen {
		in = append(in, 1)
	}
	e := &Env{Rand: &byteReader{b: in}}
	p, err := e.password()
	must(t, err)
	if want := "A9A9" + strings.Repeat("B", passLen-4); p != want {
		t.Errorf("%q, want %q", p, want)
	}
	if _, err := (&Env{Rand: &byteReader{b: []byte{1, 2}}}).password(); err == nil || !strings.Contains(err.Error(), "random:") {
		t.Errorf("short random: %v", err)
	}
}

func TestResumeRefused(t *testing.T) {
	e, _ := testEnv(t)
	for n, want := range map[string]string{"anna-k7q2x9": "status active; --resume is only for status adding",
		"nobody-a1b2c3": "not in the tenant list", "x/y": "not a tenant name", "old-a1b2c3": "not in the tenant list"} {
		if err := e.Resume(n); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", n, err, want)
		}
	}
}

// Radicale cannot check a bcrypt line under htpasswd_encryption plain (or
// md5: 401) or under autodetect started without a bcrypt line (500): the
// test login fails, the old users file is put back, an alert is raised and
// add refuses with the reason.
func TestBcryptUncheckedRefused(t *testing.T) {
	const want = "Radicale cannot check bcrypt lines"
	for _, mode := range []string{"plain", "noBcrypt"} {
		e, _, f := testEnvF(t)
		f.plain, f.noBcrypt = mode == "plain", mode == "noBcrypt"
		before := mustRead(t, e.usersPath(t))
		if err := e.Add("ben", "", ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", mode, err)
		}
		if mustRead(t, e.usersPath(t)) != before {
			t.Errorf("%s: users file not put back", mode)
		}
		// The probe passes (every line is plain here), then the new
		// tenant's bcrypt line fails its test login: put back and alerted.
		e2, _, f2 := testEnvF(t)
		f2.plain, f2.noBcrypt = f.plain, f.noBcrypt
		p := e2.usersPath(t)
		plain := "anna-k7q2x9:" + annaPass + "\nsvc_anna-k7q2x9:" + svcPass + "\noperator_1:" + opPass + "\nanarchy_probe:" + prbPass + "\n"
		must(t, os.WriteFile(p, []byte(plain), 0o640))
		before = mustRead(t, p)
		if err := e2.Add("ben", "", ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", mode, err)
		}
		if mustRead(t, p) != before || !strings.Contains(e2.Log.(*bytes.Buffer).String(), "alert users_file: test login failed; the old users file is back") {
			t.Errorf("%s: not put back or no alert: %s", mode, e2.Log)
		}
	}
}

func TestAddProbeUserRefused(t *testing.T) {
	e, _ := testEnv(t)
	if err := e.Add("x", ProbeUser, ""); err == nil || !strings.Contains(err.Error(), "the probe user is never a tenant") {
		t.Errorf("%v", err)
	}
}

// A second command waits for the lock, and gives up after LockWait.
func TestLockWait(t *testing.T) {
	e, _ := testEnv(t)
	unlock, err := core.Lock(filepath.Join(e.Etc, "provision.lock"))
	must(t, err)
	e.LockWait = 5 * time.Second
	go func() { time.Sleep(300 * time.Millisecond); unlock() }()
	start := time.Now()
	must(t, e.Probe())
	if time.Since(start) < 250*time.Millisecond {
		t.Error("did not wait")
	}
	unlock2, err := core.Lock(filepath.Join(e.Etc, "provision.lock"))
	must(t, err)
	defer unlock2()
	e.LockWait = 300 * time.Millisecond
	if err := e.Probe(); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("%v", err)
	}
}

func TestEditUsers(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "users")
	orig := "# c\n\nanna:h1\n#bob:old\nbob:h2\ncarl:h3"
	must(t, os.WriteFile(p, []byte(orig), 0o640))
	ed, err := editUsers(p, map[string]string{"bob": "bob:new", "carl": "", "dora": "dora:h4", "abe": "abe:h5"})
	must(t, err)
	if got, want := mustRead(t, p), "# c\n\nanna:h1\n#bob:old\nbob:new\nabe:h5\ndora:h4\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	var st syscall.Stat_t
	must(t, syscall.Stat(p, &st))
	if os.FileMode(st.Mode).Perm() != 0o640 || int(st.Uid) != os.Getuid() {
		t.Errorf("mode %o uid %d", st.Mode, st.Uid)
	}
	if fi, err := os.Stat(ed.backup); err != nil || fi.Mode().Perm() != 0o600 || mustRead(t, ed.backup) != orig {
		t.Errorf("old copy: %v %v", fi, err)
	}
	must(t, ed.restore())
	if mustRead(t, p) != orig {
		t.Error("not restored")
	}
	must(t, syscall.Stat(p, &st))
	if os.FileMode(st.Mode).Perm() != 0o640 {
		t.Errorf("restored mode %o", st.Mode)
	}
	// Refused, never renamed in: a file with repeated users, an edit that
	// repeats one (in another case), a line that does not parse.
	for name, c := range map[string]struct {
		file string
		set  map[string]string
		want string
	}{
		"repeated":       {"a:1\na:2\n", map[string]string{"b": "b:1"}, "a login repeated"},
		"repeated case":  {"Anna:1\n", map[string]string{"anna": "anna:1"}, "after the edit: users file: line 2: a login repeated"},
		"bad line":       {"a:1\n", map[string]string{"b": "b"}, "after the edit"},
		"bad characters": {"a:1\n", map[string]string{"b": "b:\r1"}, "after the edit"},
	} {
		must(t, os.WriteFile(p, []byte(c.file), 0o640))
		if _, err := editUsers(p, c.set); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if mustRead(t, p) != c.file {
			t.Errorf("%s: file changed", name)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".users.*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A hand edit between the read and the rename is not lost: the edit starts
// again; a file that keeps changing is refused.
func TestEditUsersHandEdit(t *testing.T) {
	t.Cleanup(func() { beforeRename = nil })
	p := filepath.Join(t.TempDir(), "users")
	must(t, os.WriteFile(p, []byte("anna:h1\n"), 0o640))
	n := 0
	beforeRename = func() {
		if n++; n == 1 {
			must(t, os.WriteFile(p, []byte("anna:h1\neve:h9\n"), 0o640))
		}
	}
	ed, err := editUsers(p, map[string]string{"bob": "bob:h2"})
	must(t, err)
	ed.done()
	if got := mustRead(t, p); got != "anna:h1\neve:h9\nbob:h2\n" || n != 2 {
		t.Errorf("got %q after %d tries", got, n)
	}
	beforeRename = func() {
		n++
		must(t, os.WriteFile(p, []byte("anna:h1\n"+strings.Repeat("z", n)+":1\n"), 0o640))
	}
	if _, err := editUsers(p, map[string]string{"bob": "bob:h3"}); err == nil || !strings.Contains(err.Error(), "changed during 5 tries") {
		t.Errorf("%v", err)
	}
	if strings.Contains(mustRead(t, p), "bob:h3") {
		t.Error("renamed in over a hand edit")
	}
}
