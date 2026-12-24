// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/mail"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// fakeGuard is core's shared state for the tests.
type fakeGuard struct {
	blocked map[string]bool
	tokens  map[string]bool // valid never-mail tokens
	added   []string
	full    bool
	capped  map[string]bool
	counted []string
}

func (f *fakeGuard) Blocked(addr string) bool { return f.blocked[addr] }
func (f *fakeGuard) NoMail(tok string) (bool, error) {
	if !f.tokens[tok] {
		return false, nil
	}
	if f.full {
		return false, ErrNoMailFull
	}
	f.added = append(f.added, tok)
	return true, nil
}
func (f *fakeGuard) AddressAllowed(addr string) bool         { return !f.capped[addr] }
func (f *fakeGuard) AddressCounted(addr string, _ time.Time) { f.counted = append(f.counted, addr) }

// bookAt adds a book entry for email and slot and returns the turn's report.
func (g *rig) bookAt(t *testing.T, email, slot string) Report {
	t.Helper()
	return g.turn(t, g.book(fmt.Sprintf("00000000-0000-4000-8000-%012d", g.n+1), email, slot))
}

// slotN is the n-th slot after slotA on the same day.
func slotN(n int) string {
	return time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC).Add(time.Duration(n)*30*time.Minute).Format("2006-01-02T15:04Z") + "/30"
}

// Each limit on new requests drops with its own reason and nothing else.
func TestLimitsNewRequest(t *testing.T) {
	// Per address per day: every spelling of the address counts; a day
	// later it is allowed again.
	g := newRig(t)
	for i, a := range []string{"Guest@example.net", "guest+a@example.net", "guest+b@EXAMPLE.net"} {
		if rep := g.bookAt(t, a, slotN(i)); rep.Added != 1 {
			t.Fatalf("request %d: %+v", i, rep)
		}
	}
	if rep := g.bookAt(t, "guest@example.net", slotN(4)); rep.Dropped["address_day"] != 1 || rep.Added != 0 {
		t.Errorf("fourth of the day: %+v", rep)
	}
	g.now = t0.Add(day)
	if rep := g.bookAt(t, "guest@example.net", "2027-01-06T09:00Z/30"); rep.Added != 1 {
		t.Errorf("a day later: %+v", rep)
	}

	// Future bookings per address: two booked, the third request is dropped.
	g = newRig(t)
	for i := 0; i < 2; i++ {
		g.bookAt(t, "guest@example.net", slotN(2*i))
		var r *req
		for _, x := range g.all(t) {
			if x.State == New {
				r = x
			}
		}
		g.mailed(t, r)
		if rep := g.turn(t, g.confirmEntry(t, r)); rep.Booked != 1 {
			t.Fatalf("booking %d: %+v", i, rep)
		}
	}
	g.now = t0.Add(day - time.Hour) // the slots are still ahead; the per-day count is not reached (2 < 3)
	if rep := g.bookAt(t, "guest@example.net", slotN(10)); rep.Dropped["address_future"] != 1 {
		t.Errorf("third future booking: %+v", rep)
	}

	// Per domain: 20 addresses of one domain a day, then dropped; a large
	// provider has no domain cap.
	g = newRig(t)
	for i := 0; i < DomainDay; i++ {
		if rep := g.bookAt(t, fmt.Sprintf("g%d@small.example", i), slotN(i%18)); rep.Added != 1 {
			t.Fatalf("domain request %d: %+v", i, rep)
		}
	}
	if rep := g.bookAt(t, "other@small.example", slotN(1)); rep.Dropped["domain_day"] != 1 {
		t.Errorf("21st of the domain: %+v", rep)
	}
	for i := 0; i < DomainDay+1; i++ {
		if rep := g.bookAt(t, fmt.Sprintf("g%d@gmail.com", i), slotN(i%18)); rep.Added != 1 {
			t.Fatalf("large provider request %d: %+v", i, rep)
		}
	}

	// Pause and the never-mail list (the state quota is core's, #97).
	g = newRig(t)
	g.m.Off = true
	if rep := g.bookAt(t, "c@example.net", slotA); rep.Dropped["paused"] != 1 {
		t.Errorf("paused: %+v", rep)
	}
	g.m.Off = false
	g.m.Guard = &fakeGuard{blocked: map[string]bool{"d@example.net": true}}
	if rep := g.bookAt(t, "d@example.net", slotA); rep.Dropped["nomail"] != 1 || rep.Added != 0 {
		t.Errorf("never-mail address: %+v", rep)
	}
	if rep := g.bookAt(t, "e@example.net", slotA); rep.Added != 1 {
		t.Errorf("other address: %+v", rep)
	}
}

