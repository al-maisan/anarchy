// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/slots"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// fakeCal is a bookings collection plus a busy list, with faults.
type fakeCal struct {
	objs      map[string]string
	busy      []caldav.Event
	down      bool // every call fails
	getDown   bool // GET fails
	put412    bool // PUT always answers 412 (with GET 404: an object that comes and goes)
	putBefore bool // PUT fails before it stores (crash before the write)
	putAfter  bool // PUT stores, then the answer is lost (crash after the write)
	puts      int
	delDown   bool     // DELETE fails
	del412    bool     // every DELETE answers 412
	stale     int      // the next DELETEs answer 412, each as if the event changed (cancel)
	delAfter  bool     // DELETE removes, then the answer is lost (crash after the delete)
	delGone   bool     // the event goes between the GET and the DELETE (DELETE: 404)
	dels      []string // collection/name of each event deleted
	ifMatch   []string // the If-Match of each DELETE sent
	etag      int      // bumped by each stale 412
}

func (f *fakeCal) Delete(_ context.Context, c, name, ifMatch string) error {
	f.ifMatch = append(f.ifMatch, ifMatch)
	if f.down || f.delDown {
		return errors.New("down")
	}
	if ifMatch == "" {
		return errors.New("delete without If-Match")
	}
	if f.delGone {
		delete(f.objs, name)
	}
	if _, ok := f.objs[name]; !ok {
		return caldav.ErrNotFound
	}
	if f.del412 || f.stale > 0 || ifMatch != fmt.Sprintf(`"%d"`, 1+f.etag) {
		if f.stale > 0 {
			f.stale--
			f.etag++
		}
		return caldav.ErrPrecondition
	}
	delete(f.objs, name)
	f.dels = append(f.dels, c+"/"+name)
	if f.delAfter {
		return errors.New("lost")
	}
	return nil
}

