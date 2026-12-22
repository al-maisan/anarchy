// SPDX-License-Identifier: AGPL-3.0-or-later

package booking

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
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

// radicaleCal makes the tenant's calendar (as the tenant) and its bookings
// collection (as the service user, rule 2) and returns the service user's
// client.
func radicaleCal(t *testing.T) *caldav.Client {
	t.Helper()
	base, pw := os.Getenv("ANARCHY_RADICALE_URL"), os.Getenv("ANARCHY_RADICALE_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	for _, s := range []struct{ user, coll string }{{radTenant, "calendar"}, {"svc_" + radTenant, "bookings"}} {
		req, err := http.NewRequest("MKCALENDAR", base+"/"+radTenant+"/"+s.coll+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(s.user, pw)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("MKCALENDAR %s as %s: %d", s.coll, s.user, resp.StatusCode)
		}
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
