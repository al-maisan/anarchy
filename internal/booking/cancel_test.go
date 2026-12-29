// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

var startA = time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC) // slotA's start

// booked makes a booked request for email and slot, its mails sent.
func (g *rig) booked(t *testing.T, email, slot string) *req {
	t.Helper()
	r := g.request(t, email, slot)
	g.turn(t, g.confirmEntry(t, r))
	r = g.byEmail(t, email)
	wantState(t, r, Booked)
	for _, k := range []string{MailBooked, MailNotice} {
		if err := Sent(r.Request, k, g.now); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.m.Store.Save(r.Request); err != nil {
		t.Fatal(err)
	}
	return g.byEmail(t, email)
}

func (g *rig) cancelEntry(t *testing.T, r *req, p keys.Purpose) core.Pending {
	t.Helper()
	tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
	tok, err := keys.Token(tk, r.ID, p, 0)
	if err != nil {
		t.Fatal(err)
	}
	return g.entry(syncapi.Entry{Type: syncapi.TypeCancel, Token: tok})
}

// A guest cancel: cancelling, GET, DELETE with the ETag, then cancelled
// with SEQUENCE + 1 and the two cancel mails. A host cancel is recorded as
// such.
func TestCancel(t *testing.T) {
	for _, p := range []keys.Purpose{keys.Cancel, keys.HostCancel} {
		g := newRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		rep := g.turn(t, g.cancelEntry(t, r, p))
		r = g.byEmail(t, "guest@example.net")
		wantState(t, r, Cancelled, MailCancel, MailCancelNotice)
		if rep.Cancelled != 1 || r.d.Sequence != 1 || r.d.CancelHost != (p == keys.HostCancel) {
			t.Errorf("%s: %+v, sequence %d, host %v", p, rep, r.d.Sequence, r.d.CancelHost)
		}
		if _, ok := g.cal.objs[r.ID+".ics"]; ok || len(g.cal.ifMatch) != 1 || g.cal.ifMatch[0] != `"1"` {
			t.Errorf("%s: event left or wrong DELETE: %v", p, g.cal.ifMatch)
		}
	}
}

// GET first: an event already gone is cancelled without a DELETE.
func TestCancelAlreadyGone(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	delete(g.cal.objs, r.ID+".ics")
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel)
	if len(g.cal.ifMatch) != 0 {
		t.Errorf("DELETE without an event: %v", g.cal.ifMatch)
	}
}

// A 412 reads the new ETag and tries once more; a second 412 waits for the
// next run, which resumes with a GET.
func TestCancelPrecondition(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.stale = 1
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled)
	if strings.Join(g.cal.ifMatch, " ") != `"1" "2"` {
		t.Errorf("DELETEs %v, want the old then the new ETag", g.cal.ifMatch)
	}

	g = newRig(t)
	r = g.booked(t, "guest@example.net", slotA)
	g.cal.stale = 2
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	if len(g.cal.ifMatch) != 2 {
		t.Errorf("retries: %v, want exactly one retry", g.cal.ifMatch)
	}
	g.turn(t) // resumed before new work
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel)
}

// A crash between the DELETE and the state write resumes to cancelled.
func TestCancelCrashAfterDelete(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.delAfter = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Cancelling)
	if r.d.Mails[MailCancel] != "" {
		t.Error("cancel mail due before the cancel is known to have worked")
	}
	g.cal.delAfter = false
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel, MailCancelNotice)
	if len(g.cal.ifMatch) != 1 {
		t.Errorf("resume sent another DELETE: %v", g.cal.ifMatch)
	}
}

// CalDAV down: cancelling until 2 hours after the cancel, then back to
// booked with the guest's mail and an alert; the link still works after.
func TestCancelDeadline(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.getDown = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	g.now = g.now.Add(cancelDeadline - time.Millisecond)
	if rep := g.turn(t); len(rep.Alerts) != 0 {
		t.Errorf("alert before the deadline: %v", rep.Alerts)
	}
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	g.now = g.now.Add(time.Millisecond)
	rep := g.turn(t)
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Booked, MailCancelFailed)
	if len(rep.Alerts) != 1 || rep.Alerts[0] != "cancel_deadline" || r.d.Sequence != 0 {
		t.Errorf("at the deadline: %v, sequence %d", rep.Alerts, r.d.Sequence)
	}
	if _, ok := g.cal.objs[r.ID+".ics"]; !ok {
		t.Fatal("event gone though the cancel failed")
	}
	g.cal.getDown = false
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel)
}