func (f *fakeCal) Query(_ context.Context, c string, from, to time.Time) ([]caldav.Event, error) {
	if f.down {
		return nil, errors.New("down")
	}
	evs := f.busy
	if c != "anna/calendar" {
		evs = nil
		for _, d := range f.objs {
			e, err := caldav.ParseCalendar(d)
			if err != nil {
				return nil, err
			}
			evs = append(evs, e...)
		}
	}
	var out []caldav.Event // like a time-range REPORT: only what overlaps
	for _, e := range evs {
		s, t := e.Start, e.End
		if e.AllDay { // the server matches all-day dates as UTC days
			s, t = e.StartDate, e.EndDate
		}
		if s.Before(to) && t.After(from) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeCal) Get(_ context.Context, c, name string) (*caldav.Object, error) {
	if f.down || f.getDown {
		return nil, errors.New("down")
	}
	d, ok := f.objs[name]
	if !ok {
		return nil, caldav.ErrNotFound
	}
	return &caldav.Object{Data: d, ETag: fmt.Sprintf(`"%d"`, 1+f.etag)}, nil
}

func (f *fakeCal) Put(_ context.Context, c, name, data, ifMatch string) (string, error) {
	f.puts++
	if f.down || f.putBefore {
		return "", errors.New("lost")
	}
	if _, ok := f.objs[name]; (ok || f.put412) && ifMatch == "" {
		return "", caldav.ErrPrecondition
	}
	f.objs[name] = data
	if f.putAfter {
		return "", errors.New("lost")
	}
	return `"2"`, nil
}

var t0 = time.Date(2027, 1, 4, 8, 0, 0, 0, time.UTC)

type rig struct {
	dir  string
	m    *Machine
	cal  *fakeCal
	now  time.Time
	done []string
	n    int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	st, err := core.OpenStore(dir, "anna-k7q2x9")
	if err != nil {
		t.Fatal(err)
	}
	var days [7][][2]int
	for i := range days {
		days[i] = [][2]int{{8 * 60, 18 * 60}}
	}
	g := &rig{cal: &fakeCal{objs: map[string]string{}}, now: t0, dir: dir}
	g.m = &Machine{
		T: Tenant{Name: "anna-k7q2x9", Title: "Office hours", DisplayName: "Anna", Sender: "booking@example.org",
			Busy: "anna/calendar", Bookings: "anna/bookings",
			Params:          slots.Params{Loc: time.UTC, Days: days, Slot: 30 * time.Minute, Buffer: 10 * time.Minute, MinNotice: time.Hour, Horizon: 7 * 24 * time.Hour},
			ConfirmLifetime: 30 * time.Minute, VideoTemplate: "https://video.example.org/{room}",
			Masters: keys.Masters{1: make([]byte, 32), 2: append(make([]byte, 31), 1)}, Epoch: 2,
			Caps: Caps{ConfirmsPerAddressDay: 3, FutureBookingsPerAddress: 2, SharePercent: 50, PerDay: 10, PerWeek: 30}},
		Store: st, Cal: g.cal,
		Now:   func() time.Time { return g.now },
		NewID: keys.NewRequestID,
		Done:  func(h string) error { g.done = append(g.done, h); return nil },
	}
	for _, s := range slots.Free(g.m.T.Params, t0, nil) {
		g.m.Free = append(g.m.Free, slotenc.ID(s, g.m.T.Params.Slot))
	}
	return g
}

func (g *rig) entry(e syncapi.Entry) core.Pending {
	g.n++
	e.Tenant = "anna-k7q2x9"
	return core.Pending{Hash: fmt.Sprintf("%064d", g.n), Entry: &e, At: g.now}
}

func (g *rig) book(id, email, slot string) core.Pending {
	return g.entry(syncapi.Entry{Type: syncapi.TypeBook, ID: id, Slot: slot, Name: "Guest", Email: email})
}

func (g *rig) turn(t *testing.T, ps ...core.Pending) Report {
	t.Helper()
	rep, err := g.m.Turn(context.Background(), ps)
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	return rep
}

func (g *rig) all(t *testing.T) []*req {
	t.Helper()
	rs, err := g.m.load()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// byEmail finds the one request of an address.
func (g *rig) byEmail(t *testing.T, email string) *req {
	t.Helper()
	var got *req
	for _, r := range g.all(t) {
		if r.d.Email == email && !r.d.Replaced {
			if got != nil {
				t.Fatalf("two open requests for %s", email)
			}
			got = r
		}
	}
	if got == nil {
		t.Fatalf("no request for %s", email)
	}
	return got
}

// mailed marks the confirm mail sent, as the send phase will.
func (g *rig) mailed(t *testing.T, r *req) {
	t.Helper()
	if err := Sent(r.Request, MailConfirm, g.now); err != nil {
		t.Fatal(err)
	}
	if err := g.m.Store.Save(r.Request); err != nil {
		t.Fatal(err)
	}
}

func (g *rig) confirmEntry(t *testing.T, r *req) core.Pending {
	t.Helper()
	tk, _ := g.m.T.Masters.TenantKey(r.Epoch, g.m.T.Name)
	tok, err := keys.Token(tk, r.ID, keys.Confirm, 0)
	if err != nil {
		t.Fatal(err)
	}
	return g.entry(syncapi.Entry{Type: syncapi.TypeConfirm, Token: tok})
}

const slotA = "2027-01-05T09:00Z/30"

// request makes a request in confirm_sent for email and slot.
func (g *rig) request(t *testing.T, email, slot string) *req {
	t.Helper()
	g.turn(t, g.book(fmt.Sprintf("00000000-0000-4000-8000-%012d", g.n+1), email, slot))
	r := g.byEmail(t, email)
	g.mailed(t, r)
	return g.byEmail(t, email)
}

func wantState(t *testing.T, r *req, state string, mails ...string) {
	t.Helper()
	if r.State != state {
		t.Errorf("%s: state %s, want %s", r.d.Email, r.State, state)
	}
	for _, k := range mails {
		if r.d.Mails[k] != "due" {
			t.Errorf("%s: mail %s not due: %v", r.d.Email, k, r.d.Mails)
		}
	}
}

func TestBookAndConfirm(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	if r.Epoch != 2 || r.d.ConfirmSentMS != t0.UnixMilli() {
		t.Fatalf("new request: %+v %+v", r.Request, r.d)
	}
	wantState(t, r, ConfirmSent)
	g.now = t0.Add(5 * time.Minute)
	rep := g.turn(t, g.confirmEntry(t, r))
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Booked, MailBooked, MailNotice)
	if rep.Booked != 1 || len(g.done) != 2 {
		t.Errorf("report %+v, done %d", rep, len(g.done))
	}
	ics := g.cal.objs[r.ID+".ics"]
	for _, want := range []string{"UID:" + r.ID, "ORGANIZER;CN=\"Anna\":mailto:booking@example.org", "RSVP=FALSE", "SEQUENCE:0",
		"DTSTART:20270105T090000Z", "X-ANARCHY-VIDEO-URL:https://video.example.org/"} {
		if !strings.Contains(ics, want) {
			t.Errorf("event lacks %q:\n%s", want, ics)
		}
	}
	tk, _ := g.m.T.Masters.TenantKey(2, g.m.T.Name)
	room, _ := keys.Room(tk, r.ID)
	if r.d.VideoURL != "https://video.example.org/"+room || r.d.Organizer != "booking@example.org" {
		t.Errorf("stored: %+v", r.d)
	}
	mark := ics[strings.Index(ics, "X-ANARCHY-MARK:")+15:]
	mark = mark[:strings.Index(mark, "\r\n")]
	start, slot, _ := slotenc.Parse(slotA)
	if !keys.VerifyMark(tk, mark, keys.MarkFields{ID: r.ID, Email: r.d.Email, Start: start, End: start.Add(slot),
		Name: r.d.Name, VideoURL: r.d.VideoURL, Organizer: r.d.Organizer}) {
		t.Errorf("mark %q does not verify", mark)
	}
	// A second confirm changes nothing.
	rep = g.turn(t, g.confirmEntry(t, r))
	if rep.Dropped["state"] != 1 || g.cal.puts != 1 {
		t.Errorf("repeat confirm: %+v, %d puts", rep, g.cal.puts)
	}
}

// Two confirmed requests for one slot give one booking; the other is taken,
// in the same turn and across turns.
func TestFirstConfirmWins(t *testing.T) {
	for _, sameTurn := range []bool{true, false} {
		g := newRig(t)
		a := g.request(t, "a@example.net", slotA)
		b := g.request(t, "b@example.net", slotA)
		if sameTurn {
			g.turn(t, g.confirmEntry(t, a), g.confirmEntry(t, b))
		} else {
			g.turn(t, g.confirmEntry(t, a))
			g.turn(t, g.confirmEntry(t, b))
		}
		wantState(t, g.byEmail(t, "a@example.net"), Booked)
		wantState(t, g.byEmail(t, "b@example.net"), Taken, MailTaken)
		if len(g.cal.objs) != 1 {
			t.Errorf("sameTurn=%v: %d events", sameTurn, len(g.cal.objs))
		}
	}
	// A neighbour slot inside the buffer is taken too; one outside is free.
	g := newRig(t)
	a := g.request(t, "a@example.net", slotA)
	b := g.request(t, "b@example.net", "2027-01-05T09:30Z/30")
	c := g.request(t, "c@example.net", "2027-01-05T10:30Z/30")
	g.turn(t, g.confirmEntry(t, a), g.confirmEntry(t, b), g.confirmEntry(t, c))
	wantState(t, g.byEmail(t, "b@example.net"), Taken)
	wantState(t, g.byEmail(t, "c@example.net"), Booked)
}

// Crash between the booking write and the PUT: the next turn's GET gets 404,
// checks again and writes; with the slot busy by then, the request is taken.
func TestCrashBeforePut(t *testing.T) {
	for _, busyNow := range []bool{false, true} {
		g := newRig(t)
		r := g.request(t, "guest@example.net", slotA)
		g.cal.putBefore = true
		g.turn(t, g.confirmEntry(t, r))
		wantState(t, g.byEmail(t, "guest@example.net"), Booking)
		g.cal.putBefore = false
		if busyNow {
			g.cal.busy = []caldav.Event{{Start: time.Date(2027, 1, 5, 9, 15, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)}}
		}
		g.turn(t)
		r = g.byEmail(t, "guest@example.net")
		if busyNow {
			wantState(t, r, Taken, MailTaken)
			if len(g.cal.objs) != 0 {
				t.Error("event written for a busy slot")
			}
		} else {
			wantState(t, r, Booked, MailBooked)
		}
	}
}

// Crash after the PUT's 201 and before the state write: the GET finds the
// event with the same UID → booked, and no second PUT.
func TestCrashAfterPut(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.putAfter = true
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Booking)
	g.cal.putAfter = false
	g.cal.down = true // while CalDAV is down, booking stays (3.13 (a)), also past the deadline
	g.now = t0.Add(3 * time.Hour)
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Booking)
	g.cal.down = false
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Booked, MailBooked)
	if g.cal.puts != 1 {
		t.Errorf("%d puts", g.cal.puts)
	}
}

