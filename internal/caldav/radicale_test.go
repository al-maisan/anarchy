// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Integration tests against a real Radicale with the shipped rights file
// (design 6). scripts/radicale-test.sh (make radicale) starts one and sets
// ANARCHY_RADICALE_URL and ANARCHY_RADICALE_PASSWORD; without them the
// tests are skipped. The users are synthetic and share one random password.
const (
	anna, ben, operator = "anna-k7q2x9", "ben-p3m8w2", "op-r4t6y8"
	svcAnna             = "svc_" + anna
)

var (
	radicaleOnce sync.Once
	radicaleErr  error
)

func radicale(t *testing.T) (string, string) {
	t.Helper()
	base, pw := os.Getenv("ANARCHY_RADICALE_URL"), os.Getenv("ANARCHY_RADICALE_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	radicaleOnce.Do(func() { radicaleErr = setupRadicale(base, pw) })
	if radicaleErr != nil {
		t.Fatalf("set-up: %v", radicaleErr)
	}
	return base, pw
}

// raw sends one request as user and returns status and body.
func raw(base, user, pw, method, path, body string, hdr ...string) (int, string, error) {
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.SetBasicAuth(user, pw)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(b), err
}

func vevent(uid, start, end, extra string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//anarchy//test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20300101T000000Z\r\nDTSTART:" + start + "\r\nDTEND:" + end + "\r\n" + extra +
		"SUMMARY:busy\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

const addressBook = `<?xml version="1.0" encoding="utf-8"?>
<D:mkcol xmlns:D="DAV:" xmlns:CR="urn:ietf:params:xml:ns:carddav"><D:set><D:prop>
<D:resourcetype><D:collection/><CR:addressbook/></D:resourcetype></D:prop></D:set></D:mkcol>`

// setupRadicale makes what a tenant and core would make: each tenant's
// calendar (with busy events), an address book and one more calendar; the
// service user creates its own bookings collection (rule 2).
func setupRadicale(base, pw string) error {
	type step struct{ user, method, path, body string }
	var steps []step
	for _, u := range []string{anna, ben, operator} {
		steps = append(steps,
			step{u, "MKCALENDAR", "/" + u + "/calendar/", ""},
			step{u, "MKCALENDAR", "/" + u + "/other/", ""},
			step{u, "MKCOL", "/" + u + "/contacts/", addressBook},
			step{u, "PUT", "/" + u + "/calendar/busy-1.ics", vevent("busy-1", "20300107T090000Z", "20300107T100000Z", "")},
			step{u, "PUT", "/" + u + "/calendar/busy-2.ics", vevent("busy-2", "20300108T140000Z", "20300108T150000Z", "RRULE:FREQ=WEEKLY;COUNT=3\r\n")},
			step{u, "PUT", "/" + u + "/contacts/c.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c\r\nFN:Test\r\nN:Test;;;;\r\nEND:VCARD\r\n"},
		)
		if u != operator {
			steps = append(steps, step{"svc_" + u, "MKCALENDAR", "/" + u + "/bookings/", ""})
		}
	}
	for _, s := range steps {
		hdr := []string{"Content-Type", "text/calendar; charset=utf-8"}
		if s.method == "MKCOL" || s.method == "MKCALENDAR" {
			hdr = []string{"Content-Type", "application/xml; charset=utf-8"}
		} else if strings.HasSuffix(s.path, ".vcf") {
			hdr = []string{"Content-Type", "text/vcard; charset=utf-8"}
		}
		code, body, err := raw(base, s.user, pw, s.method, s.path, s.body, hdr...)
		if err != nil {
			return err
		}
		if code != http.StatusCreated && code != http.StatusNoContent && code != http.StatusOK {
			return errors.New(s.user + " " + s.method + " " + s.path + ": " + http.StatusText(code) + " " + body)
		}
	}
	return nil
}

// The service user reads its tenant's busy calendar, recurring events
// expanded by the server (design 3.5 step 1, 4).
func TestRadicaleBusy(t *testing.T) {
	base, pw := radicale(t)
	c, err := NewClient(base, svcAnna, pw)
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2030, 1, 6, 0, 0, 0, 0, time.UTC)
	evs, err := c.Query(context.Background(), anna+"/calendar", from, from.AddDate(0, 0, 21))
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].Start.Before(evs[j].Start) })
	want := []string{"2030-01-07T09:00:00Z", "2030-01-08T14:00:00Z", "2030-01-15T14:00:00Z", "2030-01-22T14:00:00Z"}
	if len(evs) != len(want) {
		t.Fatalf("got %d events, want %d: %+v", len(evs), len(want), evs)
	}
	for i, e := range evs {
		if got := e.Start.Format(time.RFC3339); got != want[i] || e.End.Sub(e.Start) != time.Hour {
			t.Errorf("event %d: %s–%s, want start %s", i, got, e.End.Format(time.RFC3339), want[i])
		}
	}
}