// The deadline is never past the start: a cancel 30 minutes before the
// start gives up at the start.
func TestCancelDeadlineAtStart(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.delDown = true
	g.now = startA.Add(-30 * time.Minute)
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	g.now = startA.Add(-time.Millisecond)
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	g.now = startA
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Booked, MailCancelFailed)
}

// What a cancel refuses, each with its reason, and nothing changes.
func TestCancelRefused(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
	conf, _ := keys.Token(tk, r.ID, keys.Confirm, 0)
	resch, _ := keys.Token(tk, r.ID, keys.Reschedule, 0)
	otherKey, _ := keys.Masters{2: append(make([]byte, 31), 9)}.TenantKey(2, g.m.T.Name)
	forged, _ := keys.Token(otherKey, r.ID, keys.Cancel, 0)
	unknownID, _ := keys.NewRequestID()
	unknown, _ := keys.Token(tk, unknownID, keys.Cancel, 0)
	bobKey, _ := g.m.T.Masters.TenantKey(r.Epoch, "bob-222222") // another tenant's key, same master and epoch
	bob, _ := keys.Token(bobKey, r.ID, keys.Cancel, 0)
	for tok, reason := range map[string]string{conf: "token", resch: "token", forged: "token", bob: "token", unknown: "unknown_id", "x": "unknown_id"} {
		rep := g.turn(t, g.entry(syncapi.Entry{Type: syncapi.TypeCancel, Token: tok}))
		if rep.Dropped[reason] != 1 || len(rep.Dropped) != 1 || rep.Cancelled != 0 {
			t.Errorf("token %.20q: %+v, want %s", tok, rep, reason)
		}
	}
	wantState(t, g.byEmail(t, "guest@example.net"), Booked)
	if len(g.cal.ifMatch) != 0 {
		t.Fatal("a refused cancel sent a DELETE")
	}

	// At or after the start (by the entry's intake time): too late.
	g.now = startA
	if rep := g.turn(t, g.cancelEntry(t, r, keys.Cancel)); rep.Dropped["state"] != 1 {
		t.Errorf("at the start: %+v", rep)
	}
	wantState(t, g.byEmail(t, "guest@example.net"), Booked)

	// Not booked yet: a request in confirm_sent cannot be cancelled.
	g = newRig(t)
	o := g.request(t, "open@example.net", slotA)
	if rep := g.turn(t, g.cancelEntry(t, o, keys.Cancel)); rep.Dropped["state"] != 1 {
		t.Errorf("confirm_sent: %+v", rep)
	}
	wantState(t, g.byEmail(t, "open@example.net"), ConfirmSent)
}

// A repeat cancel while cancelling changes nothing (no second DELETE, no
// new deadline); one after cancelled neither.
func TestCancelRepeat(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.delDown = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	before := g.byEmail(t, "guest@example.net").d.CancelMS
	g.now = g.now.Add(time.Hour)
	g.cal.delDown = false
	g.cal.getDown = true // so the resume of this turn changes nothing either
	rep := g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	r2 := g.byEmail(t, "guest@example.net")
	if rep.Dropped["state"] != 1 || r2.State != Cancelling || r2.d.CancelMS != before || len(g.cal.ifMatch) != 1 {
		t.Errorf("repeat in cancelling: %+v, %s, cancel_ms %d→%d, DELETEs %d", rep, r2.State, before, r2.d.CancelMS, len(g.cal.ifMatch))
	}
	g.cal.getDown = false
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled)
	if rep := g.turn(t, g.cancelEntry(t, r, keys.Cancel)); rep.Dropped["state"] != 1 || rep.Cancelled != 0 {
		t.Errorf("repeat after cancelled: %+v", rep)
	}
}

// A cancelling request still holds its slot in the state, even when the
// bookings read no longer shows its event.
func TestCancellingHoldsSlot(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.delDown = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	delete(g.cal.objs, r.ID+".ics") // not in the read any more
	g.cal.getDown = true            // and the resume cannot decide: stays cancelling
	o := g.request(t, "other@example.net", slotA)
	g.turn(t, g.confirmEntry(t, o))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelling)
	wantState(t, g.byEmail(t, "other@example.net"), Taken)
}