// A 412 on the PUT: the same UID gives booked, another UID failed + alert.
func TestPreconditionFailed(t *testing.T) {
	for _, same := range []bool{true, false} {
		g := newRig(t)
		r := g.request(t, "guest@example.net", slotA)
		uid := r.ID
		if !same {
			uid, _ = keys.NewRequestID()
		}
		// An event at the name, outside the slot so the check passes.
		g.cal.objs[r.ID+".ics"] = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART:20270101T090000Z\r\nDTEND:20270101T093000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		rep := g.turn(t, g.confirmEntry(t, r))
		r = g.byEmail(t, "guest@example.net")
		if same {
			wantState(t, r, Booked)
		} else {
			wantState(t, r, Failed, MailFailed)
			if len(rep.Alerts) != 1 || rep.Alerts[0] != "booking_uid_conflict" {
				t.Errorf("alerts %v", rep.Alerts)
			}
		}
	}
}

// CalDAV down at confirm: stays confirmed; after 2 h failed, mail, alert.
func TestConfirmDeadline(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.down = true
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Confirmed)
	g.now = t0.Add(119 * time.Minute)
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Confirmed)
	g.now = t0.Add(121 * time.Minute)
	rep := g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Failed, MailFailed)
	if len(rep.Alerts) != 1 || rep.Alerts[0] != "booking_deadline" || g.cal.puts != 0 {
		t.Errorf("report %+v, puts %d", rep, g.cal.puts)
	}
}

