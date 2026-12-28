// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/config"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/slots"

	"golang.org/x/crypto/bcrypt"
)

// byteReader gives the bytes, then crypto/rand's when more is set, else
// fails.
type byteReader struct {
	b    []byte
	more bool
}

func (r *byteReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 && r.more {
		return rand.Read(p)
	}
	if len(r.b) == 0 {
		return 0, errors.New("no more random bytes")
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// draw is the random bytes that make the characters s (each of a-z0-9).
func draw(s string) []byte {
	var b []byte
	for _, c := range []byte(s) {
		b = append(b, byte(strings.IndexByte(randChars, c)))
	}
	return b
}

// Passwords of the users the test env starts with.
const (
	annaPass = "annaannaannaannaannaannaannaanna"
	svcPass  = "svcsvcsvcsvcsvcsvcsvcsvcsvcsvcsv"
	opPass   = "opopopopopopopopopopopopopopopop"
	prbPass  = "prbprbprbprbprbprbprbprbprbprbpr"
)

func hashOf(t *testing.T, p string) string {
	h, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.MinCost)
	must(t, err)
	return string(h)
}

// testEnv is an /etc/anarchy with the example main config pointing to a
// fake Radicale, its users file, a list with tenant anna-k7q2x9 (its
// collections and service password), the operator's user operator_1, and
// the probe user with its credential.
func testEnv(t *testing.T) (*Env, *bytes.Buffer) {
	e, out, _ := testEnvF(t)
	return e, out
}

func testEnvF(t *testing.T) (*Env, *bytes.Buffer, *fakeRadicale) {
	t.Helper()
	root := t.TempDir()
	etc := filepath.Join(root, "etc")
	for _, d := range []string{filepath.Join(etc, "tenants"), filepath.Join(etc, "credentials", "radicale")} {
		must(t, os.MkdirAll(d, 0o750))
	}
	main, err := os.ReadFile("../../examples/anarchy.toml")
	must(t, err)
	users := filepath.Join(root, "users")
	f := newFake(t, users)
	m := strings.Replace(string(main), `users_file = "/etc/radicale/users"`, `users_file = "`+users+`"`, 1)
	m = strings.Replace(m, `url = "http://127.0.0.1:5232"`, `url = "`+f.srv.URL+`"`, 1)
	if !strings.Contains(m, users) || !strings.Contains(m, f.srv.URL) {
		t.Fatal("users_file or url not found in the example")
	}
	must(t, os.WriteFile(filepath.Join(etc, "anarchy.toml"), []byte(m), 0o600))
	must(t, os.WriteFile(users, []byte("# Radicale users\n\nanna-k7q2x9:"+hashOf(t, annaPass)+"\nsvc_anna-k7q2x9:"+hashOf(t, svcPass)+
		"\noperator_1:"+hashOf(t, opPass)+"\nanarchy_probe:"+hashOf(t, prbPass)+"\n"), 0o640))
	must(t, os.WriteFile(filepath.Join(etc, "credentials", "radicale", "svc_anna-k7q2x9"), []byte(svcPass+"\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(etc, "credentials", "probe"), []byte(prbPass+"\n"), 0o600))
	for _, c := range []string{"anna-k7q2x9", "anna-k7q2x9/calendar", "anna-k7q2x9/bookings", "operator_1", "operator_1/calendar", "operator_1/Work.cal", "anarchy_probe"} {
		f.colls[c] = true
	}
	l := &config.TenantList{V: 1, Tenants: []config.ListEntry{{Name: "anna-k7q2x9", Status: config.StatusActive,
		RadicaleUser: "anna-k7q2x9", AccountManaged: true, BusyCollection: "anna-k7q2x9/calendar"}}, Deleted: []string{"old-a1b2c3"}}
	b, err := l.Marshal()
	must(t, err)
	must(t, os.WriteFile(filepath.Join(etc, "tenants.list"), b, 0o640))
	tf, err := os.ReadFile("../../examples/tenant.example.toml")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"), tf, 0o640))
	out, log := &bytes.Buffer{}, &bytes.Buffer{}
	t.Cleanup(func() {
		if t.Failed() && log.Len() > 0 {
			t.Logf("log: %s", log)
		}
	})
	return &Env{Etc: etc, Gid: os.Getgid(), Rand: &byteReader{b: draw("bcd234"), more: true}, Out: out, Log: log}, out, f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *Env) usersPath(t *testing.T) string {
	m, err := config.LoadMain(filepath.Join(e.Etc, "anarchy.toml"))
	must(t, err)
	return m.Radicale.UsersFile
}

// snapshot is every file under etc with its bytes, to show that a refused
// command wrote nothing.
func snapshot(t *testing.T, etc string) map[string]string {
	t.Helper()
	files := map[string]string{}
	must(t, filepath.Walk(etc, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || fi.Name() == "provision.lock" {
			return err
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	}))
	return files
}

func same(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func loadList(t *testing.T, e *Env) *config.TenantList {
	t.Helper()
	l, err := config.LoadTenantList(e.list())
	must(t, err)
	return l
}

func TestAddManaged(t *testing.T) {
	e, out := testEnv(t)
	// Bytes 252..255 would bias the draw: they are skipped.
	e.Rand = &byteReader{b: append([]byte{252, 255}, draw("bcd234")...), more: true}
	must(t, e.Add("ben", "", ""))
	l := loadList(t, e)
	got := l.Entry("ben-bcd234")
	want := config.ListEntry{Name: "ben-bcd234", Status: config.StatusActive, RadicaleUser: "ben-bcd234", AccountManaged: true, BusyCollection: "ben-bcd234/calendar"}
	if got == nil || *got != want {
		t.Fatalf("entry %+v", got)
	}
	if l.Entry("anna-k7q2x9") == nil || len(l.Deleted) != 1 {
		t.Error("other entries lost")
	}
	for _, p := range []string{e.list(), e.file("ben-bcd234")} {
		fi, err := os.Stat(p)
		must(t, err)
		if fi.Mode().Perm() != 0o640 || int(fi.Sys().(*syscall.Stat_t).Gid) != e.Gid {
			t.Errorf("%s: mode %v", p, fi.Mode())
		}
	}
	b, _ := os.ReadFile(e.file("ben-bcd234"))
	if !bytes.Equal(b, emptyTenant("ben-bcd234")) {
		t.Errorf("default config %q", b)
	}
	if o := out.String(); !strings.Contains(o, "tenant ben-bcd234 added; its page is off") || !strings.Contains(o, "busy calendar: ben-bcd234/calendar") ||
		strings.Contains(o, "rights file") {
		t.Errorf("output %q", o)
	}
	// The new page loads nothing until its settings are set (design 3.6).
	m, _ := config.LoadMain(filepath.Join(e.Etc, "anarchy.toml"))
	set, err := config.LoadTenants(e.tenants(), l, m)
	must(t, err)
	for _, tn := range set.Tenants {
		if tn.Name == "ben-bcd234" && tn.Err == nil {
			t.Error("the default config loads")
		}
	}
}

// A new tenant's page offers no slots until hours are set: its settings
// without windows load, and give no free slot.
func TestNewTenantNoSlots(t *testing.T) {
	e, _ := testEnv(t)
	must(t, e.Add("ben", "", ""))
	tf, _ := os.ReadFile("../../examples/tenant.example.toml")
	noWin := string(tf[:bytes.Index(tf, []byte("[windows]"))])
	must(t, e.Set("ben-bcd234", strings.NewReader(noWin)))
	m, _ := config.LoadMain(filepath.Join(e.Etc, "anarchy.toml"))
	set, err := config.LoadTenants(e.tenants(), loadList(t, e), m)
	must(t, err)
	for _, tn := range set.Tenants {
		if tn.Name != "ben-bcd234" {
			continue
		}
		if tn.Err != nil {
			t.Fatal(tn.Err)
		}
		days, err := tn.Settings.Windows.Days()
		must(t, err)
		loc, _ := time.LoadLocation(tn.Settings.TimeZone)
		p := slots.Params{Loc: loc, Days: days, Slot: tn.Settings.SlotLength.D(), Buffer: tn.Settings.Buffer.D(),
			MinNotice: tn.Settings.MinNotice.D(), Horizon: tn.Settings.Horizon.D()}
		if free := slots.Free(p, time.Now(), nil); len(free) != 0 {
			t.Errorf("%d slots without hours", len(free))
		}
		return
	}
	t.Fatal("tenant not loaded")
}

// An existing user with its own calendar: the first try fails until the
// two printed rules are in the rights file (the service user cannot read
// the calendar); the users file is put back. With the rules, --resume
// finishes: the svc_ line and password are made, the user's own line is
// untouched, bookings is made.
func TestAddExistingUser(t *testing.T) {
	e, out, f := testEnvF(t)
	users := e.usersPath(t)
	before, _ := os.ReadFile(users)
	err := e.Add("op", "operator_1", "operator_1/Work.cal")
	if err == nil || !strings.Contains(err.Error(), "the service user must read the busy calendar") || !strings.Contains(err.Error(), "--resume") {
		t.Fatalf("without the rules: %v", err)
	}
	if after, _ := os.ReadFile(users); string(after) != string(before) {
		t.Error("the users file was not put back")
	}
	if !strings.Contains(e.Log.(*bytes.Buffer).String(), "alert users_file: test login failed; the old users file is back") {
		t.Errorf("no alert: %s", e.Log)
	}
	if g := loadList(t, e).Entry("op-bcd234"); g == nil || g.Status != config.StatusAdding {
		t.Fatalf("entry %+v", g)
	}
	o := out.String()
	for _, w := range []string{"[svc-calendar-operator_1]\nuser: svc_operator_1\ncollection: operator_1/Work\\.cal\npermissions: r\n",
		"[svc-no-calendar-operator_1]\nuser: svc_operator_1\ncollection: operator_1/calendar\npermissions:\n"} {
		if !strings.Contains(o, w) {
			t.Errorf("output lacks %q:\n%s", w, o)
		}
	}
	f.rights = func(user, coll string) (string, bool) { // the two rules, before rule 1
		if user == "svc_operator_1" && coll == "operator_1/Work.cal" {
			return "r", true
		}
		return "", user == "svc_operator_1" && coll == "operator_1/calendar"
	}
	out.Reset()
	must(t, e.Resume("op-bcd234"))
	want := config.ListEntry{Name: "op-bcd234", Status: config.StatusActive, RadicaleUser: "operator_1", BusyCollection: "operator_1/Work.cal"}
	if got := loadList(t, e).Entry("op-bcd234"); got == nil || *got != want {
		t.Fatalf("entry %+v", got)
	}
	after, _ := os.ReadFile(users)
	if !strings.Contains(string(after), "\noperator_1:"+lineHash(string(before), "operator_1")+"\n") {
		t.Error("the existing user's line changed")
	}
	pw, err := os.ReadFile(e.svcCred("operator_1"))
	must(t, err)
	if !bcryptOK(lineHash(string(after), "svc_operator_1"), strings.TrimSuffix(string(pw), "\n")) || !f.has("operator_1/bookings") {
		t.Error("service user or bookings not made")
	}
	if o := out.String(); !strings.Contains(o, "Radicale user: operator_1 (existing, its password unchanged)") || strings.Contains(o, "password (shown") {
		t.Errorf("output %q", o)
	}
	// Without --calendar: <user>/calendar, no rules to add.
	e2, out2 := testEnv(t)
	must(t, e2.Add("op", "operator_1", ""))
	if g := loadList(t, e2).Entry("op-bcd234"); g == nil || g.BusyCollection != "operator_1/calendar" || g.Status != config.StatusActive || strings.Contains(out2.String(), "rights file") {
		t.Errorf("default calendar: %+v %s", g, out2.String())
	}
}

// lineHash is the hash of login's line in a users file.
func lineHash(users, login string) string {
	for _, l := range strings.Split(users, "\n") {
		if u, h, ok := strings.Cut(l, ":"); ok && u == login {
			return h
		}
	}
	return ""
}

func bcryptOK(hash, pass string) bool {
	return hash != "" && bcrypt.CompareHashAndPassword([]byte(hash), []byte(pass)) == nil
}

// Every refusal of add, each with its rule; none writes anything.
func TestAddRefused(t *testing.T) {
	cases := map[string]struct {
		base, user, cal string
		prep            func(t *testing.T, e *Env)
		want            string
	}{
		"empty name":       {base: "", want: "want 1 to 23"},
		"leading hyphen":   {base: "-ben", want: "want 1 to 23"},
		"trailing hyphen":  {base: "ben-", want: "want 1 to 23"},
		"double hyphen":    {base: "be--n", want: "want 1 to 23"},
		"upper case":       {base: "Ben", want: "want 1 to 23"},
		"underscore":       {base: "b_n", want: "want 1 to 23"},
		"space":            {base: "be n", want: "want 1 to 23"},
		"newline":          {base: "ben\n", want: "want 1 to 23"},
		"non-ASCII":        {base: "bеn", want: "want 1 to 23"},
		"too long":         {base: strings.Repeat("a", 24), want: "want 1 to 23"},
		"calendar alone":   {base: "ben", cal: "ben/calendar", want: "--calendar needs --existing-user"},
		"user svc_":        {base: "ben", user: "svc_anna-k7q2x9", want: "not starting with svc_"},
		"user upper":       {base: "ben", user: "Operator_1", want: "--existing-user"},
		"user short":       {base: "ben", user: "op", want: "--existing-user"},
		"user colon":       {base: "ben", user: "op:1", want: "--existing-user"},
		"user unknown":     {base: "ben", user: "nobody_1", want: "not in Radicale's users file"},
		"user of a tenant": {base: "ben", user: "anna-k7q2x9", want: "already the Radicale user of tenant anna-k7q2x9"},
		"user in other case": {base: "ben", user: "carl_1", want: "--existing-user carl_1: not in Radicale's users file",
			prep: func(t *testing.T, e *Env) { appendUsers(t, e, "Carl_1:$2y$05$q\n") }},
		"full with files": {base: "ben", want: "100 tenants and tenant files, at most 100",
			prep: func(t *testing.T, e *Env) {
				l := loadList(t, e)
				for i := len(l.Tenants); i < 98; i++ {
					n := fmt.Sprintf("t-%06d", i)
					l.Tenants = append(l.Tenants, config.ListEntry{Name: n, Status: config.StatusActive, RadicaleUser: n, AccountManaged: true, BusyCollection: n + "/calendar"})
				}
				must(t, e.writeList(l))
				must(t, os.WriteFile(e.file("lost-a1b2c3"), nil, 0o640)) // not in the list
				must(t, os.WriteFile(e.file("Bad"), nil, 0o640))         // not a tenant name
			}},
		"quarter rule": {base: "ben", want: "these pages would go off (quarter rule of mails_day / confirm_mails_day): anna-k7q2x9",
			prep: func(t *testing.T, e *Env) {
				tf, _ := os.ReadFile("../../examples/tenant.example.toml")
				must(t, os.WriteFile(e.file("anna-k7q2x9"), append([]byte("mails_day = 71\n"), tf...), 0o640))
				for _, n := range []string{"b-111111", "c-222222"} { // 3 now, 4 with the add
					must(t, os.WriteFile(e.file(n), nil, 0o640))
				}
			}},
		"calendar bookings":  {base: "ben", user: "operator_1", cal: "operator_1/bookings", want: "bookings collection"},
		"calendar elsewhere": {base: "ben", user: "operator_1", cal: "anna-k7q2x9/calendar", want: "want <radicale user>/<collection>"},
		"calendar nested":    {base: "ben", user: "operator_1", cal: "operator_1/a/b", want: "the collection is"},
		"unknown svc_ line": {base: "ben", want: `login "svc_ghost" starts with svc_`,
			prep: func(t *testing.T, e *Env) { appendUsers(t, e, "svc_ghost:$2y$05$q\n") }},
		"unknown SVC_ line": {base: "ben", want: `login "svc_ghost" starts with svc_`,
			prep: func(t *testing.T, e *Env) { appendUsers(t, e, "SVC_Ghost:$2y$05$q\n") }},
		"svc_ of a deleted tenant": {base: "ben", want: `login "svc_old-a1b2c3" starts with svc_`,
			prep: func(t *testing.T, e *Env) { appendUsers(t, e, "svc_old-a1b2c3:$2y$05$q\n") }},
		"users file missing": {base: "ben", want: "users file",
			prep: func(t *testing.T, e *Env) { must(t, os.Remove(e.usersPath(t))) }},
		"users file symlink": {base: "ben", want: "symbolic links",
			prep: func(t *testing.T, e *Env) {
				p := e.usersPath(t)
				must(t, os.Rename(p, p+".real"))
				must(t, os.Symlink(p+".real", p))
			}},
		"users file repeated login": {base: "ben", want: "a login repeated",
			prep: func(t *testing.T, e *Env) { appendUsers(t, e, "Operator_1:$2y$05$q\n") }},
		"list broken": {base: "ben", want: "tenant list",
			prep: func(t *testing.T, e *Env) { must(t, os.WriteFile(e.list(), []byte("{}\n"), 0o640)) }},
		"list full": {base: "ben", want: "at most 100",
			prep: func(t *testing.T, e *Env) {
				l := loadList(t, e)
				for i := len(l.Tenants); i < 100; i++ {
					n := fmt.Sprintf("t-%06d", i)
					l.Tenants = append(l.Tenants, config.ListEntry{Name: n, Status: config.StatusActive, RadicaleUser: n, AccountManaged: true, BusyCollection: n + "/calendar"})
				}
				must(t, e.writeList(l))
			}},
		"lock held": {base: "ben", want: "another tenant command is still running",
			prep: func(t *testing.T, e *Env) {
				unlock, err := core.Lock(filepath.Join(e.Etc, "provision.lock"))
				must(t, err)
				t.Cleanup(unlock)
			}},
		"no free name": {base: "anna", want: "no free name for anna in 10 tries",
			prep: func(t *testing.T, e *Env) { e.Rand = &byteReader{b: bytes.Repeat(draw("k7q2x9"), nameTries)} }},
		"random fails": {base: "ben", want: "random",
			prep: func(t *testing.T, e *Env) { e.Rand = &byteReader{} }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e, out := testEnv(t)
			if c.prep != nil {
				c.prep(t, e)
			}
			before := snapshot(t, e.Etc)
			err := e.Add(c.base, c.user, c.cal)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
			if !same(before, snapshot(t, e.Etc)) || out.Len() != 0 {
				t.Errorf("wrote something: %q", out.String())
			}
		})
	}
}

func appendUsers(t *testing.T, e *Env, s string) {
	t.Helper()
	p := e.usersPath(t)
	b, err := os.ReadFile(p)
	must(t, err)
	must(t, os.WriteFile(p, append(b, s...), 0o600))
}

// A drawn name that is taken in any way is drawn again: a tenant, a
// deleted name, a Radicale user (also svc_<name>), a tenant file.
func TestAddTakenNames(t *testing.T) {
	e, _ := testEnv(t)
	appendUsers(t, e, "ben-aaaaa1:$2y$05$q\nsvc_ben-aaaaa2:$2y$05$q\n")
	l := loadList(t, e)
	l.Deleted = append(l.Deleted, "ben-aaaaa3")
	l.Tenants = append(l.Tenants, config.ListEntry{Name: "ben-aaaaa4", Status: config.StatusAdding, RadicaleUser: "ben-aaaaa4", AccountManaged: true, BusyCollection: "ben-aaaaa4/calendar"})
	must(t, e.writeList(l))
	must(t, os.WriteFile(e.file("ben-aaaaa5"), nil, 0o640))
	// svc_ben-aaaaa2 must be a tenant's service user, else the svc_ rule
	// refuses the whole add: it is the service user of tenant x-aaaaa2.
	l = loadList(t, e)
	l.Tenants = append(l.Tenants, config.ListEntry{Name: "x-aaaaa2", Status: config.StatusAdding, RadicaleUser: "ben-aaaaa2", BusyCollection: "ben-aaaaa2/calendar"})
	must(t, e.writeList(l))
	e.Rand = &byteReader{b: draw("aaaaa1aaaaa2aaaaa3aaaaa4aaaaa5aaaaa6"), more: true}
	must(t, e.Add("ben", "", ""))
	if loadList(t, e).Entry("ben-aaaaa6") == nil {
		t.Errorf("list %+v", loadList(t, e))
	}
}

// The service user of a tenant in the list is a known svc_ line; so is
// svc_<user> of the existing user being added, and only for that add.
func TestAddKnownServiceLine(t *testing.T) {
	e, _ := testEnv(t)
	must(t, e.Add("ben", "", "")) // goodUsers has svc_anna-k7q2x9
	appendUsers(t, e, "svc_operator_1:$2y$05$q\n")
	if err := e.Add("carl", "", ""); err == nil || !strings.Contains(err.Error(), `login "svc_operator_1" starts with svc_`) {
		t.Errorf("new account with svc_operator_1 in the file: %v", err)
	}
	appendUsers(t, e, "dora_1:$2y$05$q\n")
	if err := e.Add("dora", "dora_1", ""); err == nil || !strings.Contains(err.Error(), `login "svc_operator_1" starts with svc_`) {
		t.Errorf("other existing user with svc_operator_1 in the file: %v", err)
	}
	e.Rand = &byteReader{b: draw("eee111"), more: true}
	must(t, e.Add("op", "operator_1", ""))
	if loadList(t, e).Entry("op-eee111") == nil {
		t.Error("not added")
	}
}

func TestSet(t *testing.T) {
	e, out := testEnv(t)
	tf, _ := os.ReadFile("../../examples/tenant.example.toml")
	in := strings.Replace(string(tf), "# slot_length", "slot_length", 1)
	must(t, e.Set("anna-k7q2x9", strings.NewReader(in)))
	b, _ := os.ReadFile(e.file("anna-k7q2x9"))
	if string(b) != in {
		t.Error("file not written as given")
	}
	fi, _ := os.Stat(e.file("anna-k7q2x9"))
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
	if !strings.Contains(out.String(), "tenant anna-k7q2x9: settings written") || strings.Contains(out.String(), "no weekly hours") {
		t.Errorf("output %q", out.String())
	}
}

// Every refusal of set, each with its rule; none writes anything.
func TestSetRefused(t *testing.T) {
	tf, _ := os.ReadFile("../../examples/tenant.example.toml")
	good := string(tf)
	cases := map[string]struct {
		name, in string
		prep     func(t *testing.T, e *Env)
		want     string
	}{
		"out of range":     {in: "slot_length = \"7m\"\n" + good, want: "slot_length: 7m0s is outside"},
		"out of range max": {in: "max_moves = 6\n" + good, want: "max_moves: 6 is outside"},
		"bad relation":     {in: "confirm_mails_day = 13\nmails_day = 12\n" + good, want: "confirm_mails_day: must not exceed mails_day"},
		"unknown key":      {in: "colour = \"red\"\n" + good, want: "unknown key"},
		"key case":         {in: strings.Replace(good, "time_zone", "Time_Zone", 1), want: "unknown key"},
		"empty":            {in: "", want: "display_name"},
		"not TOML":         {in: "display_name = \n", want: "settings refused"},
		"bad zone":         {in: strings.Replace(good, "Europe/Berlin", "Nowhere/City", 1), want: "time_zone"},
		"windows overlap":  {in: strings.Replace(good, `wed = ["09:00-12:00"]`, `wed = ["09:00-12:00", "11:00-13:00"]`, 1), want: "overlap"},
		"invalid UTF-8":    {in: good + "# \xff\n", want: "not valid UTF-8"},
		"escape":           {in: good + "# \x1b[2J\n", want: "control character"},
		"carriage return":  {in: strings.ReplaceAll(good, "\n", "\r\n"), want: "control character"},
		"NUL":              {in: good + "\x00", want: "control character"},
		"DEL":              {in: good + "# \x7f\n", want: "control character"},
		"C1 control":       {in: good + "# \u0085\n", want: "control character"},
		"too big":          {in: good + strings.Repeat("#", 64<<10), want: "larger than 65536 bytes"},
		"bad name":         {name: "Anna", in: good, want: "not a tenant name"},
		"path name":        {name: "../anarchy", in: good, want: "not a tenant name"},
		"not listed":       {name: "ben-p3m8w2", in: good, want: "not in the tenant list"},
		"deleted":          {name: "old-a1b2c3", in: good, want: "not in the tenant list"},
		"adding": {in: good, want: "status adding, not active",
			prep: func(t *testing.T, e *Env) {
				l := loadList(t, e)
				l.Entry("anna-k7q2x9").Status = config.StatusAdding
				must(t, e.writeList(l))
			}},
		"deleting": {in: good, want: "status deleting, not active",
			prep: func(t *testing.T, e *Env) {
				l := loadList(t, e)
				l.Entry("anna-k7q2x9").Status = config.StatusDeleting
				must(t, e.writeList(l))
			}},
		"quarter rule": {in: "mails_day = 71\n" + good, want: "quarter",
			prep: func(t *testing.T, e *Env) {
				for _, n := range []string{"b-111111", "c-222222", "d-333333"} { // three more files: four tenants
					must(t, os.WriteFile(e.file(n), nil, 0o640))
				}
			}},
		"lock held": {in: good, want: "another tenant command is still running",
			prep: func(t *testing.T, e *Env) {
				unlock, err := core.Lock(filepath.Join(e.Etc, "provision.lock"))
				must(t, err)
				t.Cleanup(unlock)
			}},
		"main config broken": {in: good, want: "main config",
			prep: func(t *testing.T, e *Env) {
				must(t, os.WriteFile(filepath.Join(e.Etc, "anarchy.toml"), []byte("x = 1\n"), 0o600))
			}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e, out := testEnv(t)
			if c.prep != nil {
				c.prep(t, e)
			}
			n := c.name
			if n == "" {
				n = "anna-k7q2x9"
			}
			before := snapshot(t, e.Etc)
			err := e.Set(n, strings.NewReader(c.in))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q", err, c.want)
			}
			if !same(before, snapshot(t, e.Etc)) || out.Len() != 0 {
				t.Errorf("wrote something: %q", out.String())
			}
		})
	}
}

func TestShow(t *testing.T) {
	e, out := testEnv(t)
	must(t, e.Show("anna-k7q2x9"))
	if o := out.String(); !strings.Contains(o, "tenant anna-k7q2x9\n  status: active\n  Radicale user: anna-k7q2x9, made by anarchy (account_managed: yes)\n  busy calendar: anna-k7q2x9/calendar\n") ||
		!strings.Contains(o, "  settings: ok\n") {
		t.Errorf("output %q", o)
	}
	must(t, e.Add("ben", "", ""))
	out.Reset()
	must(t, e.Show("ben-bcd234"))
	if o := out.String(); !strings.Contains(o, `settings: do not load, page off: "display_name`) {
		t.Errorf("output %q", o)
	}
	// A file not written by set: its error comes quoted, in ASCII.
	must(t, os.WriteFile(e.file("ben-bcd234"), []byte("title = \"\x1b[2J\"\n"), 0o640))
	out.Reset()
	must(t, e.Show("ben-bcd234"))
	if o := out.String(); strings.ContainsRune(o, 0x1b) || !strings.Contains(o, "page off: \"") {
		t.Errorf("output %q", o)
	}
	for n, want := range map[string]string{"old-a1b2c3": "deleted", "nobody-a1b2c3": "not in the tenant list", "x/../y": "not a tenant name"} {
		if err := e.Show(n); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", n, err, want)
		}
	}
}

func TestParseUsers(t *testing.T) {
	u, err := ParseUsers([]byte("# c\n\nAnna:$2y$x\nbob:h:with:colons\n#svc_x:y\n"))
	if err != nil || len(u) != 2 || u["anna"] != "Anna" || u["bob"] != "bob" {
		t.Fatalf("%v %v", u, err)
	}
	if u, err := ParseUsers(nil); err != nil || len(u) != 0 {
		t.Errorf("empty: %v %v", u, err)
	}
	for name, c := range map[string]struct{ in, want string }{
		"CR":              {"a:b\r\nc:d\n", "line 1: only printable ASCII"},
		"tab":             {"a:b\n\tc:d\n", "line 2: only printable ASCII"},
		"non-ASCII":       {"a:b\nä:c\n", "line 2: only printable ASCII"},
		"NUL":             {"a:b\x00\n", "line 1: only printable ASCII"},
		"leading space":   {"a:b\n  # c\n", "line 2: starts with a space"},
		"spaces only":     {"a:b\n   \n", "line 2: starts with a space"},
		"no colon":        {"a:b\nc\n", "line 2: want <login>:<hash>"},
		"empty login":     {":b\n", "line 1: want <login>:<hash>"},
		"empty hash":      {"a:\n", "line 1: want <login>:<hash>"},
		"repeated":        {"a:b\na:c\n", "line 2: a login repeated"},
		"repeated case":   {"a:b\nA:c\n", "line 2: a login repeated"},
		"after a comment": {"#x\na:b\n\na:c\n", "line 4: a login repeated"},
	} {
		if _, err := ParseUsers([]byte(c.in)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestLoadUsersLimits(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	must(t, os.WriteFile(big, bytes.Repeat([]byte("#\n"), maxUsers/2+1), 0o600))
	if _, err := loadUsers(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("big: %v", err)
	}
	if _, err := loadUsers(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
}

// tenant add --existing-user warms the busy calendar and the bookings as
// the service user and prints the busy calendar's size, naming one above
// the guideline. A failed warm read does not fail the add; it says to run
// warm. A managed account (empty calendar) gets no warm.
func TestAddExistingUserWarm(t *testing.T) {
	e, out, f := testEnvF(t)
	for i := range caldav.SizeGuideline + 1 {
		f.items[fmt.Sprintf("operator_1/calendar/e%d.ics", i)] = `"x"`
	}
	must(t, e.Add("op", "operator_1", ""))
	o := out.String()
	if !strings.Contains(o, fmt.Sprintf("  busy calendar size: %d items\n", caldav.SizeGuideline+1)) || !strings.Contains(o, "above the guideline of 2000 items") {
		t.Errorf("output:\n%s", o)
	}
	e2, out2, f2 := testEnvF(t)
	f2.listFail = http.StatusInternalServerError
	must(t, e2.Add("op", "operator_1", ""))
	if g := loadList(t, e2).Entry("op-bcd234"); g == nil || g.Status != config.StatusActive {
		t.Fatalf("a failed warm failed the add: %+v", g)
	}
	if o := out2.String(); !strings.Contains(o, "calendars not warmed (caldav: PROPFIND status 500): run anarchyctl warm --tenant op-bcd234") || strings.Contains(o, "busy calendar size") {
		t.Errorf("output:\n%s", o)
	}
	// Both reads share one budget: each fits it, the two do not.
	old := warmLimit
	t.Cleanup(func() { warmLimit = old })
	warmLimit = 400 * time.Millisecond
	e4, out4, f4 := testEnvF(t)
	f4.listDelay = 250 * time.Millisecond
	must(t, e4.Add("op", "operator_1", ""))
	if o := out4.String(); !strings.Contains(o, "calendars not warmed") || strings.Contains(o, "busy calendar size") {
		t.Errorf("one budget:\n%s", o)
	}
	e3, out3 := testEnv(t)
	must(t, e3.Add("ben", "", ""))
	if strings.Contains(out3.String(), "items") || strings.Contains(out3.String(), "warmed") {
		t.Errorf("managed account warmed:\n%s", out3.String())
	}
}