// The gone pass: only a clean 404 counts; booked → cancelled with only the
// tenant's notice; cancelling → cancelled with the cancel mails; errors,
// events still there, past and seen requests change nothing.
func TestGone(t *testing.T) {
	g := newRig(t)
	gone := g.booked(t, "gone@example.net", slotA)
	g.booked(t, "moved@example.net", "2027-01-05T10:00Z/30")
	errd := g.booked(t, "err@example.net", "2027-01-05T11:00Z/30")
	seenR := g.booked(t, "seen@example.net", "2027-01-05T12:00Z/30")
	canc := g.booked(t, "canc@example.net", "2027-01-05T13:00Z/30")
	g.cal.delDown = true
	g.turn(t, g.cancelEntry(t, canc, keys.Cancel))
	g.cal.delDown = false
	delete(g.cal.objs, gone.ID+".ics")
	delete(g.cal.objs, seenR.ID+".ics")
	delete(g.cal.objs, canc.ID+".ics")
	// moved: not in the read (dragged out of its range) but still there.
	g.m.Cal = &errGet{fakeCal: g.cal, bad: errd.ID + ".ics"}
	delete(g.cal.objs, errd.ID+".ics")
	rep, pause, err := g.m.Gone(context.Background(), map[string]bool{seenR.ID: true})
	if err != nil || pause != "" || rep.Gone != 1 || rep.Cancelled != 1 {
		t.Fatalf("%+v %q %v", rep, pause, err)
	}
	r := g.byEmail(t, "gone@example.net")
	wantState(t, r, Cancelled, MailGoneNotice)
	if r.d.Mails[MailCancel] != "" || r.d.Sequence != 0 {
		t.Error("the guest of a gone event got a cancel mail")
	}
	wantState(t, g.byEmail(t, "canc@example.net"), Cancelled, MailCancel, MailCancelNotice)
	for _, e := range []string{"moved@example.net", "err@example.net", "seen@example.net"} {
		wantState(t, g.byEmail(t, e), Booked)
	}

	// Past bookings are not checked.
	g = newRig(t)
	p := g.booked(t, "past@example.net", slotA)
	delete(g.cal.objs, p.ID+".ics")
	g.now = startA
	if rep, _, _ := g.m.Gone(context.Background(), map[string]bool{}); rep.Gone != 0 {
		t.Errorf("a past booking was checked: %+v", rep)
	}
}

// A pass cut short (its context ended) changes nothing, even where the
// fake calendar would still answer 404.
func TestGoneContextEnded(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "gone@example.net", slotA)
	delete(g.cal.objs, r.ID+".ics")
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if rep, pause, err := g.m.Gone(ctx, map[string]bool{}); err != nil || pause != "" || rep.Gone != 0 {
		t.Fatalf("%+v %q %v", rep, pause, err)
	}
	wantState(t, g.byEmail(t, "gone@example.net"), Booked)
}

// The start rule counts by the entry's intake time: a click taken in before
// the start is applied in a later run past the start (one taken in at the
// start: TestCancelRefused).
func TestCancelByIntakeTime(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.now = startA.Add(-time.Minute)
	e := g.cancelEntry(t, r, keys.Cancel)
	g.now = startA.Add(time.Minute)
	if rep := g.turn(t, e); rep.Cancelled != 1 || len(rep.Dropped) != 0 {
		t.Fatalf("taken in before the start: %+v", rep)
	}
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel, MailCancelNotice)
}