// Dedupe, and a new request replaces the open one of the same address.
func TestDedupeAndReplace(t *testing.T) {
	g := newRig(t)
	p := g.book("00000000-0000-4000-8000-000000000001", "guest@example.net", slotA)
	g.turn(t, p)
	rep := g.turn(t, g.book("00000000-0000-4000-8000-000000000001", "guest@example.net", slotA))
	if rep.Dropped["repeat"] != 1 || len(g.all(t)) != 1 {
		t.Fatalf("repeat: %+v, %d requests", rep, len(g.all(t)))
	}
	old := g.byEmail(t, "guest@example.net")
	g.mailed(t, old)
	rep = g.turn(t, g.book("00000000-0000-4000-8000-000000000002", "Guest+tag@Example.net", "2027-01-05T11:00Z/30"))
	if rep.Added != 1 {
		t.Fatalf("replace: %+v", rep)
	}
	var o *req
	for _, r := range g.all(t) {
		if r.ID == old.ID {
			o = r
		}
	}
	if o.State != Expired || !o.d.Replaced {
		t.Fatalf("old request: %s %+v", o.State, o.d)
	}
	g.turn(t, g.confirmEntry(t, o))
	for _, r := range g.all(t) {
		if r.ID == old.ID {
			wantState(t, r, Expired, MailReplaced)
		}
	}
	if len(g.cal.objs) != 0 {
		t.Error("a replaced request was booked")
	}
}

// The confirm link expires: a confirm taken in after the lifetime gives one
// "link expired" mail; the turn also expires unused requests.
func TestExpiry(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.now = t0.Add(31 * time.Minute)
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Expired, MailExpiredLink)
	// A confirm taken in within the lifetime, applied later, still counts.
	g = newRig(t)
	r = g.request(t, "guest@example.net", slotA)
	p := g.confirmEntry(t, r)
	p.At = t0.Add(29 * time.Minute)
	g.now = t0.Add(40 * time.Minute)
	g.turn(t, p)
	wantState(t, g.byEmail(t, "guest@example.net"), Booked)
	// Unused: expired by the turn, no mail.
	g = newRig(t)
	g.request(t, "guest@example.net", slotA)
	g.now = t0.Add(31 * time.Minute)
	g.turn(t)
	r = g.byEmail(t, "guest@example.net")
	if r.State != Expired || r.d.Mails[MailExpiredLink] != "" {
		t.Errorf("unused: %s %v", r.State, r.d.Mails)
	}
}