// A never-mail entry: a valid token goes on the list, a bad one is
// dropped, a full list drops it with an alert; the copy goes each time.
func TestNoMailEntry(t *testing.T) {
	g := newRig(t)
	f := &fakeGuard{tokens: map[string]bool{"good": true}}
	g.m.Guard = f
	nm := func(tok string) core.Pending { return g.entry(syncapi.Entry{Type: syncapi.TypeNoMail, Token: tok}) }
	if rep := g.turn(t, nm("good")); rep.NoMail != 1 || len(f.added) != 1 {
		t.Errorf("valid token: %+v", rep)
	}
	if rep := g.turn(t, nm("bad")); rep.Dropped["nomail_token"] != 1 || len(f.added) != 1 {
		t.Errorf("bad token: %+v", rep)
	}
	f.full = true
	if rep := g.turn(t, nm("good")); rep.Dropped["nomail_full"] != 1 || len(rep.Alerts) != 1 || rep.Alerts[0] != "nomail_full" {
		t.Errorf("full list: %+v", rep)
	}
	if len(g.done) != 3 {
		t.Errorf("copies deleted: %d", len(g.done))
	}
}

// The global budgets win over the tenant's; an unknown tenant sends
// nothing; the reasons follow the counts.
func TestBudget(t *testing.T) {
	b := NewBudget(2, 3)
	b.Add("a", 10, 10, Summary{ConfirmMails: 1, Mails: 1})
	b.Add("b", 10, 10, Summary{})
	if !b.allow("b", MailConfirm) {
		t.Fatal("first global confirm refused")
	}
	b.count("b", MailConfirm)
	if b.allow("b", MailConfirm) || !b.allow("b", MailBooked) {
		t.Error("global confirm budget does not win over the tenant's")
	}
	if got := b.Reasons("b"); len(got) != 1 || got[0] != "mail_global_confirm" {
		t.Errorf("reasons %v", got)
	}
	b.count("a", MailBooked)
	if b.allow("a", MailBooked) {
		t.Error("global total budget does not win")
	}
	if got := b.Reasons("a"); len(got) != 2 || got[1] != "mail_global_total" {
		t.Errorf("reasons %v", got)
	}
	if b.allow("nobody", MailBooked) || NewBudget(10, 10).allow("nobody", MailBooked) {
		t.Error("unknown tenant may send")
	}
	c := NewBudget(100, 100)
	c.Add("a", 1, 2, Summary{ConfirmMails: 1, Mails: 1})
	if c.allow("a", MailConfirm) || !c.allow("a", MailBooked) {
		t.Error("tenant confirm budget")
	}
	if got := c.Reasons("a"); len(got) != 1 || got[0] != "confirm_budget" {
		t.Errorf("reasons %v", got)
	}
	c.count("a", MailBooked)
	if c.allow("a", MailNotice) {
		t.Error("tenant total budget")
	}
	if got := c.Reasons("a"); len(got) != 2 || got[1] != "mail_total" {
		t.Errorf("reasons %v", got)
	}
}

// Over a budget a mail waits (still due) and goes out once there is room.
func TestSendBudget(t *testing.T) {
	g := newRig(t)
	g.newReq(t, "a@example.net")
	g.newReq(t, "b@example.net")
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	o.Budget = NewBudget(100, 100)
	o.Budget.Add(g.m.T.Name, 1, 12, Summary{})
	if rep := g.send(t, o); rep.Sent != 1 || rep.Waiting != 1 || len(relay.mails) != 1 {
		t.Fatalf("report %+v", rep)
	}
	waiting := g.byEmail(t, relay.mails[0].to)
	other := "a@example.net"
	if waiting.d.Email == other {
		other = "b@example.net"
	}
	if r := g.byEmail(t, other); r.d.Mails[MailConfirm] != "due" || r.State != New {
		t.Errorf("waiting mail: %s %v", r.State, r.d.Mails)
	}
	o.Budget = NewBudget(100, 100)
	o.Budget.Add(g.m.T.Name, 4, 12, Summary{ConfirmMails: 1, Mails: 1})
	if rep := g.send(t, o); rep.Sent != 1 {
		t.Errorf("with room: %+v", rep)
	}
}