// More than two gone in one pass change nothing and pause; two are taken.
func TestGoneMass(t *testing.T) {
	for _, n := range []int{2, 3} {
		g := newRig(t)
		for i := 0; i < n; i++ {
			r := g.booked(t, string(rune('a'+i))+"@example.net", []string{slotA, "2027-01-05T10:00Z/30", "2027-01-05T11:00Z/30"}[i])
			delete(g.cal.objs, r.ID+".ics")
		}
		rep, pause, err := g.m.Gone(context.Background(), map[string]bool{})
		if err != nil {
			t.Fatal(err)
		}
		changed := 0
		for _, r := range g.all(t) {
			if r.State == Cancelled {
				changed++
			}
		}
		switch n {
		case 2:
			if pause != "" || rep.Gone != 2 || changed != 2 {
				t.Errorf("two gone: %+v %q, %d changed", rep, pause, changed)
			}
		case 3:
			if pause != PauseGoneMass || rep.Gone != 0 || changed != 0 || len(rep.Alerts) != 1 {
				t.Errorf("three gone: %+v %q, %d changed", rep, pause, changed)
			}
		}
	}
}

// errGet fails the GET of one object with an error that is not a 404.
type errGet struct {
	*fakeCal
	bad string
}

func (e *errGet) Get(ctx context.Context, c, name string) (*caldav.Object, error) {
	if name == e.bad {
		return nil, errors.New("503")
	}
	return e.fakeCal.Get(ctx, c, name)
}

// The cancel mails: the guest's METHOD:CANCEL with SEQUENCE 1 and
// STATUS:CANCELLED, the tenant's notice with the same event; the gone
// notice goes to the tenant only, without an event; a failed cancel goes to
// whoever cancelled, with that one's cancel link.
func TestSendCancelMails(t *testing.T) {
	for _, host := range []bool{false, true} {
		g := newRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		p := keys.Cancel
		if host {
			p = keys.HostCancel
		}
		g.turn(t, g.cancelEntry(t, r, p))
		relay := &fakeRelay{}
		g.send(t, g.outbox(t, relay, fakeDNS{}))
		if len(relay.mails) != 2 {
			t.Fatalf("host %v: %d mails", host, len(relay.mails))
		}
		byTo := map[string]string{}
		for _, m := range relay.mails {
			byTo[m.to] = decoded(t, m.msg)
		}
		guest, notice := byTo["guest@example.net"], byTo["anna@example.org"]
		for _, want := range []string{"METHOD:CANCEL", "UID:" + r.ID, "SEQUENCE:1", "STATUS:CANCELLED"} {
			if !strings.Contains(guest, want) || !strings.Contains(notice, want) {
				t.Errorf("host %v: a cancel mail lacks %q", host, want)
			}
		}
		who := map[bool]string{false: "You cancelled your booking", true: "The host cancelled your booking"}[host]
		if !strings.Contains(guest, who) || strings.Contains(notice, "Reply-To:") {
			t.Errorf("host %v: guest text or notice Reply-To wrong", host)
		}
		if r = g.byEmail(t, "guest@example.net"); r.d.Mails[MailCancel] != "sent" || r.d.Mails[MailCancelNotice] != "sent" {
			t.Errorf("host %v: %v", host, r.d.Mails)
		}
	}

	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	r.State, r.d.Mails = Cancelled, map[string]string{MailGoneNotice: "due"}
	if err := g.m.save(r); err != nil {
		t.Fatal(err)
	}
	relay := &fakeRelay{}
	g.send(t, g.outbox(t, relay, fakeDNS{}))
	if len(relay.mails) != 1 || relay.mails[0].to != "anna@example.org" {
		t.Fatalf("gone notice: %+v", relay.mails)
	}
	if m := decoded(t, relay.mails[0].msg); strings.Contains(m, "BEGIN:VCALENDAR") || !strings.Contains(m, "was not told") || !strings.Contains(m, "guest@example.net") {
		t.Errorf("gone notice text:\n%s", m)
	}

	for _, host := range []bool{false, true} {
		g := newRig(t)
		r := g.booked(t, "guest@example.net", slotA)
		r.d.CancelHost, r.d.Mails = host, map[string]string{MailCancelFailed: "due"}
		if err := g.m.save(r); err != nil {
			t.Fatal(err)
		}
		relay := &fakeRelay{}
		g.send(t, g.outbox(t, relay, fakeDNS{}))
		tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
		to, p := "guest@example.net", keys.Cancel
		if host {
			to, p = "anna@example.org", keys.HostCancel
		}
		tok, _ := keys.Token(tk, r.ID, p, 0)
		if len(relay.mails) != 1 || relay.mails[0].to != to {
			t.Fatalf("cancel failed, host %v: %+v", host, relay.mails)
		}
		m := decoded(t, relay.mails[0].msg)
		wantLinks(t, m, r.d.Slot, 1)
		if !strings.Contains(m, "/anna-k7q2x9/cancel#t="+tok) || !strings.Contains(m, "still stands") {
			t.Errorf("cancel failed, host %v:\n%s", host, m)
		}
	}
}