// Book entries are checked again: slot, notice (10 min tolerance), horizon,
// fields.
func TestNewRequestRefused(t *testing.T) {
	ok := syncapi.Entry{Type: syncapi.TypeBook, ID: "00000000-0000-4000-8000-000000000001", Slot: slotA, Name: "Guest", Email: "guest@example.net"}
	cases := []struct {
		name, reason string
		f            func(e *syncapi.Entry)
	}{
		{"off the grid", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-05T09:15Z/30" }},
		{"other length", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-05T09:00Z/45" }},
		{"outside the window", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-05T18:00Z/30" }},
		{"not canonical", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-05T09:00Z/030" }},
		{"notice beyond 10 min", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-04T08:30Z/30" }},
		{"past the horizon", "slot", func(e *syncapi.Entry) { e.Slot = "2027-01-11T17:30Z/30" }},
		{"empty name", "name", func(e *syncapi.Entry) { e.Name = "" }},
		{"long name", "name", func(e *syncapi.Entry) { e.Name = strings.Repeat("x", 101) }},
		{"bad address", "email", func(e *syncapi.Entry) { e.Email = "a b@example.net" }},
		{"long note", "note", func(e *syncapi.Entry) { e.Note = strings.Repeat("x", 501) }},
		{"line break in note", "note", func(e *syncapi.Entry) { e.Note = "a\r\nX-INJ:1" }},
	}
	for _, c := range cases {
		g := newRig(t)
		e := ok
		c.f(&e)
		rep := g.turn(t, g.entry(e))
		if rep.Dropped[c.reason] != 1 || len(rep.Dropped) != 1 || len(g.all(t)) != 0 || len(g.done) != 1 {
			t.Errorf("%s: %+v, %d requests", c.name, rep, len(g.all(t)))
		}
	}
	// Within the 10 min tolerance: taken in.
	g := newRig(t)
	e := ok
	e.Slot = "2027-01-04T09:00Z/30" // 60 min ahead, notice 60 min
	p := g.entry(e)
	p.At = t0.Add(9 * time.Minute)
	if rep := g.turn(t, p); rep.Added != 1 {
		t.Errorf("tolerance: %+v", rep)
	}
	// 11 min short: refused.
	g = newRig(t)
	p = g.entry(e)
	p.At = t0.Add(11 * time.Minute)
	if rep := g.turn(t, p); rep.Dropped["slot"] != 1 {
		t.Errorf("beyond tolerance: %+v", rep)
	}
}

// Only a valid confirm token of this tenant and epoch confirms: a token
// for this request made with another tenant's key is dropped (design 6).
func TestConfirmToken(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	good := g.confirmEntry(t, r).Entry.Token
	other, _ := keys.Masters{2: make([]byte, 32)}.TenantKey(2, g.m.T.Name)
	forged, _ := keys.Token(other, r.ID, keys.Confirm, 0)
	cancel, _ := func() (string, error) {
		tk, _ := g.m.T.Masters.TenantKey(2, g.m.T.Name)
		return keys.Token(tk, r.ID, keys.Cancel, 0)
	}()
	unknownID, _ := keys.NewRequestID()
	tk, _ := g.m.T.Masters.TenantKey(2, g.m.T.Name)
	unknown, _ := keys.Token(tk, unknownID, keys.Confirm, 0)
	i := strings.IndexByte(good, '.') + 1 // the MAC's first character: any letter stays canonical base64
	c := byte('A')
	if good[i] == 'A' {
		c = 'B'
	}
	flip := good[:i] + string(c) + good[i+1:]
	bobKey, _ := g.m.T.Masters.TenantKey(2, "bob-222222") // another tenant's key, same master and epoch
	bob, _ := keys.Token(bobKey, r.ID, keys.Confirm, 0)
	for tok, reason := range map[string]string{forged: "token", bob: "token", cancel: "token", flip: "token", unknown: "unknown_id", "x": "unknown_id", "": "unknown_id"} {
		rep := g.turn(t, g.entry(syncapi.Entry{Type: syncapi.TypeConfirm, Token: tok}))
		if rep.Dropped[reason] != 1 || len(rep.Dropped) != 1 || rep.Confirmed != 0 {
			t.Errorf("token %q: %+v", tok, rep)
		}
	}
	// A retired epoch: its key is gone.
	delete(g.m.T.Masters, 2)
	g.m.T.Masters[3] = make([]byte, 32)
	if rep := g.turn(t, g.entry(syncapi.Entry{Type: syncapi.TypeConfirm, Token: good})); rep.Dropped["epoch"] != 1 {
		t.Errorf("retired epoch: %+v", rep)
	}
	wantState(t, g.byEmail(t, "guest@example.net"), ConfirmSent)
}

// A junk cancel or reschedule is dropped as an unknown ID; a never-mail
// entry without a guard is dropped too; a type core does not know is
// dropped and counted.
func TestOtherEntriesDropped(t *testing.T) {
	g := newRig(t)
	rep := g.turn(t, g.entry(syncapi.Entry{Type: syncapi.TypeCancel, Token: "x"}), g.entry(syncapi.Entry{Type: syncapi.TypeNoMail, Token: "x"}),
		g.entry(syncapi.Entry{Type: syncapi.TypeReschedule, Token: "x"}), g.entry(syncapi.Entry{Type: "bogus", Token: "x"}))
	if rep.Dropped["unknown_id"] != 2 || rep.Dropped["nomail_off"] != 1 || rep.Dropped["type"] != 1 || len(g.done) != 4 {
		t.Errorf("%+v, done %v", rep, g.done)
	}
}

// Hostile names and notes cannot add properties or events to the stored
// event, and the note is kept byte for byte in its own property.
func TestHostileText(t *testing.T) {
	booked := 0
	for _, s := range []string{"x\r\nX-INJ:1", "a\nEND:VEVENT\nBEGIN:VEVENT\nUID:evil", `"; ROLE=CHAIR:mailto:x@example.org`, "\\;,\\n", strings.Repeat("é", 100)} {
		g := newRig(t)
		e := syncapi.Entry{Type: syncapi.TypeBook, ID: "00000000-0000-4000-8000-000000000001", Slot: slotA, Name: "Guest", Email: "guest@example.net", Note: s}
		g.turn(t, g.entry(e))
		if len(g.all(t)) == 0 {
			t.Logf("%q: refused by the field rules", s)
			continue
		}
		booked++
		r := g.byEmail(t, "guest@example.net")
		g.mailed(t, r)
		g.turn(t, g.confirmEntry(t, r))
		r = g.byEmail(t, "guest@example.net")
		ics := g.cal.objs[r.ID+".ics"]
		if r.State != Booked || !strings.Contains(ics, "X-ANARCHY-NOTE:") {
			t.Fatalf("%q: %s\n%s", s, r.State, ics)
		}
		evs, err := caldav.ParseCalendar(ics)
		if err != nil || len(evs) != 1 || evs[0].UID != r.ID || strings.Contains(ics, "\r\nX-INJ") || strings.Contains(ics, "\r\nUID:evil") {
			t.Errorf("%q: %v %+v\n%s", s, err, evs, ics)
		}
	}
	if booked < 3 {
		t.Errorf("only %d hostile texts got through to the writer", booked)
	}
}

// The writer itself, past the field rules: line breaks and quotes in the
// name and note stay inside their values.
func TestHostileWriter(t *testing.T) {
	g := newRig(t)
	id, _ := keys.NewRequestID()
	mk := func(s string) *req {
		return &req{&core.Request{ID: id, Epoch: 2}, Data{Slot: slotA, Name: s, Email: "guest@example.net", Note: s, Organizer: "booking@example.org", OrganizerName: s}}
	}
	// Line breaks of any kind: the writer refuses them (#76).
	for _, s := range []string{"x\r\nX-INJ:1", "a\nEND:VEVENT\nBEGIN:VEVENT\nUID:evil", "a\u2028X-INJ:1", "a\u0085b", "a\vb"} {
		if _, err := g.m.event(mk(s)); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%q: %v", s, err)
		}
	}
	// Quotes, colons and semicolons stay inside their values.
	for _, s := range []string{`q";:mailto:x@example.org;X-INJ=1`, `\;,\n`, "^'^n"} {
		ics, err := g.m.event(mk(s))
		if err != nil {
			t.Fatal(err)
		}
		evs, err := caldav.ParseCalendar(ics)
		if err != nil || len(evs) != 1 || evs[0].UID != id || strings.Contains(ics, ";X-INJ=1:") || strings.Contains(ics, "\r\nX-INJ") {
			t.Errorf("%q: %v %+v\n%s", s, err, evs, ics)
		}
	}
}

func TestSent(t *testing.T) {
	r := &core.Request{State: New}
	b, _ := json.Marshal(Data{Mails: map[string]string{MailConfirm: "sent"}})
	r.Data = b
	if err := Sent(r, MailConfirm, t0); err == nil || err.Error() != "booking: mail not due" {
		t.Errorf("sent twice: %v", err)
	}
	// Data that does not decode: a fixed text, nothing of the data.
	r.Data = []byte(`{"mails":{"canary-guest":1}}`)
	if err := Sent(r, MailConfirm, t0); err == nil || err.Error() != "booking: malformed booking data" {
		t.Errorf("malformed data: %v", err)
	}
}

// A request in booking whose event is not written yet still holds its
// slot: the next confirm for that slot is taken.
func TestBookingHoldsSlot(t *testing.T) {
	g := newRig(t)
	a := g.request(t, "a@example.net", slotA)
	b := g.request(t, "b@example.net", slotA)
	g.cal.putBefore = true
	g.turn(t, g.confirmEntry(t, a))
	g.cal.putBefore, g.cal.getDown = false, true // a's resume cannot decide
	g.turn(t, g.confirmEntry(t, b))
	wantState(t, g.byEmail(t, "a@example.net"), Booking)
	wantState(t, g.byEmail(t, "b@example.net"), Taken)
	if len(g.cal.objs) != 0 {
		t.Error("b's event written")
	}
}

// A slot that started while CalDAV was down is taken, not booked.
func TestSlotPassed(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", "2027-01-04T09:30Z/30")
	g.cal.down = true
	g.turn(t, g.confirmEntry(t, r))
	g.cal.down = false
	g.now = time.Date(2027, 1, 4, 9, 31, 0, 0, time.UTC)
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Taken)
	if len(g.cal.objs) != 0 {
		t.Error("booked a past slot")
	}
}

// Dedupe needs the same id, address and slot; the same id with another
// slot is a new request (and replaces the open one).
func TestDedupeNeedsAll(t *testing.T) {
	g := newRig(t)
	g.turn(t, g.book("00000000-0000-4000-8000-000000000001", "guest@example.net", slotA))
	rep := g.turn(t, g.book("00000000-0000-4000-8000-000000000001", "guest@example.net", "2027-01-05T11:00Z/30"))
	rep2 := g.turn(t, g.book("00000000-0000-4000-8000-000000000001", "other@example.net", slotA))
	if rep.Added != 1 || rep2.Added != 1 || len(g.all(t)) != 3 {
		t.Errorf("%+v %+v %d", rep, rep2, len(g.all(t)))
	}
}

// PUT 412 and then GET 404 (an object that comes and goes): no loop, the
// request stays in booking for the next run.
func TestPreconditionThenGone(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.put412 = true
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Booking)
	if g.cal.puts != 1 {
		t.Errorf("%d puts in one turn", g.cal.puts)
	}
}

// Each mail is queued at most once: a sent one is never queued again.
func TestMailOnce(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.now = t0.Add(31 * time.Minute)
	c := g.confirmEntry(t, r)
	g.turn(t, c)
	r = g.byEmail(t, "guest@example.net")
	if err := Sent(r.Request, MailExpiredLink, g.now); err != nil {
		t.Fatal(err)
	}
	if err := g.m.Store.Save(r.Request); err != nil {
		t.Fatal(err)
	}
	g.turn(t, g.confirmEntry(t, r))
	if r = g.byEmail(t, "guest@example.net"); r.d.Mails[MailExpiredLink] != "sent" {
		t.Errorf("queued again: %v", r.d.Mails)
	}
}

// The video URL and the organizer are fixed at the booking write: a later
// change of the template or the sender does not alter them.
func TestStoredAtBooking(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.putBefore = true
	g.turn(t, g.confirmEntry(t, r))
	g.cal.putBefore = false
	first := g.byEmail(t, "guest@example.net").d
	g.m.T.VideoTemplate, g.m.T.Sender, g.m.T.DisplayName = "https://other.example.org/{room}", "new@example.org", "New"
	g.turn(t)
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Booked)
	if r.d.VideoURL != first.VideoURL || r.d.Organizer != "booking@example.org" || r.d.OrganizerName != "Anna" ||
		!strings.Contains(g.cal.objs[r.ID+".ics"], "mailto:booking@example.org") {
		t.Errorf("changed: %+v", r.d)
	}
}

// Only an open request is replaced by a new one of the same address.
func TestReplaceOnlyOpen(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.turn(t, g.confirmEntry(t, r))
	g.turn(t, g.book("00000000-0000-4000-8000-000000000009", "guest@example.net", "2027-01-05T11:00Z/30"))
	for _, x := range g.all(t) {
		if x.ID == r.ID {
			wantState(t, x, Booked)
		}
	}
}

// The fresh read covers the buffer: a busy event 5 min after the slot
// blocks it (buffer 10 min).
func TestBufferRead(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.busy = []caldav.Event{{Start: time.Date(2027, 1, 5, 9, 35, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)}}
	g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Taken)
}