// What the relay refused costs no budget and is not counted; an accepted
// mail, an unknown outcome and a crash after the attempt record count.
func TestSendCounts(t *testing.T) {
	for _, c := range []struct {
		out  mail.Outcome
		want int
	}{{mail.Retry, 0}, {mail.Failed, 0}, {mail.Deferred, 0}, {mail.Accepted, 1}, {mail.Unknown, 1}} {
		g := newRig(t)
		g.newReq(t, "a@example.net")
		o := g.outbox(t, &fakeRelay{outs: []mail.Outcome{c.out}}, fakeDNS{})
		f := &fakeGuard{}
		o.Guard = f
		o.Send(t.Context(), g.now.Add(time.Minute))
		r := g.byEmail(t, "a@example.net")
		s, err := Summarize(g.m.Store, g.now)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.d.Counted) != c.want || s.Mails != c.want || s.ConfirmMails != c.want || len(f.counted) != c.want ||
			o.Budget.tenants[g.m.T.Name].total != c.want {
			t.Errorf("outcome %v: counted %v, summary %+v, address counts %v", c.out, r.d.Counted, s, f.counted)
		}
	}
	// A crash after the attempt record: counted once, when found.
	g := newRig(t)
	r := g.newReq(t, "a@example.net")
	r.d.Attempts = map[string]*Attempt{MailConfirm: {InFlight: true}}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	g.send(t, g.outbox(t, &fakeRelay{}, fakeDNS{}))
	if s, _ := Summarize(g.m.Store, g.now); s.ConfirmMails != 1 {
		t.Errorf("crash after the attempt record: %+v", s)
	}
}

// The never-mail list blocks guest mails only; a follow-up mail whose slot
// has passed is dropped; the service-wide address cap ends a confirm mail.
func TestSendGate(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Booked, MailBooked, MailNotice)
	relay := &fakeRelay{}
	o := g.outbox(t, relay, fakeDNS{})
	o.Guard = &fakeGuard{blocked: map[string]bool{"guest@example.net": true}}
	if rep := g.send(t, o); rep.Sent != 1 || rep.NoMail != 1 || len(relay.mails) != 1 || relay.mails[0].to != "anna@example.org" {
		t.Errorf("blocked guest: %+v, %+v", rep, relay.mails)
	}
	if r := g.byEmail(t, "guest@example.net"); r.d.Mails[MailBooked] != "ended" {
		t.Errorf("booked mail: %v", r.d.Mails)
	}

	g = newRig(t)
	r = g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	g.now = time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC) // the slot starts
	relay = &fakeRelay{}
	if rep := g.send(t, g.outbox(t, relay, fakeDNS{})); rep.Past != 2 || len(relay.mails) != 0 {
		t.Errorf("past slot: %+v", rep)
	}

	g = newRig(t)
	g.newReq(t, "guest@example.net")
	relay = &fakeRelay{}
	o = g.outbox(t, relay, fakeDNS{})
	o.Guard = &fakeGuard{capped: map[string]bool{"guest@example.net": true}}
	if rep := g.send(t, o); rep.AddressCap != 1 || len(relay.mails) != 0 {
		t.Errorf("address cap: %+v", rep)
	}
	if r := g.byEmail(t, "guest@example.net"); r.State != Expired || r.d.Mails[MailConfirm] != "ended" {
		t.Errorf("capped request: %s %v", r.State, r.d.Mails)
	}
}