// An event that goes between the GET and the DELETE (the DELETE answers
// 404) is cancelled.
func TestCancelGoneBeforeDelete(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.delGone = true
	g.turn(t, g.cancelEntry(t, r, keys.Cancel))
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled, MailCancel)
	if len(g.cal.ifMatch) != 1 {
		t.Errorf("DELETEs %v", g.cal.ifMatch)
	}
}

// Each failed cancel gets its own mail, also after an earlier one was sent.
func TestCancelFailedTwice(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.cal.getDown = true
	for i := 0; i < 2; i++ {
		g.turn(t, g.cancelEntry(t, r, keys.Cancel))
		g.now = g.now.Add(cancelDeadline)
		g.turn(t)
		r = g.byEmail(t, "guest@example.net")
		wantState(t, r, Booked, MailCancelFailed)
		if err := Sent(r.Request, MailCancelFailed, g.now); err != nil {
			t.Fatal(err)
		}
		if err := g.m.Store.Save(r.Request); err != nil {
			t.Fatal(err)
		}
	}
}

// The operator's cancel writes cancelling only, as a host cancel at now;
// the next turn removes the event and marks both cancel mails due.
func TestCancelRequest(t *testing.T) {
	g := newRig(t)
	r := g.booked(t, "guest@example.net", slotA)
	g.now = startA.Add(-time.Millisecond)
	if err := g.m.CancelRequest(r.ID); err != nil {
		t.Fatal(err)
	}
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Cancelling)
	if !r.d.CancelHost || r.d.CancelMS != g.now.UnixMilli() || len(g.cal.ifMatch) != 0 {
		t.Errorf("host %v, cancel_ms %d, DELETEs %v", r.d.CancelHost, r.d.CancelMS, g.cal.ifMatch)
	}
	if rep := g.turn(t); rep.Cancelled != 1 {
		t.Errorf("turn: %+v", rep)
	}
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Cancelled, MailCancel, MailCancelNotice)
	if _, ok := g.cal.objs[r.ID+".ics"]; ok || r.d.Sequence != 1 {
		t.Errorf("event left or sequence %d", r.d.Sequence)
	}
}

// What the operator's cancel refuses, each by its rule, with the state
// file unchanged: not booked (open, cancelling, cancelled), at or after
// the start, an unknown or malformed ID.
func TestCancelRequestRefused(t *testing.T) {
	g := newRig(t)
	o := g.request(t, "open@example.net", slotA)
	r := g.booked(t, "guest@example.net", "2027-01-05T10:00Z/30")
	start := startA.Add(time.Hour)
	refused := func(name, id string, want func(error) bool) {
		t.Helper()
		before := g.all(t)
		err := g.m.CancelRequest(id)
		if !want(err) {
			t.Errorf("%s: %v", name, err)
		}
		after := g.all(t)
		for i := range before {
			if string(before[i].Data) != string(after[i].Data) || before[i].State != after[i].State {
				t.Errorf("%s: state of %s changed", name, before[i].ID)
			}
		}
	}
	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	refused("confirm_sent", o.ID, is(ErrNotBooked))
	g.now = start
	refused("at the start", r.ID, is(ErrStarted))
	g.now = start.Add(time.Hour)
	refused("after the start", r.ID, is(ErrStarted))
	g.now = t0
	unknown, _ := keys.NewRequestID()
	refused("unknown", unknown, is(os.ErrNotExist))
	refused("malformed", "../"+r.ID, func(err error) bool { return err != nil && strings.Contains(err.Error(), "not a request ID") })
	g.cal.delDown = true
	if err := g.m.CancelRequest(r.ID); err != nil {
		t.Fatal(err)
	}
	g.turn(t) // the DELETE fails: still cancelling
	refused("cancelling", r.ID, is(ErrNotBooked))
	g.cal.delDown = false
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Cancelled)
	refused("cancelled", r.ID, is(ErrNotBooked))
}