// The fresh read sees an all-day event that blocks the slot's local date,
// on both sides of UTC: the server matches its dates as UTC days, which
// can lie a day off the slot's UTC time.
func TestAllDayRead(t *testing.T) {
	for _, tc := range []struct{ zone, slot, day string }{
		{"Pacific/Kiritimati", "2027-01-04T19:00Z/30", "2027-01-05"}, // UTC+14: local 2027-01-05 09:00
		{"Pacific/Pago_Pago", "2027-01-05T04:00Z/30", "2027-01-04"},  // UTC-11: local 2027-01-04 17:00
	} {
		t.Run(tc.zone, func(t *testing.T) {
			g := newRig(t)
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			g.m.T.Params.Loc = loc
			r := g.request(t, "guest@example.net", tc.slot)
			d, _ := time.Parse(time.DateOnly, tc.day)
			g.cal.busy = []caldav.Event{{AllDay: true, StartDate: d, EndDate: d.AddDate(0, 0, 1)}}
			g.turn(t, g.confirmEntry(t, r))
			wantState(t, g.byEmail(t, "guest@example.net"), Taken)
		})
	}
}

// Waiting confirmed requests are resumed in confirm order (3.13 (c)), not
// in ID order.
func TestConfirmOrder(t *testing.T) {
	g := newRig(t)
	n := 0
	g.m.NewID = func() (string, error) { n++; return fmt.Sprintf("00000000-0000-4000-8000-%012d", n), nil }
	a := g.request(t, "a@example.net", slotA) // the lower ID
	b := g.request(t, "b@example.net", slotA)
	g.cal.down = true
	pa, pb := g.confirmEntry(t, a), g.confirmEntry(t, b)
	pb.At, pa.At = t0.Add(time.Minute), t0.Add(2*time.Minute)
	g.turn(t, pa, pb)
	g.cal.down = false
	g.turn(t)
	wantState(t, g.byEmail(t, "b@example.net"), Booked)
	wantState(t, g.byEmail(t, "a@example.net"), Taken)
}

