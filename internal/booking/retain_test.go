// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/core"
)

var (
	endA = time.Date(2027, 1, 5, 9, 30, 0, 0, time.UTC) // end of slotA
	ret  = Retention{Requests: 30 * day, Unconfirmed: 2 * day, Events: 30 * day}
)

// stored writes a request straight into the store; a booked one gets its
// event as core writes it.
func (g *rig) stored(t *testing.T, state, slot string, intake time.Time) *req {
	t.Helper()
	g.n++
	r := &req{Request: &core.Request{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", g.n), Epoch: 2, State: state, IntakeMS: intake.UnixMilli()},
		d: Data{Slot: slot, Name: "Guest", Email: fmt.Sprintf("g%d@example.net", g.n), Organizer: "booking@example.org", OrganizerName: "Anna"}}
	if err := saveReq(g.m.Store, r); err != nil {
		t.Fatal(err)
	}
	if state == Booked {
		ics, err := g.m.event(r)
		if err != nil {
			t.Fatal(err)
		}
		g.cal.objs[r.ID+".ics"] = ics
	}
	return r
}

func (g *rig) retain(t *testing.T, at time.Time, rt Retention) RetainReport {
	t.Helper()
	rep, err := Retain(context.Background(), &g.m.T, g.m.Store, g.cal, at, rt)
	if err != nil {
		t.Fatalf("retain at %v: %v", at, err)
	}
	return rep
}

func (g *rig) has(id string) bool {
	_, err := os.Stat(filepath.Join(g.dir, "tenants", "anna-k7q2x9", "requests", id+".json"))
	return err == nil
}

// Each kind goes exactly at its time, not a millisecond before.
func TestRetainBoundaries(t *testing.T) {
	g := newRig(t)
	booked := g.stored(t, Booked, slotA, t0)
	taken := g.stored(t, Taken, slotA, t0)
	failed := g.stored(t, Failed, slotA, t0)
	cancelled := g.stored(t, Cancelled, slotA, t0)
	expired := g.stored(t, Expired, slotA, t0)
	g.retain(t, t0.Add(2*day-time.Millisecond), ret)
	if !g.has(expired.ID) {
		t.Fatal("expired request deleted before its time")
	}
	rep := g.retain(t, t0.Add(2*day), ret)
	if g.has(expired.ID) || rep.States != 1 || rep.Events != 0 {
		t.Fatalf("expired request at its time: %+v", rep)
	}
	g.retain(t, endA.Add(30*day-time.Millisecond), ret)
	if !g.has(booked.ID) || !g.has(taken.ID) || !g.has(failed.ID) || !g.has(cancelled.ID) || g.cal.objs[booked.ID+".ics"] == "" || len(g.cal.dels) != 0 {
		t.Fatal("deleted before the time")
	}
	rep = g.retain(t, endA.Add(30*day), ret)
	if g.has(booked.ID) || g.has(taken.ID) || g.has(failed.ID) || g.has(cancelled.ID) || rep.States != 4 || rep.Events != 1 {
		t.Fatalf("at the time: %+v", rep)
	}
	if strings.Join(g.cal.dels, ",") != "anna/bookings/"+booked.ID+".ics" || len(rep.Alerts) != 0 {
		t.Errorf("deletes %v, alerts %v", g.cal.dels, rep.Alerts)
	}
}

// Requests not finished are never touched, however old; nor is a booking
// whose slot is still to come.
func TestRetainLeavesOpen(t *testing.T) {
	g := newRig(t)
	var ids []string
	for _, s := range []string{New, ConfirmSent, Confirmed, Booking, Cancelling} {
		ids = append(ids, g.stored(t, s, slotA, t0).ID)
	}
	future := g.stored(t, Booked, "2028-01-05T09:00Z/30", t0)
	ids = append(ids, future.ID)
	rep := g.retain(t, endA.Add(365*day), ret)
	for _, id := range ids {
		if !g.has(id) {
			t.Errorf("%s deleted", id)
		}
	}
	if rep.States != 0 || len(g.cal.dels) != 0 {
		t.Errorf("report %+v, deletes %v", rep, g.cal.dels)
	}
}

// Events kept shorter than the state: the event goes first and is not
// fetched again; the state goes later. Kept longer: the event goes with
// the state (core finds it only through the state). Kept for good (0):
// only the state goes.
func TestRetainEventTimes(t *testing.T) {
	g := newRig(t)
	r := g.stored(t, Booked, slotA, t0)
	short := ret
	short.Events = 7 * day
	g.retain(t, endA.Add(7*day-time.Millisecond), short)
	if len(g.cal.dels) != 0 {
		t.Fatal("event deleted early")
	}
	rep := g.retain(t, endA.Add(7*day), short)
	if rep.Events != 1 || !g.has(r.ID) {
		t.Fatalf("short: %+v, state there %v", rep, g.has(r.ID))
	}
	if got := g.all(t)[0]; !got.d.EventDone {
		t.Error("event_done not stored")
	}
	g.cal.getDown = true // no fetch again
	g.retain(t, endA.Add(10*day), short)
	g.cal.getDown = false
	if rep := g.retain(t, endA.Add(30*day), short); rep.States != 1 || g.has(r.ID) {
		t.Fatalf("short, state: %+v", rep)
	}

	long := ret
	long.Events = 90 * day
	r = g.stored(t, Booked, slotA, t0)
	if rep := g.retain(t, endA.Add(30*day), long); rep.Events != 1 || rep.States != 1 || g.has(r.ID) {
		t.Fatalf("long: %+v", rep)
	}

	keep := ret
	keep.Events = 0
	r = g.stored(t, Booked, slotA, t0)
	if rep := g.retain(t, endA.Add(400*day), keep); rep.Events != 0 || rep.States != 1 || g.cal.objs[r.ID+".ics"] == "" {
		t.Fatalf("keep: %+v", rep)
	}
}

// An event that is not the one core wrote is kept (and the state still
// goes): another mark, a folded mark line, two events, another UID.
func TestRetainNotOurs(t *testing.T) {
	for name, change := range map[string]func(ics, id string) string{
		"other mark": func(ics, _ string) string {
			i := strings.Index(ics, "X-ANARCHY-MARK:2.") + 17
			c := "A"
			if ics[i] == 'A' {
				c = "B"
			}
			return ics[:i] + c + ics[i+1:]
		},
		"folded mark": func(ics, _ string) string {
			i := strings.Index(ics, "X-ANARCHY-MARK:")
			j := i + strings.Index(ics[i:], "\r\n")
			return ics[:j] + "\r\n x" + ics[j:]
		},
		"two events": func(ics, id string) string {
			i := strings.Index(ics, "END:VCALENDAR")
			return ics[:i] + "BEGIN:VEVENT\r\nUID:other\r\nDTSTART:20270105T090000Z\r\nDTEND:20270105T093000Z\r\nEND:VEVENT\r\n" + ics[i:]
		},
		"other UID": func(ics, id string) string { return strings.Replace(ics, "UID:"+id, "UID:x"+id, 1) },
		"no mark":   func(ics, _ string) string { return strings.Replace(ics, "X-ANARCHY-MARK:", "X-OTHER:", 1) },
	} {
		g := newRig(t)
		r := g.stored(t, Booked, slotA, t0)
		g.cal.objs[r.ID+".ics"] = change(g.cal.objs[r.ID+".ics"], r.ID)
		rep := g.retain(t, endA.Add(30*day), ret)
		if len(g.cal.dels) != 0 || g.cal.objs[r.ID+".ics"] == "" {
			t.Errorf("%s: event deleted", name)
		}
		if rep.States != 1 || strings.Join(rep.Alerts, ",") != "retain_event_kept" {
			t.Errorf("%s: %+v", name, rep)
		}
	}
}

// Without the master key of the request's epoch the event is core's own
// but cannot be checked: it is kept, alerted, and the state waits for the
// key; with the key back both go.
func TestRetainNoKey(t *testing.T) {
	g := newRig(t)
	r := g.stored(t, Booked, slotA, t0)
	key := g.m.T.Masters[2]
	delete(g.m.T.Masters, 2)
	for i := 0; i < 2; i++ {
		rep := g.retain(t, endA.Add(30*day), ret)
		if rep.States != 0 || rep.Events != 0 || strings.Join(rep.Alerts, ",") != "retain_event_nokey" {
			t.Fatalf("no key: %+v", rep)
		}
		if !g.has(r.ID) || g.all(t)[0].d.EventDone || len(g.cal.dels) != 0 || g.cal.objs[r.ID+".ics"] == "" {
			t.Fatal("no key: state or event gone, or marked done")
		}
	}
	g.m.T.Masters[2] = key
	if rep := g.retain(t, endA.Add(30*day), ret); rep.States != 1 || rep.Events != 1 || len(rep.Alerts) != 0 {
		t.Fatalf("key back: %+v", rep)
	}
}

// A 412 (changed since the read) keeps state and event for a later try; a
// failing CalDAV is an error and deletes nothing; an event already gone is
// fine.
func TestRetainFaults(t *testing.T) {
	g := newRig(t)
	r := g.stored(t, Booked, slotA, t0)
	g.cal.del412 = true
	if rep := g.retain(t, endA.Add(30*day), ret); rep.States != 0 || !g.has(r.ID) || g.all(t)[0].d.EventDone {
		t.Fatalf("412: %+v", rep)
	}
	g.cal.del412, g.cal.delDown = false, true
	if _, err := Retain(context.Background(), &g.m.T, g.m.Store, g.cal, endA.Add(30*day), ret); err == nil || !g.has(r.ID) {
		t.Fatalf("delete down: %v", err)
	}
	g.cal.delDown, g.cal.getDown = false, true
	if _, err := Retain(context.Background(), &g.m.T, g.m.Store, g.cal, endA.Add(30*day), ret); err == nil || !g.has(r.ID) {
		t.Fatalf("get down: %v", err)
	}
	g.cal.getDown = false
	delete(g.cal.objs, r.ID+".ics")
	if rep := g.retain(t, endA.Add(30*day), ret); rep.States != 1 || rep.Events != 0 || len(rep.Alerts) != 0 {
		t.Fatalf("gone: %+v", rep)
	}
}

// What cannot be read or dated is never deleted: one broken file stops the
// tenant's clean-up; a booked request with a broken slot stays.
func TestRetainUnreadable(t *testing.T) {
	g := newRig(t)
	old := g.stored(t, Expired, slotA, t0)
	bad := g.stored(t, Booked, "2027-01-05T09:00Z/30", t0)
	bad.d.Slot = "garbage"
	if err := saveReq(g.m.Store, bad); err != nil {
		t.Fatal(err)
	}
	rep := g.retain(t, endA.Add(400*day), ret)
	if !g.has(bad.ID) || strings.Join(rep.Alerts, ",") != "retain_bad_slot" || g.has(old.ID) {
		t.Fatalf("bad slot: %+v", rep)
	}
	other := g.stored(t, Expired, slotA, t0)
	p := filepath.Join(g.dir, "tenants", "anna-k7q2x9", "requests", "00000000-0000-4000-8000-999999999999.json")
	b, _ := json.Marshal(map[string]any{"state_version": core.StateVersion, "id": "00000000-0000-4000-8000-999999999999", "state": "booked", "data": "x"})
	os.WriteFile(p, b, 0o600)
	if _, err := Retain(context.Background(), &g.m.T, g.m.Store, g.cal, endA.Add(400*day), ret); err == nil || !g.has(other.ID) {
		t.Fatalf("broken file: %v", err)
	}
	if _, err := Retain(context.Background(), &g.m.T, g.m.Store, g.cal, endA, Retention{}); err == nil || !strings.Contains(err.Error(), "bad times") {
		t.Errorf("zero times: %v", err)
	}
}

// A file the limits still count stays until they no longer do, to the
// millisecond: a counted send of the last day (any state that can go), a
// booking confirmed in the last week.
func TestRetainHeld(t *testing.T) {
	g := newRig(t)
	due := endA.Add(30 * day) // when the finished ones would go
	keep := ret
	keep.Events = 0
	sent := due.Add(-time.Hour) // a counted send an hour before
	var held []*req
	for _, s := range []string{Expired, Taken, Failed, Cancelled, Booked} {
		r := g.stored(t, s, slotA, t0)
		r.d.Counted = []Count{{Kind: MailBooked, MS: due.Add(-3 * day).UnixMilli()}, {Kind: MailBooked, MS: sent.UnixMilli()}}
		if err := saveReq(g.m.Store, r); err != nil {
			t.Fatal(err)
		}
		held = append(held, r)
	}
	booked := g.stored(t, Booked, slotA, t0)
	confirmed := due.Add(-2 * time.Hour)
	booked.d.ConfirmMS = confirmed.UnixMilli()
	if err := saveReq(g.m.Store, booked); err != nil {
		t.Fatal(err)
	}
	if rep := g.retain(t, sent.Add(day-time.Millisecond), keep); rep.States != 0 {
		t.Fatalf("a file with a counted send of the last day deleted: %+v", rep)
	}
	if rep := g.retain(t, sent.Add(day), keep); rep.States != len(held) || !g.has(booked.ID) {
		t.Fatalf("a day after the send: %+v", rep)
	}
	for _, r := range held {
		if g.has(r.ID) {
			t.Errorf("%s kept after its send's day", r.State)
		}
	}
	if rep := g.retain(t, confirmed.Add(week-time.Millisecond), keep); rep.States != 0 || !g.has(booked.ID) {
		t.Fatalf("a booking confirmed in the last week deleted: %+v", rep)
	}
	if rep := g.retain(t, confirmed.Add(week), keep); rep.States != 1 || g.has(booked.ID) {
		t.Fatalf("a week after the confirm: %+v", rep)
	}

	// Only a booking is held by its confirm time: a cancelled one goes.
	g = newRig(t)
	c := g.stored(t, Cancelled, slotA, t0)
	c.d.ConfirmMS = due.Add(-time.Hour).UnixMilli()
	if err := saveReq(g.m.Store, c); err != nil {
		t.Fatal(err)
	}
	if rep := g.retain(t, due, keep); rep.States != 1 || g.has(c.ID) {
		t.Errorf("a cancelled booking held by its confirm time: %+v", rep)
	}
}
