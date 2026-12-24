// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
)

// Integration test against a real Radicale with the shipped rights file
// (design 6, issue #16): scripts/radicale-test.sh (make radicale) starts one
// and sets ANARCHY_RADICALE_URL and ANARCHY_RADICALE_PASSWORD; without them
// the test is skipped. It uses its own synthetic tenant, so it shares no
// collection with the tests of internal/caldav.
const radTenant = "carl-m2n4b6"

var (
	radOnce sync.Once
	radErr  error
)

// radicaleCal makes the tenant's calendar (as the tenant) and its bookings
// collection (as the service user, rule 2), once per test binary, and
// returns the service user's client.
func radicaleCal(t *testing.T) *caldav.Client {
	t.Helper()
	base, pw := os.Getenv("ANARCHY_RADICALE_URL"), os.Getenv("ANARCHY_RADICALE_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	radOnce.Do(func() {
		for _, s := range []struct{ user, coll string }{{radTenant, "calendar"}, {"svc_" + radTenant, "bookings"}} {
			req, err := http.NewRequest("MKCALENDAR", base+"/"+radTenant+"/"+s.coll+"/", nil)
			if err != nil {
				radErr = err
				return
			}
			req.SetBasicAuth(s.user, pw)
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				radErr = err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				radErr = fmt.Errorf("MKCALENDAR %s as %s: %d", s.coll, s.user, resp.StatusCode)
				return
			}
		}
	})
	if radErr != nil {
		t.Fatal(radErr)
	}
	c, err := caldav.NewClient(base, "svc_"+radTenant, pw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Two confirmed requests for one slot give one event in bookings (#16): the
// first confirmed is booked with its own UID, the other is taken. Both in
// one turn and in two turns, each on its own slot of the same collection.
func TestRadicaleTwoConfirmsOneEvent(t *testing.T) {
	c := radicaleCal(t)
	day := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		sameTurn bool
		slot     string
		start    time.Time
	}{
		{true, "2027-01-05T09:00Z/30", day.Add(9 * time.Hour)},
		{false, "2027-01-05T13:00Z/30", day.Add(13 * time.Hour)},
	} {
		g := newRig(t)
		g.m.Cal = c
		g.m.T.Busy, g.m.T.Bookings = radTenant+"/calendar", radTenant+"/bookings"
		a := g.request(t, "a@example.net", tc.slot)
		b := g.request(t, "b@example.net", tc.slot)
		if tc.sameTurn {
			g.turn(t, g.confirmEntry(t, a), g.confirmEntry(t, b))
		} else {
			g.turn(t, g.confirmEntry(t, a))
			g.turn(t, g.confirmEntry(t, b))
		}
		ra, rb := g.byEmail(t, "a@example.net"), g.byEmail(t, "b@example.net")
		wantState(t, ra, Booked, MailBooked, MailNotice)
		wantState(t, rb, Taken, MailTaken)

		// The server holds exactly one event at that slot: the winner's.
		evs, err := c.Query(context.Background(), g.m.T.Bookings, tc.start.Add(-time.Hour), tc.start.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || evs[0].UID != ra.ID || !evs[0].Start.Equal(tc.start) || evs[0].End.Sub(evs[0].Start) != 30*time.Minute {
			t.Fatalf("sameTurn=%v: events %+v, want one with UID %s at %s", tc.sameTurn, evs, ra.ID, tc.start)
		}
		o, err := c.Get(context.Background(), g.m.T.Bookings, ra.ID+".ics")
		if err != nil || !strings.Contains(o.Data, "UID:"+ra.ID) {
			t.Fatalf("sameTurn=%v: GET winner: %v", tc.sameTurn, err)
		}
		if _, err := c.Get(context.Background(), g.m.T.Bookings, rb.ID+".ics"); !errors.Is(err, caldav.ErrNotFound) {
			t.Errorf("sameTurn=%v: GET loser: %v, want not found", tc.sameTurn, err)
		}
	}
}

// The clean-up against a real Radicale (#21): past keep_events core's own
// event is deleted with If-Match and the state is marked; an event whose
// mark was changed on the server is kept, with an alert.
func TestRadicaleRetain(t *testing.T) {
	c := radicaleCal(t)
	rt := Retention{Requests: 30 * day, Unconfirmed: 2 * day, Events: 7 * day}
	for _, tc := range []struct {
		slot   string
		end    time.Time
		change bool
	}{
		{"2027-01-05T15:00Z/30", time.Date(2027, 1, 5, 15, 30, 0, 0, time.UTC), false},
		{"2027-01-05T16:00Z/30", time.Date(2027, 1, 5, 16, 30, 0, 0, time.UTC), true},
	} {
		g := newRig(t)
		g.m.Cal = c
		g.m.T.Busy, g.m.T.Bookings = radTenant+"/calendar", radTenant+"/bookings"
		g.turn(t, g.confirmEntry(t, g.request(t, "a@example.net", tc.slot)))
		r := g.byEmail(t, "a@example.net")
		wantState(t, r, Booked, MailBooked, MailNotice)
		name := r.ID + ".ics"
		ctx := context.Background()
		if tc.change {
			o, err := c.Get(ctx, g.m.T.Bookings, name)
			if err != nil {
				t.Fatal(err)
			}
			i := strings.Index(o.Data, "X-ANARCHY-MARK:") + len("X-ANARCHY-MARK:2.")
			ch := "A"
			if o.Data[i] == 'A' {
				ch = "B"
			}
			if _, err := c.Put(ctx, g.m.T.Bookings, name, o.Data[:i]+ch+o.Data[i+1:], o.ETag); err != nil {
				t.Fatal(err)
			}
		}
		if rep, err := Retain(ctx, &g.m.T, g.m.Store, c, tc.end.Add(7*day-time.Millisecond), rt); err != nil || rep.Events != 0 || len(rep.Alerts) != 0 {
			t.Fatalf("change=%v: before the time: %+v %v", tc.change, rep, err)
		}
		rep, err := Retain(ctx, &g.m.T, g.m.Store, c, tc.end.Add(7*day), rt)
		if err != nil {
			t.Fatal(err)
		}
		_, gerr := c.Get(ctx, g.m.T.Bookings, name)
		if tc.change {
			if gerr != nil || rep.Events != 0 || strings.Join(rep.Alerts, ",") != "retain_event_kept" {
				t.Errorf("changed mark: event deleted or no alert: %+v %v", rep, gerr)
			}
		} else if !errors.Is(gerr, caldav.ErrNotFound) || rep.Events != 1 || len(rep.Alerts) != 0 {
			t.Errorf("own event: not deleted: %+v %v", rep, gerr)
		}
		if st := g.byEmail(t, "a@example.net"); st.State != Booked || !st.d.EventDone || rep.States != 0 {
			t.Errorf("change=%v: state %s, event_done %v, deleted %d", tc.change, st.State, st.d.EventDone, rep.States)
		}
	}
}

// The confirm-time read sees an all-day event that a real Radicale matches
// by its UTC dates, on both sides of UTC: one event on 2027-01-07 blocks
// local 09:00 that day in UTC+14 (2027-01-06T19:00Z) and local 17:00 in
// UTC-11 (2027-01-08T04:00Z).
func TestRadicaleAllDayAtConfirm(t *testing.T) {
	c := radicaleCal(t)
	tc, err := caldav.NewClient(os.Getenv("ANARCHY_RADICALE_URL"), radTenant, os.Getenv("ANARCHY_RADICALE_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}
	for _, z := range []struct{ zone, slot string }{
		{"Pacific/Kiritimati", "2027-01-06T19:00Z/30"},
		{"Pacific/Pago_Pago", "2027-01-08T04:00Z/30"},
	} {
		t.Run(z.zone, func(t *testing.T) {
			g := newRig(t)
			g.m.Cal = c
			g.m.T.Busy, g.m.T.Bookings = radTenant+"/calendar", radTenant+"/bookings"
			loc, err := time.LoadLocation(z.zone)
			if err != nil {
				t.Fatal(err)
			}
			g.m.T.Params.Loc = loc
			r := g.request(t, "guest@example.net", z.slot) // offered before the event exists
			if _, err := tc.Put(context.Background(), g.m.T.Busy, "allday-20270107.ics",
				"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:allday-20270107\r\n"+
					"DTSTAMP:20270101T000000Z\r\nDTSTART;VALUE=DATE:20270107\r\nDTEND;VALUE=DATE:20270108\r\n"+
					"SUMMARY:away\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", ""); err != nil && !errors.Is(err, caldav.ErrPrecondition) {
				t.Fatal(err)
			}
			g.turn(t, g.confirmEntry(t, r))
			wantState(t, g.byEmail(t, "guest@example.net"), Taken, MailTaken)
		})
	}
}

// A cancel against the real server (#18): GET, DELETE with the server's
// ETag, the event is gone, the request cancelled; a stale ETag gets the
// server's 412 and the one retry with the new ETag works.
func TestRadicaleCancel(t *testing.T) {
	c := radicaleCal(t)
	for i, slot := range []string{"2027-01-05T10:00Z/30", "2027-01-05T11:00Z/30"} {
		g := newRig(t)
		g.m.Cal = c
		g.m.T.Busy, g.m.T.Bookings = radTenant+"/calendar", radTenant+"/bookings"
		r := g.booked(t, "a@example.net", slot)
		if i == 1 { // the tenant's app changed the event: the ETag the GET sees is not the one a DELETE first used
			g.m.Cal = &staleDelete{Client: c}
		}
		g.turn(t, g.cancelEntry(t, r, "cancel"))
		wantState(t, g.byEmail(t, "a@example.net"), Cancelled, MailCancel, MailCancelNotice)
		if _, err := c.Get(context.Background(), g.m.T.Bookings, r.ID+".ics"); !errors.Is(err, caldav.ErrNotFound) {
			t.Errorf("slot %s: event after the cancel: %v", slot, err)
		}
		if s, ok := g.m.Cal.(*staleDelete); ok && s.n != 2 {
			t.Errorf("stale ETag: %d DELETEs, want 2", s.n)
		}
	}
}

// staleDelete sends its first DELETE with a wrong ETag, as if the event
// had changed after the GET.
type staleDelete struct {
	*caldav.Client
	n int
}

func (s *staleDelete) Delete(ctx context.Context, coll, name, ifMatch string) error {
	if s.n++; s.n == 1 {
		ifMatch = `"stale"`
	}
	return s.Client.Delete(ctx, coll, name, ifMatch)
}

// A move against the real server (#23): GET, the fresh busy read, PUT with
// If-Match on the server's ETag; the event is at the new time with the new
// SEQUENCE and mark, the request booked there. A stale ETag gets the
// server's 412 and the PUT again with the ETag of the next GET works.
func TestRadicaleMove(t *testing.T) {
	c := radicaleCal(t)
	for i, s := range [][2]string{{"2027-01-04T12:00Z/30", "2027-01-04T14:00Z/30"}, {"2027-01-04T15:00Z/30", "2027-01-04T16:30Z/30"}} {
		g := newRig(t)
		g.m.Cal = c
		g.m.T.Busy, g.m.T.Bookings = radTenant+"/calendar", radTenant+"/bookings"
		g.m.T.MaxMoves, g.m.T.MoveNotice = 2, time.Hour
		r := g.booked(t, "a@example.net", s[0])
		sp := &stalePut{Client: c}
		if i == 1 {
			g.m.Cal = sp
		}
		rep := g.turn(t, g.moveEntry(t, r, "reschedule", 0, s[1]))
		got := g.byEmail(t, "a@example.net")
		wantState(t, got, Booked, MailMoved, MailMovedNotice)
		o, err := c.Get(context.Background(), g.m.T.Bookings, r.ID+".ics")
		if err != nil {
			t.Fatal(err)
		}
		evs, err := caldav.ParseCalendar(o.Data)
		ev, _ := eventOf(&g.m.T, got, g.now)
		if err != nil || len(evs) != 1 || !at(evs[0], s[1]) || !hasLine(o.Data, "X-ANARCHY-MARK:"+ev.Mark) || !hasLine(o.Data, "SEQUENCE:1") {
			t.Errorf("move %d: %+v %v\n%s", i, evs, err, o.Data)
		}
		if rep.Moved != 1 || got.d.Slot != s[1] || (i == 1 && sp.n != 2) {
			t.Errorf("move %d: %+v, slot %s, PUTs %d", i, rep, got.d.Slot, sp.n)
		}
	}
}

// stalePut sends its first If-Match PUT with a wrong ETag, as if the event
// had changed after the GET.
type stalePut struct {
	*caldav.Client
	n int
}

func (s *stalePut) Put(ctx context.Context, coll, name, data, ifMatch string) (string, error) {
	if ifMatch != "" {
		if s.n++; s.n == 1 {
			ifMatch = `"stale"`
		}
	}
	return s.Client.Put(ctx, coll, name, data, ifMatch)
}