// An object at the request's name with two events is not taken as ours.
func TestTwoEventsObject(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	ev := "BEGIN:VEVENT\r\nUID:" + r.ID + "\r\nDTSTART:20270101T090000Z\r\nDTEND:20270101T093000Z\r\nEND:VEVENT\r\n"
	g.cal.objs[r.ID+".ics"] = "BEGIN:VCALENDAR\r\n" + ev + ev + "END:VCALENDAR\r\n"
	rep := g.turn(t, g.confirmEntry(t, r))
	wantState(t, g.byEmail(t, "guest@example.net"), Booking)
	if len(rep.Alerts) != 1 || rep.Alerts[0] != "booking_unreadable" {
		t.Errorf("alerts %v", rep.Alerts)
	}
}

// A request file that cannot be read stops the tenant's turn: no work on a
// partial view (a lost booking could be booked over).
func TestCorruptState(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	id, _ := keys.NewRequestID()
	if err := os.WriteFile(filepath.Join(g.dir, "tenants", "anna-k7q2x9", "requests", id+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.m.Turn(context.Background(), []core.Pending{g.confirmEntry(t, r)}); err == nil || !strings.Contains(err.Error(), "malformed state") {
		t.Errorf("turn: %v", err)
	}
	if len(g.done) != 1 || g.cal.puts != 0 { // only the book copy of request()
		t.Errorf("done %d, puts %d", len(g.done), g.cal.puts)
	}
}

// Every PUT refused (not 412): booking → 404 → confirmed → booking each
// run, but only until the deadline; then failed with a mail.
func TestPutRefusedDeadline(t *testing.T) {
	g := newRig(t)
	r := g.request(t, "guest@example.net", slotA)
	g.cal.putBefore = true
	g.turn(t, g.confirmEntry(t, r))
	g.now = t0.Add(119 * time.Minute)
	g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Booking)
	g.now = t0.Add(121 * time.Minute)
	rep := g.turn(t)
	wantState(t, g.byEmail(t, "guest@example.net"), Failed, MailFailed)
	if len(rep.Alerts) != 1 || rep.Alerts[0] != "booking_deadline" {
		t.Errorf("alerts %v", rep.Alerts)
	}
}

// A crash after the old request was replaced and before the new one was
// saved: the copy is applied again and gives the new request.
func TestReplaceCrash(t *testing.T) {
	g := newRig(t)
	old := g.request(t, "guest@example.net", slotA)
	p := g.book("00000000-0000-4000-8000-000000000002", "guest@example.net", "2027-01-05T11:00Z/30")
	g.m.NewID = func() (string, error) { return "", errors.New("crash") } // stops right after the replace
	if _, err := g.m.Turn(context.Background(), []core.Pending{p}); err == nil {
		t.Fatal("no crash")
	}
	for _, r := range g.all(t) { // the replace is durable before the new request is made
		if r.ID == old.ID && (r.State != Expired || !r.d.Replaced) {
			t.Fatalf("old not replaced before the new request: %s", r.State)
		}
	}
	g.m.NewID = keys.NewRequestID
	if rep := g.turn(t, p); rep.Added != 1 {
		t.Fatalf("re-run: %+v", rep)
	}
	for _, r := range g.all(t) {
		if r.ID == old.ID && (r.State != Expired || !r.d.Replaced) {
			t.Errorf("old: %s %+v", r.State, r.d)
		}
	}
}

// The confirm mail went out, but core stopped before recording it: the
// guest's click still confirms, and the mail is not sent again.
func TestConfirmBeforeSentRecorded(t *testing.T) {
	g := newRig(t)
	g.turn(t, g.book("00000000-0000-4000-8000-000000000001", "guest@example.net", slotA))
	r := g.byEmail(t, "guest@example.net") // still new, confirm mail due
	g.turn(t, g.confirmEntry(t, r))
	r = g.byEmail(t, "guest@example.net")
	wantState(t, r, Booked)
	if r.d.Mails[MailConfirm] != "sent" {
		t.Errorf("mails %v", r.d.Mails)
	}
}
