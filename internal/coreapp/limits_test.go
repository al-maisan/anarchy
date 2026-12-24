// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/booking"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

func testKey(t *testing.T) *keys.NoMail {
	t.Helper()
	nm, err := keys.NewNoMail(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return nm
}

// The never-mail list: only a valid token adds, every spelling of the
// address is blocked, the list survives a restart; a malformed file stops
// the run instead of mailing without it.
func TestNoMailList(t *testing.T) {
	dir, nm, now := t.TempDir(), testKey(t), time.Now()
	s, err := loadShared(dir, nm, 6, now)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.NoMail(nm.Token("guest@example.net")[:70] + strings.Repeat("A", 43)); ok || err != nil {
		t.Errorf("bad MAC added: %v %v", ok, err)
	}
	if ok, err := s.NoMail(nm.Token("Guest+x@Example.net")); !ok || err != nil {
		t.Fatalf("valid token: %v %v", ok, err)
	}
	if !s.Blocked("guest@example.net") || s.Blocked("other@example.net") {
		t.Error("list does not match the address key")
	}
	s, err = loadShared(dir, nm, 6, now)
	if err != nil || !s.Blocked("guest+y@example.net") {
		t.Fatalf("after a restart: %v", err)
	}
	for _, bad := range []string{`{"hashes":["xyz"]}`, `{"hashes":[],"x":1}`, `[`} {
		os.WriteFile(filepath.Join(dir, "nomail.json"), []byte(bad), 0o600)
		if _, err := loadShared(dir, nm, 6, now); err == nil || !strings.Contains(err.Error(), "nomail.json") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// A full never-mail list: the new entry is refused with ErrNoMailFull,
// nothing is written and the address is not blocked in memory either.
func TestNoMailFull(t *testing.T) {
	dir, nm := t.TempDir(), testKey(t)
	s, _ := loadShared(dir, nm, 6, time.Now())
	// {"hashes":[…]}: 12 bytes and 67 per entry; one more is over the cap.
	for i := 0; i < (core.MaxNoMailList-12)/67; i++ {
		s.nomail[fmt.Sprintf("%064x", i)] = true
	}
	if ok, err := s.NoMail(nm.Token("guest@example.net")); ok || !errors.Is(err, booking.ErrNoMailFull) {
		t.Fatalf("full list: %v %v", ok, err)
	}
	if s.Blocked("guest@example.net") {
		t.Error("full list: the address is blocked in memory")
	}
	if _, err := os.Stat(filepath.Join(dir, "nomail.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("full list: written: %v", err)
	}
	delete(s.nomail, fmt.Sprintf("%064x", 0))
	if ok, err := s.NoMail(nm.Token("guest@example.net")); !ok || err != nil {
		t.Errorf("one below the cap: %v %v", ok, err)
	}
}

// nomail --remove: any spelling takes the address's one entry off and
// keeps the others; an address not on the list, a missing list and a
// malformed list write nothing.
func TestRemoveNoMail(t *testing.T) {
	dir, nm, now := t.TempDir(), testKey(t), time.Now()
	list := filepath.Join(dir, "nomail.json")
	if ok, err := RemoveNoMail(dir, nm, "guest@example.net"); ok || err != nil {
		t.Fatalf("missing list: %v %v", ok, err)
	}
	if _, err := os.Stat(list); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing list: a file was written: %v", err)
	}
	s, _ := loadShared(dir, nm, 6, now)
	for _, a := range []string{"G.uest+a@googlemail.com", "other@example.net"} {
		if ok, err := s.NoMail(nm.Token(a)); !ok || err != nil {
			t.Fatal(a, err)
		}
	}
	before, _ := os.ReadFile(list)
	for _, a := range []string{"guest@example.net", "guest@gmail.com.example", "other@example.org"} {
		if ok, err := RemoveNoMail(dir, nm, a); ok || err != nil {
			t.Errorf("%s: not on the list: %v %v", a, ok, err)
		}
	}
	if after, _ := os.ReadFile(list); !bytes.Equal(before, after) {
		t.Error("not on the list: the list changed")
	}
	if ok, err := RemoveNoMail(dir, nm, "GUEST+b@Gmail.com"); !ok || err != nil {
		t.Fatalf("another spelling: %v %v", ok, err)
	}
	if s, err := loadShared(dir, nm, 6, now); err != nil || s.Blocked("guest@gmail.com") || !s.Blocked("other@example.net") || len(s.nomail) != 1 {
		t.Fatalf("after the removal: %v, %v", err, s.nomail)
	}
	if ok, err := RemoveNoMail(dir, nm, "other@example.net"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if b, _ := os.ReadFile(list); string(b) != `{"hashes":[]}` {
		t.Errorf("last entry removed: %s", b)
	}
	bad := []byte(`{"hashes":["xyz"]}`)
	os.WriteFile(list, bad, 0o600)
	if _, err := RemoveNoMail(dir, nm, "other@example.net"); err == nil || !strings.Contains(err.Error(), "nomail.json is malformed") {
		t.Errorf("malformed list: %v", err)
	}
	if b, _ := os.ReadFile(list); !bytes.Equal(b, bad) {
		t.Error("malformed list: rewritten")
	}
}

// The service-wide count per address: up to the cap a day, every spelling
// counts, a new UTC day starts again, written by flush, fail-closed when
// the day's file is full.
func TestAddressDay(t *testing.T) {
	dir, nm := t.TempDir(), testKey(t)
	now := time.Date(2027, 1, 4, 23, 0, 0, 0, time.UTC)
	s, _ := loadShared(dir, nm, 2, now)
	for i := 0; i < 2; i++ {
		if !s.AddressAllowed("guest@example.net") {
			t.Fatalf("mail %d refused", i)
		}
		s.AddressCounted("Guest+"+string(rune('a'+i))+"@example.net", now)
	}
	if s.AddressAllowed("guest@example.net") {
		t.Error("third mail of the day allowed")
	}
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadShared(dir, nm, 2, now); s.AddressAllowed("guest@example.net") {
		t.Error("counts lost by a restart")
	}
	if s, _ = loadShared(dir, nm, 2, now.Add(2*time.Hour)); !s.AddressAllowed("guest@example.net") {
		t.Error("a new day does not start again")
	}
	s, _ = loadShared(dir, nm, 2, now)
	for i := 0; len(s.counts) < maxAddrEntries; i++ {
		s.counts[fmt.Sprintf("%064x", i)] = 999
	}
	if s.AddressAllowed("new@example.net") {
		t.Error("full day file does not fail closed for new addresses")
	}
	if err := s.flush(); err != nil { // nothing changed: nothing written
		t.Fatal(err)
	}
	s.AddressCounted("guest@example.net", now)
	if err := s.flush(); err != nil {
		t.Errorf("a full day file does not fit its cap: %v", err)
	}
}

func (g *rig) paused(t *testing.T) string { t.Helper(); return g.pausedOf(t, anna) }

func (g *rig) pausedOf(t *testing.T, name string) string {
	t.Helper()
	st, _, ok := g.api.Tenant(name)
	if !ok {
		t.Fatal("tenant not in the api")
	}
	return strings.Join(st.Paused, ",")
}

// bookFirst posts a book entry for the first free slot and runs.
func (g *rig) bookFirst(t *testing.T, email string) {
	t.Helper()
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	nonce, _ := syncapi.NewNonce()
	id, _ := keys.NewRequestID()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: id, Slot: ids[0], Name: "Guest", Email: email}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
}

// Each cap sets its pause reason when reached and clears it on its own;
// a paused page takes no new request.
func TestPauseReasons(t *testing.T) {
	// The tenant's confirm budget, then the day passes.
	g := newRig(t)
	g.app.Tenants[0].Settings.ConfirmMailsDay = 1
	g.run(t)
	g.bookFirst(t, "a@example.net")
	if len(g.relay.mails) != 1 {
		t.Fatalf("mails %v", g.relay.to)
	}
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if p := g.paused(t); p != "confirm_budget" {
		t.Fatalf("paused %q", p)
	}
	if _, err := core.ReadAddrDay(g.app.StateDir); err != nil {
		t.Errorf("address counts not written: %v", err)
	}
	g.bookFirst(t, "b@example.net") // the api would refuse it; core drops it too
	if ids, _ := mustStore(t, g).IDs(); len(ids) != 1 || len(g.relay.mails) != 1 {
		t.Errorf("a paused page took a new request: %d requests, %d mails", len(ids), len(g.relay.mails))
	}
	g.now = g.now.Add(25 * time.Hour)
	g.run(t)
	if p := g.paused(t); p != "" {
		t.Errorf("not cleared: %q", p)
	}

	// The global confirm budget pauses every page.
	g = newRig(t)
	g.app.Limits.ConfirmDay = 1
	g.run(t)
	g.bookFirst(t, "a@example.net")
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if p := g.paused(t); p != "mail_global_confirm" {
		t.Errorf("paused %q", p)
	}

	// Booking caps: one new booking a day.
	g = newRig(t)
	g.app.Tenants[0].Book.Caps.PerDay = 1
	g.run(t)
	g.bookFirst(t, "a@example.net")
	m := confirmRe.FindStringSubmatch(g.relay.mails[0])
	nonce, _ := syncapi.NewNonce()
	g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: anna, Nonce: nonce, Token: m[1]})
	g.now = g.now.Add(time.Minute)
	g.run(t)
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if p := g.paused(t); p != "bookings_cap" {
		t.Errorf("paused %q", p)
	}
}

var nomailRe = regexp.MustCompile(`/` + anna + `/nomail#t=([0-9a-f]{64}\.[A-Za-z0-9_-]{43})`)

// "Never mail me again": the link of a confirm mail puts the address on
// the list; that address gets no more guest mail (a new request is
// dropped), and the tenant's notices still go out.
func TestNoMailFlow(t *testing.T) {
	g := newRig(t)
	g.run(t)
	g.bookFirst(t, "guest@example.net")
	m := confirmRe.FindStringSubmatch(g.relay.mails[0])
	n := nomailRe.FindStringSubmatch(g.relay.mails[0])
	if m == nil || n == nil {
		t.Fatalf("links missing:\n%s", g.relay.mails[0])
	}
	add := func(e syncapi.Entry) {
		e.Tenant = anna
		e.Nonce, _ = syncapi.NewNonce()
		if err := g.api.Add(&e); err != nil {
			t.Fatal(err)
		}
	}
	add(syncapi.Entry{Type: syncapi.TypeConfirm, Token: m[1]})
	add(syncapi.Entry{Type: syncapi.TypeNoMail, Token: n[1]})
	g.now = g.now.Add(time.Minute)
	g.run(t)
	if len(g.relay.to) != 2 || g.relay.to[1] != "anna@example.org" {
		t.Fatalf("after never-mail and booking: %v", g.relay.to)
	}
	if _, err := core.ReadNoMailList(g.app.StateDir); err != nil {
		t.Fatalf("list not written: %v", err)
	}
	g.bookFirst(t, "Guest+again@example.net")
	if len(g.relay.to) != 2 {
		t.Errorf("a listed address was mailed: %v", g.relay.to)
	}
}

// The global budgets count the request files of every tenant directory:
// a tenant that is off, one whose state cannot be read (a full day if its
// request files cannot be read) and one no longer configured.
func TestGlobalBudgetEveryDir(t *testing.T) {
	const zed = "zed-999999"
	reqDir := func(g *rig) string { return filepath.Join(g.app.StateDir, "tenants", anna, "requests") }
	cases := []struct {
		name       string
		confirmDay int
		breakIt    func(g *rig)
	}{
		{"configured", 1, func(*rig) {}},
		{"off", 1, func(g *rig) {
			g.app.Tenants[0].Err = errors.New("off")
			g.app.Tenants[0].Settings.Title = "Changed" // an off page gets no data push
		}},
		{"core.json unreadable", 1, func(g *rig) {
			if err := os.WriteFile(filepath.Join(g.app.StateDir, "tenants", anna, "core.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"request file unreadable: a full day", 4, func(g *rig) {
			if err := os.WriteFile(filepath.Join(reqDir(g), "0f8fad5b-d9cb-469f-a165-70867728950e.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"no longer configured", 1, func(g *rig) { g.app.Tenants = g.app.Tenants[1:] }},
		{"no longer configured and unreadable: a full day of the defaults", 4, func(g *rig) {
			g.app.Tenants, g.app.Limits.UnreadConfirmDay = g.app.Tenants[1:], 4
			if err := os.WriteFile(filepath.Join(reqDir(g), "0f8fad5b-d9cb-469f-a165-70867728950e.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t)
			g.addTenant(zed)
			g.app.Limits.ConfirmDay, g.app.Limits.UnreadConfirmDay = 2, 4
			g.run(t)
			// A tenant that is off and has no directory gets none.
			if _, err := os.Lstat(filepath.Join(g.app.StateDir, "tenants", "bob-a1b2c3")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a directory made for a tenant that is off: %v", err)
			}
			g.bookFirst(t, "a@example.net") // one counted confirm mail of anna
			g.now = g.now.Add(time.Minute)
			g.run(t)
			if p := g.pausedOf(t, zed); p != "" {
				t.Fatalf("paused below the global budget: %q", p)
			}
			g.app.Limits.ConfirmDay = c.confirmDay
			c.breakIt(g)
			g.now = g.now.Add(time.Minute)
			if rep, err := g.app.Run(context.Background()); err != nil || rep.PushErr != nil {
				t.Fatalf("run %+v %v", rep, err)
			}
			if p := g.pausedOf(t, zed); p != "mail_global_confirm" {
				t.Errorf("global confirm budget not reached: %q", p)
			}
			if _, pub, ok := g.api.Tenant(anna); ok && pub != nil && strings.Contains(string(pub.Data), "Changed") {
				t.Error("an off page got a data push")
			}
		})
	}
	// Unreadable request files count a full day, readable ones exactly.
	g := newRig(t)
	g.app.Limits.ConfirmDay = 2
	g.run(t)
	g.bookFirst(t, "a@example.net")
	if err := os.WriteFile(filepath.Join(g.app.StateDir, "tenants", anna, "core.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	if _, err := g.app.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rs := g.app.budget.Reasons("nobody"); len(rs) != 0 {
		t.Errorf("readable request files counted more than they hold: %v", rs)
	}
}

// One tenant's state that cannot be written does not stop the push of the
// others (design 3.16): that tenant gets no data push and goes stale.
func TestLimitsSaveFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	g := newRig(t)
	g.addTenant("zed-999999")
	g.run(t)
	var log bytes.Buffer
	g.app.Log = &log
	g.app.Limits.ConfirmDay = 0                       // a new reason: the state is saved
	g.app.Tenants[0].Settings.Title = "Changed title" // and the data changed
	dir := filepath.Join(g.app.StateDir, "tenants", anna)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	g.now = g.now.Add(time.Minute)
	rep, err := g.app.Run(context.Background())
	if err != nil || rep.PushErr != nil {
		t.Fatalf("one tenant stopped the push: %+v %v", rep, err)
	}
	if st, pub, _ := g.api.Tenant(anna); st.GeneratedAt != 0 || pub == nil || strings.Contains(string(pub.Data), "Changed title") {
		t.Errorf("the broken tenant was pushed: %+v", st)
	}
	if st, _, _ := g.api.Tenant("zed-999999"); st.GeneratedAt == 0 {
		t.Errorf("the other tenant was not pushed: %+v", st)
	}
	if !strings.Contains(log.String(), "state unreadable") {
		t.Errorf("not logged: %q", log.String())
	}
}

// One list of pause reasons: every source once, sorted.
func TestPausedOneList(t *testing.T) {
	st := &tenantState{Pause: "no_expand", Quota: true, GoneMass: true, Manual: true,
		Limits: []string{"mail_total", "bookings_cap", "confirm_budget", "mail_global_confirm", "mail_global_total"}}
	got := strings.Join(st.paused(), ",")
	if got != "bookings_cap,confirm_budget,gone_mass,mail_global_confirm,mail_global_total,mail_total,manual,no_expand,quota" {
		t.Errorf("paused %s", got)
	}
	if p := (&tenantState{}).paused(); len(p) != 0 {
		t.Errorf("nothing set: %v", p)
	}
}

// A refresh paused with no_expand leaves no slot list: a confirm is not
// refused by the share cap then (it would refuse every confirm while one
// future booking exists); the push checks the share at the next refresh.
func TestShareCapWithoutSlots(t *testing.T) {
	g := newRig(t)
	g.run(t)
	_, enc, _ := g.data(t)
	ids, _ := enc.Expand()
	a := g.bookVia(t, ids[len(ids)/2], "a@example.net")
	if r, _ := mustStore(t, g).Load(a); r.State != booking.Booked {
		t.Fatalf("first booking: %s", r.State)
	}
	nonce, _ := syncapi.NewNonce()
	bid, _ := keys.NewRequestID()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeBook, Tenant: anna, Nonce: nonce, ID: bid, Slot: ids[len(ids)/2+4], Name: "Guest", Email: "b@example.net"}); err != nil {
		t.Fatal(err)
	}
	n := len(g.relay.mails)
	g.now = g.now.Add(time.Second)
	g.run(t)
	m := confirmRe.FindStringSubmatch(g.relay.mails[n])
	g.app.Tenants[0].Cal = noExpand{g.cal}
	g.now = g.now.Add(6 * time.Minute) // the refresh is due: paused, no slots
	g.run(t)
	if p := g.paused(t); !strings.Contains(p, "no_expand") {
		t.Fatalf("paused %q", p)
	}
	g.app.Tenants[0].Cal = g.cal
	nonce, _ = syncapi.NewNonce()
	if err := g.api.Add(&syncapi.Entry{Type: syncapi.TypeConfirm, Tenant: anna, Nonce: nonce, Token: m[1]}); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Second) // within the refresh time: the turn sees the paused state
	g.run(t)
	if r, _ := mustStore(t, g).Load(strings.SplitN(m[1], ".", 2)[0]); r.State != booking.Booked {
		t.Errorf("confirm under no_expand: %s", r.State)
	}
}