// The never-mail gate decides by the recipient: every mail to the tenant
// goes out for a listed guest, every mail to the guest ends (also the move
// mails, design 3.19).
func TestSendGateRecipient(t *testing.T) {
	for _, c := range []struct {
		kind     string
		host     bool // the tenant cancelled
		toTenant bool
	}{
		{MailNotice, false, true}, {MailCancelNotice, false, true}, {MailCancelNotice, true, true},
		{MailGoneNotice, false, true}, {MailCancelFailed, true, true},
		{MailCancelFailed, false, false}, {MailCancel, true, false}, {MailBooked, false, false},
		{MailMovedNotice, false, true}, {MailMoveFailed + hostMail, false, true}, {MailMoveReply + hostMail, false, true},
		{MailMoved, false, false}, {MailMoveFailed, false, false}, {MailMoveMax, false, false}, {MailMoveGone, false, false},
	} {
		g := newRig(t)
		r := g.request(t, "guest@example.net", slotA)
		g.turn(t, g.confirmEntry(t, r))
		r = g.byEmail(t, "guest@example.net")
		r.d.Mails, r.d.CancelHost = map[string]string{c.kind: "due"}, c.host
		r.d.LastMove = &Move{From: "2027-01-05T13:00Z/30", To: slotA, Actor: ActorGuest} // for the moved mails
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
		relay := &fakeRelay{}
		o := g.outbox(t, relay, fakeDNS{})
		o.Guard = &fakeGuard{blocked: map[string]bool{"guest@example.net": true}}
		rep := g.send(t, o)
		if c.toTenant != toTenant(r, c.kind) {
			t.Errorf("%s host %v: toTenant %v", c.kind, c.host, !c.toTenant)
		}
		if c.toTenant && (rep.Sent != 1 || rep.NoMail != 0 || len(relay.mails) != 1 || relay.mails[0].to != "anna@example.org") {
			t.Errorf("%s host %v to the tenant: %+v %+v", c.kind, c.host, rep, relay.mails)
		}
		if !c.toTenant && (rep.Sent != 0 || rep.NoMail != 1 || len(relay.mails) != 0 || g.byEmail(t, "guest@example.net").d.Mails[c.kind] != "ended") {
			t.Errorf("%s host %v to the guest: %+v %+v", c.kind, c.host, rep, relay.mails)
		}
	}
}

// The summary is read from the request files: sends of the last day,
// bookings of the last day and week, future bookings, files.
func TestSummarize(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	r = g.byEmail(t, "guest@example.net")
	r.d.Counted = []Count{{MailConfirm, t0.Add(-25 * time.Hour).UnixMilli()}, {MailConfirm, t0.Add(-time.Hour).UnixMilli()}, {MailBooked, t0.UnixMilli()}}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	g.newReq(t, "other@example.net")
	s, err := Summarize(g.m.Store, g.now)
	if err != nil {
		t.Fatal(err)
	}
	if s.ConfirmMails != 1 || s.Mails != 2 || s.NewDay != 1 || s.NewWeek != 1 || s.Future != 1 || len(s.slots) != 1 || !s.slots[slotA] {
		t.Errorf("summary %+v", s)
	}
	if s, _ = Summarize(g.m.Store, t0.Add(2*day)); s.NewDay != 0 || s.NewWeek != 1 || s.Future != 0 || s.Mails != 0 {
		t.Errorf("two days later %+v", s)
	}
	if s, _ = Summarize(g.m.Store, t0.Add(week)); s.NewWeek != 0 {
		t.Errorf("a week later %+v", s)
	}
	c := Caps{SharePercent: 50, PerDay: 10, PerWeek: 30}
	free := func(n int) []string { return []string{slotN(1), slotN(2), slotN(3)}[:n] }
	if !BookingsCapped(Summary{Future: 1}, free(1), c) || BookingsCapped(Summary{Future: 1}, free(2), c) ||
		!BookingsCapped(Summary{NewDay: 10}, free(3), c) || BookingsCapped(Summary{NewDay: 9}, free(3), c) ||
		!BookingsCapped(Summary{NewWeek: 30}, free(3), c) || BookingsCapped(Summary{NewWeek: 29}, free(3), c) ||
		BookingsCapped(Summary{}, nil, c) || !BookingsCapped(Summary{Future: 1}, []string{}, c) ||
		BookingsCapped(Summary{Future: 1}, nil, c) || !BookingsCapped(Summary{Future: 1, NewDay: 10}, nil, c) ||
		!BookingsCapped(Summary{Future: 1, NewWeek: 30}, nil, c) {
		t.Error("booking caps")
	}
	// A slot still offered that a counted booking holds is counted once:
	// one booking of two slots is half.
	if !BookingsCapped(Summary{Future: 1, slots: map[string]bool{slotN(1): true}}, free(2), c) {
		t.Error("held slot counted twice")
	}
}

// sameCounts: two summaries hold the same counts (their slots aside).
func sameCounts(a, b Summary) bool {
	a.slots, b.slots = nil, nil
	return reflect.DeepEqual(a, b)
}