// Create, replay, update and delete in bookings with the ETag rules.
func TestRadicaleBookings(t *testing.T) {
	base, pw := radicale(t)
	c, _ := NewClient(base, svcAnna, pw)
	ctx, coll, name := context.Background(), anna+"/bookings", "booking-1.ics"
	d1 := vevent("booking-1", "20300109T100000Z", "20300109T103000Z", "")
	if _, err := c.Put(ctx, coll, name, d1, ""); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := c.Put(ctx, coll, name, d1, ""); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("If-None-Match replay: %v", err)
	}
	o, err := c.Get(ctx, coll, name)
	// Radicale writes the object again in its own order: compare what counts.
	if err != nil || !strings.Contains(o.Data, "UID:booking-1") || !strings.Contains(o.Data, "DTSTART:20300109T100000Z") {
		t.Fatalf("get: %+v %v", o, err)
	}
	d2 := vevent("booking-1", "20300109T110000Z", "20300109T113000Z", "SEQUENCE:1\r\n")
	if _, err := c.Put(ctx, coll, name, d2, o.ETag); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := c.Put(ctx, coll, name, d1, o.ETag); !errors.Is(err, ErrPrecondition) {
		t.Errorf("update with a stale ETag: %v", err)
	}
	if err := c.Delete(ctx, coll, name, o.ETag); !errors.Is(err, ErrPrecondition) {
		t.Errorf("delete with a stale ETag: %v", err)
	}
	o2, err := c.Get(ctx, coll, name)
	if err != nil || !strings.Contains(o2.Data, "DTSTART:20300109T110000Z") || o2.ETag == o.ETag {
		t.Fatalf("get after update: %+v %v", o2, err)
	}
	evs, err := c.Query(ctx, coll, time.Date(2030, 1, 9, 0, 0, 0, 0, time.UTC), time.Date(2030, 1, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || len(evs) != 1 || evs[0].Start.Hour() != 11 {
		t.Errorf("query bookings: %+v %v", evs, err)
	}
	if err := c.Delete(ctx, coll, name, o2.ETag); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := c.Get(ctx, coll, name); !errors.Is(err, ErrNotFound) {
		t.Errorf("get after delete: %v", err)
	}
	if err := c.Delete(ctx, coll, name, o2.ETag); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again: %v", err)
	}
}

// Of concurrent creates of one object exactly one wins; the others get
// ErrPrecondition (the base of "first confirmed wins", design 3.5).
func TestRadicaleConcurrentCreate(t *testing.T) {
	base, pw := radicale(t)
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := NewClient(base, svcAnna, pw)
			_, errs[i] = c.Put(context.Background(), anna+"/bookings", "race-1.ics",
				vevent("race-1", "20300110T100000Z", "20300110T103000Z", ""), "")
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrPrecondition):
			t.Errorf("create: %v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d creates won, want 1", won)
	}
}