// stateOf turns r into state, confirmed at confirmed (a cancel begun now).
func (g *rig) stateOf(t *testing.T, r *req, state string, confirmed time.Time) {
	t.Helper()
	r.State, r.d.ConfirmMS, r.d.CancelMS = state, confirmed.UnixMilli(), g.now.UnixMilli()
	if state == Rescheduling { // a move under way, its target ahead and offered
		r.d.Move = &Move{From: r.d.Slot, To: slotN(6), StartedMS: g.now.UnixMilli()}
	}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
}

var (
	counted   = []string{Confirmed, Booking, Booked, Cancelling, Rescheduling}
	uncounted = []string{New, ConfirmSent, Expired, Taken, Failed, Cancelled}
)

// Design 3.13 (b): confirmed, booking, booked and cancelling count towards
// the summary (per-tenant caps), the per-address limit at intake and
// retention; the other states do not. Future means the slot is ahead.
func TestCapsStates(t *testing.T) {
	for _, st := range append(append([]string{}, counted...), uncounted...) {
		want := 0
		if counts(st) {
			want = 1
		}
		if (want == 1) != slices.Contains(counted, st) {
			t.Fatalf("%s: counts %v", st, want == 1)
		}
		g := newRig(t)
		r := g.request(t, "guest@example.net", slotN(0))
		g.stateOf(t, r, st, t0)
		s, err := Summarize(g.m.Store, g.now)
		if err != nil {
			t.Fatal(err)
		}
		if s.Future != want || s.NewDay != want || s.NewWeek != want || s.slots[slotN(0)] != (want == 1) {
			t.Errorf("%s: summary %+v", st, s)
		}
		// The slot has started: no longer future (a move's target still
		// is), still of the week.
		after := 0
		if st == Rescheduling {
			after = 1
		}
		if s, _ := Summarize(g.m.Store, time.Date(2027, 1, 5, 8, 1, 0, 0, time.UTC)); s.Future != after || s.NewDay != 0 || s.NewWeek != want {
			t.Errorf("%s after the start: %+v", st, s)
		}
		if held(r, g.now) != (want == 1) || held(r, t0.Add(week)) {
			t.Errorf("%s: held %v", st, held(r, g.now))
		}
		// Intake: one future booking per address (CalDAV down, so the
		// turn leaves r where it is).
		g.m.T.Caps.FutureBookingsPerAddress = 1
		g.cal.down = true
		rep := g.bookAt(t, "Guest+x@example.net", slotN(4))
		if rep.Dropped["address_future"] != want || rep.Added != 1-want {
			t.Errorf("%s: intake %+v", st, rep)
		}
	}
}

// Design 3.13 (b): the caps are checked again at confirm time; a request
// in a counted state holds each cap, one in another state none. Over a cap
// the confirm fails with the "not booked" mail; nothing is written.
func TestCapsAtConfirm(t *testing.T) {
	for _, c := range []struct {
		cap    string
		reason string
		set    func(g *rig, a *req)
	}{
		{"address", "address_future", func(g *rig, a *req) {
			g.m.T.Caps.FutureBookingsPerAddress = 1
			a.d.Email = "Guest+old@example.net"
		}},
		{"day", "bookings_cap", func(g *rig, a *req) { g.m.T.Caps.PerDay = 1 }},
		{"week", "bookings_cap", func(g *rig, a *req) {
			g.m.T.Caps.PerWeek = 1                         // the day cap (10) is not reached
			a.d.ConfirmMS = t0.Add(-time.Hour).UnixMilli() // within the confirm deadline: a confirmed one still waits
		}},
		{"share", "bookings_cap", func(g *rig, a *req) { g.m.Free = []string{slotN(0), slotN(2)} }}, // a's slot is still offered
	} {
		for _, st := range append(append([]string{}, counted...), uncounted...) {
			g := newRig(t)
			a := g.request(t, "other@example.net", slotN(0))
			b := g.request(t, "guest@example.net", slotN(2))
			g.stateOf(t, a, st, t0)
			c.set(g, a)
			if err := g.m.save(a); err != nil {
				t.Fatal(err)
			}
			g.cal.down = true // a waits where it is; b, if let through, waits as confirmed
			puts := g.cal.puts
			rep := g.turn(t, g.confirmEntry(t, b))
			b = g.byEmail(t, "guest@example.net")
			if counts(st) {
				wantState(t, b, Failed, MailFailed)
				if rep.Dropped[c.reason] != 1 || rep.Failed != 1 || rep.Confirmed != 0 || g.cal.puts != puts {
					t.Errorf("%s cap, %s: %+v", c.cap, st, rep)
				}
				continue
			}
			wantState(t, b, Confirmed)
			if len(rep.Dropped) != 0 || rep.Confirmed != 1 {
				t.Errorf("%s cap, %s: %+v", c.cap, st, rep)
			}
		}
	}
}