// The rights file (design 3.17): a service user reads only its tenant's
// calendar and reads and writes only its bookings; a tenant sees nothing of
// another. Every refusal must be a 403, also for missing items and path
// tricks; the allowed requests are the control that auth works.
func TestRadicaleRights(t *testing.T) {
	base, pw := radicale(t)
	ical := []string{"Content-Type", "text/calendar; charset=utf-8"}
	item := vevent("x-1", "20300111T100000Z", "20300111T103000Z", "")
	depth0 := []string{"Depth", "0"}
	cases := []struct {
		user, method, path string
		hdr                []string
		want               int
	}{
		// controls
		{svcAnna, "PROPFIND", "/" + anna + "/calendar/", depth0, 207},
		{svcAnna, "GET", "/" + anna + "/calendar/busy-1.ics", nil, 200},
		{svcAnna, "PROPFIND", "/" + anna + "/bookings/", depth0, 207},
		{svcAnna, "GET", "/" + anna + "/bookings/missing.ics", nil, 404},
		{anna, "PROPFIND", "/" + anna + "/contacts/", depth0, 207},
		{anna, "GET", "/" + anna + "/contacts/c.vcf", nil, 200},
		// the service user: nothing but calendar (read) and bookings
		{svcAnna, "PUT", "/" + anna + "/calendar/x-1.ics", ical, 403},
		{svcAnna, "DELETE", "/" + anna + "/calendar/busy-1.ics", nil, 403},
		{svcAnna, "PROPPATCH", "/" + anna + "/calendar/", nil, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/contacts/", depth0, 403},
		{svcAnna, "GET", "/" + anna + "/contacts/c.vcf", nil, 403},
		{svcAnna, "REPORT", "/" + anna + "/contacts/", nil, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/other/", depth0, 403},
		{svcAnna, "GET", "/" + anna + "/other/busy-1.ics", nil, 403},
		{svcAnna, "MKCALENDAR", "/" + anna + "/new/", nil, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + svcAnna + "/", depth0, 403},
		{svcAnna, "MKCALENDAR", "/" + svcAnna + "/bookings/", nil, 403},
		{svcAnna, "PROPFIND", "/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + ben + "/calendar/", depth0, 403},
		{svcAnna, "GET", "/" + ben + "/calendar/busy-1.ics", nil, 403},
		{svcAnna, "PROPFIND", "/" + ben + "/bookings/", depth0, 403},
		{svcAnna, "PUT", "/" + ben + "/bookings/x-1.ics", ical, 403},
		{svcAnna, "GET", "/" + ben + "/bookings/missing.ics", nil, 403},
		{svcAnna, "PROPFIND", "/" + operator + "/calendar/", depth0, 403},
		{svcAnna, "PROPFIND", "/nobody-a1b2c3/calendar/", depth0, 403},
		// path tricks
		{svcAnna, "PROPFIND", "/" + anna + "/bookings/../../" + ben + "/calendar/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/bookings/%2e%2e/%2e%2e/" + ben + "/calendar/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + anna + "%2fbookings%2f..%2f..%2f" + ben + "/calendar/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + strings.ToUpper(anna) + "/bookings/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/Bookings/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/calendar/../contacts/", depth0, 403},
		{svcAnna, "PROPFIND", "/" + anna + "/bookingsx/", depth0, 403},
		// a tenant sees nothing of another tenant or of the operator
		{anna, "PROPFIND", "/" + ben + "/", depth0, 403},
		{anna, "PROPFIND", "/" + ben + "/calendar/", depth0, 403},
		{anna, "GET", "/" + ben + "/calendar/busy-1.ics", nil, 403},
		{anna, "GET", "/" + ben + "/calendar/missing.ics", nil, 403},
		{anna, "PUT", "/" + ben + "/bookings/x-1.ics", ical, 403},
		{anna, "PROPFIND", "/" + operator + "/contacts/", depth0, 403},
		{anna, "PROPFIND", "/" + svcAnna + "/", depth0, 403},
	}
	for _, tc := range cases {
		body := ""
		if tc.method == "PUT" {
			body = item
		}
		code, _, err := raw(base, tc.user, pw, tc.method, tc.path, body, tc.hdr...)
		if err != nil || code != tc.want {
			t.Errorf("%s %s %s: %d %v, want %d", tc.user, tc.method, tc.path, code, err, tc.want)
		}
	}
	// The client's own errors on refused requests are plain errors.
	c, _ := NewClient(base, svcAnna, pw)
	if _, err := c.Query(context.Background(), ben+"/calendar", time.Now(), time.Now().Add(time.Hour)); err == nil || err.Error() != "caldav: status 403" {
		t.Errorf("query of another tenant: %v", err)
	}
	if _, err := c.Put(context.Background(), anna+"/calendar", "x-1.ics", item, ""); err == nil || err.Error() != "caldav: PUT status 403" {
		t.Errorf("put into the busy calendar: %v", err)
	}
	// Listing the root shows only the own home.
	code, body, err := raw(base, anna, pw, "PROPFIND", "/", "", "Depth", "1")
	if err != nil || code != 207 || !strings.Contains(body, "/"+anna+"/") || strings.Contains(body, ben) || strings.Contains(body, operator) || strings.Contains(body, "svc_") {
		t.Errorf("root listing: %d %v %s", code, err, body)
	}
	// A wrong password is refused (so the 403s above are not a login fault).
	if code, _, _ := raw(base, svcAnna, pw+"x", "PROPFIND", "/"+anna+"/calendar/", "", depth0...); code != 401 {
		t.Errorf("wrong password: %d, want 401", code)
	}
}

// Count lists a collection's items, and in doing so Radicale reads each
// one and fills its item cache (design 3.17: warm). The cache is checked
// on disk: removed, then made again by Count alone.
func TestRadicaleCountWarms(t *testing.T) {
	base, pw := radicale(t)
	const n = 20
	for i := range n {
		uid := "warm-" + strconv.Itoa(i)
		if code, body, err := raw(base, operator, pw, "PUT", "/"+operator+"/other/"+uid+".ics", vevent(uid, "20300107T090000Z", "20300107T100000Z", ""),
			"Content-Type", "text/calendar; charset=utf-8"); err != nil || (code != http.StatusCreated && code != http.StatusNoContent) {
			t.Fatalf("PUT %d: %d %s %v", i, code, body, err)
		}
	}
	cache := ""
	if dir := os.Getenv("ANARCHY_RADICALE_STORAGE"); dir != "" {
		cache = filepath.Join(dir, "collection-root", operator, "other", ".Radicale.cache", "item")
		if err := os.RemoveAll(cache); err != nil {
			t.Fatal(err)
		}
	}
	c, err := NewClient(base, operator, pw)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.WithLimit(time.Minute).Count(context.Background(), []string{operator, "other"}); err != nil || got != n {
		t.Fatalf("Count: %d %v, want %d", got, err, n)
	}
	if got, err := c.Count(context.Background(), []string{operator, "calendar"}); err != nil || got != 2 {
		t.Errorf("Count calendar: %d %v, want 2", got, err)
	}
	if cache == "" {
		t.Log("no ANARCHY_RADICALE_STORAGE: cache not checked")
		return
	}
	es, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range es {
		names[e.Name()] = true
	}
	for i := range n {
		if !names["warm-"+strconv.Itoa(i)+".ics"] {
			t.Errorf("no cache entry for item %d after Count (entries: %v)", i, names)
		}
	}
	if _, err := c.Count(context.Background(), []string{ben, "calendar"}); err == nil {
		t.Error("Count of another user's calendar")
	}
}