// Up to a cap a confirm goes through: the one that reaches it books, the
// next fails; the confirming request does not count itself.
func TestCapsAtConfirmEdge(t *testing.T) {
	g := newRig(t)
	g.m.T.Caps.PerDay = 2
	a := g.request(t, "a@example.net", slotN(0))
	g.stateOf(t, a, Booked, t0)
	b := g.request(t, "b@example.net", slotN(2))
	if rep := g.turn(t, g.confirmEntry(t, b)); rep.Booked != 1 {
		t.Errorf("second of the day: %+v", rep)
	}
	c := g.request(t, "c@example.net", slotN(4))
	if rep := g.turn(t, g.confirmEntry(t, c)); rep.Dropped["bookings_cap"] != 1 || rep.Booked != 0 {
		t.Errorf("third of the day: %+v", rep)
	}
	wantState(t, g.byEmail(t, "c@example.net"), Failed, MailFailed)

	g = newRig(t)
	g.m.T.Caps.FutureBookingsPerAddress = 2
	a = g.request(t, "a@example.net", slotN(0))
	g.stateOf(t, a, Booked, t0)
	b = g.request(t, "A+b@example.net", slotN(2))
	if rep := g.turn(t, g.confirmEntry(t, b)); rep.Booked != 1 {
		t.Errorf("second of the address: %+v", rep)
	}
}

// countSend keeps two days of counts and at most maxCounts.
func TestCountSend(t *testing.T) {
	var d Data
	countSend(&d, MailConfirm, t0)
	countSend(&d, MailBooked, t0.Add(keepCount))
	if len(d.Counted) != 1 || d.Counted[0].Kind != MailBooked {
		t.Errorf("old count kept: %+v", d.Counted)
	}
	for i := 0; i < maxCounts+5; i++ {
		countSend(&d, MailNotice, t0.Add(keepCount))
	}
	if len(d.Counted) != maxCounts {
		t.Errorf("%d counts", len(d.Counted))
	}
}

// A move's target is held, not free: one moving booking of two offered
// slots (its target and one more) is half.
func TestCapsMoveTarget(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotN(0))
	g.stateOf(t, r, Rescheduling, t0)
	s := summarize(g.all(t), g.now)
	if s.Future != 1 || !s.slots[slotN(6)] || !BookingsCapped(s, []string{slotN(6), slotN(2)}, Caps{SharePercent: 50, PerDay: 10, PerWeek: 30}) {
		t.Errorf("move target counted as free: %+v", s)
	}
}

// A counted request whose slot (or a move's target) cannot be read is a
// future booking: it cannot be dated, so it counts (fail closed); in a
// state that does not count it stays out.
func TestCapsUnreadableSlot(t *testing.T) {
	past := time.Date(2027, 1, 5, 8, 1, 0, 0, time.UTC) // slotN(0) has started
	for _, c := range []struct {
		state, slot, to string
		want            int
	}{
		{Booked, "junk", "", 1}, {Cancelling, "2027-01-05T09:00Z/31x", "", 1}, {Rescheduling, slotN(0), "junk", 1},
		{Rescheduling, "junk", slotN(0), 1}, {Booked, slotN(0), "", 0}, {Taken, "junk", "", 0},
	} {
		g := newRig(t)
		r := g.request(t, "guest@example.net", slotN(0))
		g.stateOf(t, r, c.state, t0)
		r.d.Slot = c.slot
		if c.to != "" {
			r.d.Move.To = c.to
		}
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
		rs := g.all(t)
		if s := summarize(rs, past); s.Future != c.want || addressFuture(rs, "guest@example.net", past) != c.want {
			t.Errorf("%s slot %q to %q: future %d", c.state, c.slot, c.to, s.Future)
		}
	}
}
