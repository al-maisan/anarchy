// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func cal(body string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" + body + "END:VCALENDAR\r\n"
}

func ev(lines ...string) string {
	return "BEGIN:VEVENT\r\nUID:x\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

func TestParseCalendar(t *testing.T) {
	es, err := ParseCalendar(cal(
		ev("DTSTART:20261221T090000Z", "DTEND:20261221T100000Z") +
			ev("DTSTART;VALUE=DATE:20261224", "DTEND;VALUE=DATE:20261226") +
			ev("DTSTART:20261222T090000Z", "DURATION:PT1H30M") +
			ev("DTSTART:20261223T090000Z", "DTEND:20261223T100000Z", "TRANSP:TRANSPARENT") +
			ev("DTSTART:20261223T110000Z", "DTEND:20261223T120000Z", "STATUS:CANCELLED") +
			ev("DTSTART;VALUE=DATE:20261231") +
			ev("DTSTART:20261228T090000Z", "SUMMARY;LANGUAGE=\"en:x\":a folded", " line", "DTEND:20261228T100000Z") +
			"BEGIN:VTIMEZONE\r\nTZID:Europe/Berlin\r\nEND:VTIMEZONE\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 7 {
		t.Fatalf("%d events", len(es))
	}
	if !es[0].Start.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) || !es[0].End.Equal(time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("event 0: %+v", es[0])
	}
	if !es[1].AllDay || es[1].StartDate.Day() != 24 || es[1].EndDate.Day() != 26 {
		t.Errorf("all-day: %+v", es[1])
	}
	if es[2].End.Sub(es[2].Start) != 90*time.Minute {
		t.Errorf("duration: %+v", es[2])
	}
	if !es[3].Transparent || !es[4].Cancelled {
		t.Error("transparent or cancelled not read")
	}
	if !es[5].AllDay || es[5].EndDate.Sub(es[5].StartDate) != 24*time.Hour {
		t.Errorf("date without end: %+v", es[5])
	}
	for name, c := range map[string]struct {
		data string
		want error
	}{
		"rrule":           {cal(ev("DTSTART:20261221T090000Z", "RRULE:FREQ=DAILY")), ErrNotExpanded},
		"rdate":           {cal(ev("DTSTART:20261221T090000Z", "RDATE:20261222T090000Z")), ErrNotExpanded},
		"tzid":            {cal(ev("DTSTART;TZID=Europe/Berlin:20261221T090000", "DTEND:20261221T100000Z")), ErrNotExpanded},
		"floating":        {cal(ev("DTSTART:20261221T090000", "DTEND:20261221T100000")), ErrNotExpanded},
		"no dtstart":      {cal(ev("DTEND:20261221T100000Z")), nil},
		"end before":      {cal(ev("DTSTART:20261221T100000Z", "DTEND:20261221T090000Z")), nil},
		"mixed types":     {cal(ev("DTSTART;VALUE=DATE:20261221", "DTEND:20261221T100000Z")), nil},
		"bad duration":    {cal(ev("DTSTART:20261221T090000Z", "DURATION:-PT1H")), nil},
		"unbalanced":      {"BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nEND:VCALENDAR\r\n", nil},
		"unterminated":    {"BEGIN:VCALENDAR\r\n", nil},
		"no value":        {cal("BEGIN:VEVENT\r\nDTSTART\r\nEND:VEVENT\r\n"), nil},
		"open quote":      {cal(ev("DTSTART:20261221T090000Z", "X;A=\"b:c")), nil},
		"long line":       {cal(ev("DTSTART:20261221T090000Z", "SUMMARY:"+strings.Repeat("x", maxLine))), nil},
		"too large":       {strings.Repeat("X:y\r\n", maxObject/5+1), nil},
		"too many events": {cal(strings.Repeat(ev("DTSTART:20261221T090000Z"), maxVEvents+1)), nil},
		"too deep":        {strings.Repeat("BEGIN:X\r\n", maxNesting+1), nil},
	} {
		_, err := ParseCalendar(c.data)
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The caps fit a 365-day horizon (#76): a daily event with two alarms,
// expanded to 367 instances, parses; an all-day event with DTEND equal to
// DTSTART blocks its day.
func TestHorizonCaps(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 367; i++ {
		d := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("20060102T150405Z")
		b.WriteString(ev("DTSTART:"+d, "DURATION:PT1H", "SUMMARY:Daily stand-up with a longer title", "DESCRIPTION:"+strings.Repeat("agenda ", 100),
			"BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT10M\r\nDESCRIPTION:Reminder\r\nEND:VALARM",
			"BEGIN:VALARM\r\nACTION:DISPLAY\r\nTRIGGER:-PT1M\r\nDESCRIPTION:Reminder\r\nEND:VALARM"))
	}
	es, err := ParseCalendar(cal(b.String()))
	if err != nil || len(es) != 367 {
		t.Fatalf("daily event over a year (%d KB): %d events, %v", b.Len()>>10, len(es), err)
	}
	for _, c := range []string{"DTEND;VALUE=DATE:20261224", "DTEND;VALUE=DATE:20261223"} {
		es, err := ParseCalendar(cal(ev("DTSTART;VALUE=DATE:20261224", c)))
		if err != nil || len(es) != 1 || es[0].EndDate.Sub(es[0].StartDate) != 24*time.Hour {
			t.Errorf("%s: %+v %v", c, es, err)
		}
	}
}

func multistatus(objs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`)
	for i, o := range objs {
		b.WriteString(`<D:response><D:href>/anna/calendar/` + string(rune('a'+i)) + `.ics</D:href><D:propstat><D:prop><C:calendar-data>`)
		o = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(o)
		b.WriteString(o + `</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	}
	b.WriteString(`</D:multistatus>`)
	return b.String()
}

func TestParseMultistatus(t *testing.T) {
	es, err := ParseMultistatus([]byte(multistatus(
		cal(ev("DTSTART:20261221T090000Z", "DTEND:20261221T100000Z")),
		cal(ev("DTSTART:20261222T090000Z", "DTEND:20261222T100000Z", "SUMMARY:a <b> & c")+ev("DTSTART:20261229T090000Z", "DTEND:20261229T100000Z")),
	)))
	if err != nil || len(es) != 3 {
		t.Fatalf("%v, %d events", err, len(es))
	}
	if _, err := ParseMultistatus([]byte(multistatus(cal(ev("DTSTART:20261221T090000Z", "RRULE:FREQ=WEEKLY"))))); !errors.Is(err, ErrNotExpanded) {
		t.Errorf("rrule in multistatus: %v", err)
	}
	for name, b := range map[string]string{
		"too deep":     strings.Repeat("<a>", maxXMLDepth+1) + strings.Repeat("</a>", maxXMLDepth+1),
		"malformed":    `<D:multistatus xmlns:D="DAV:"><D:response>`,
		"too large":    "<a>" + strings.Repeat("x", maxAnswer) + "</a>",
		"entity":       `<?xml version="1.0"?><!DOCTYPE a [<!ENTITY x "xxxxxxxx">]><a>&x;&x;</a>`,
		"nested":       `<D:response xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:calendar-data><C:calendar-data/></C:calendar-data></D:response>`,
		"big object":   `<D:response xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:calendar-data>` + strings.Repeat("x", maxObject+1) + `</C:calendar-data></D:response>`,
		"404 propstat": `<D:multistatus xmlns:D="DAV:"><D:response><D:href>/a/calendar/x.ics</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response></D:multistatus>`,
		"empty data":   `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:response><C:calendar-data/></D:response></D:multistatus>`,
		"blank data":   `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:response><C:calendar-data>  </C:calendar-data></D:response></D:multistatus>`,
		"two data":     `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:response><C:calendar-data>` + cal("") + `</C:calendar-data><C:calendar-data>` + cal("") + `</C:calendar-data></D:response></D:multistatus>`,
		"data outside": `<m xmlns:C="urn:ietf:params:xml:ns:caldav"><C:calendar-data>` + cal("") + `</C:calendar-data></m>`,
		"not utf8":     `<?xml version="1.0" encoding="iso-8859-1"?><a/>`,
	} {
		if _, err := ParseMultistatus([]byte(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClient(t *testing.T) {
	var got *http.Request
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(multistatus(cal(ev("DTSTART:20261221T090000Z", "DTEND:20261221T100000Z")))))
	}))
	defer ts.Close()
	c, err := NewClient(ts.URL, "svc_anna", "pw")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	es, err := c.Query(context.Background(), "anna-k7q2x9/calendar", from, from.AddDate(0, 0, 21))
	if err != nil || len(es) != 1 {
		t.Fatalf("%v %d", err, len(es))
	}
	u, p, _ := got.BasicAuth()
	if got.Method != "REPORT" || got.Header.Get("Depth") != "1" || got.URL.Path != "/anna-k7q2x9/calendar/" || u != "svc_anna" || p != "pw" {
		t.Errorf("request: %s %s depth=%s user=%s", got.Method, got.URL.Path, got.Header.Get("Depth"), u)
	}
	if !strings.Contains(body, `<C:expand start="20261221T000000Z" end="20270111T000000Z"/>`) || !strings.Contains(body, `<C:time-range start="20261221T000000Z"`) {
		t.Errorf("query body: %s", body)
	}
	for _, bad := range []string{"anna-k7q2x9", "../x/calendar", "anna/../b", "anna%2fb/calendar", ".x/calendar", "a/b/c/d/e", "anna/cal endar"} {
		if _, err := c.Query(context.Background(), bad, from, from); err == nil {
			t.Errorf("collection %q accepted", bad)
		}
	}
	for _, u := range []string{"http://cal.example.org/", "ftp://127.0.0.1/", "https://u:p@cal.example.org/", "https://cal.example.org/?x"} {
		if _, err := NewClient(u, "a", "b"); err == nil {
			t.Errorf("URL %q accepted", u)
		}
	}
	if _, err := NewClient(ts.URL, "", ""); err == nil {
		t.Error("no credentials accepted")
	}
}

// TestHostileServer: every bad answer is an error of the right class
// (design 3.16): a call held past its cap is ErrCut (also while the body
// is read), a broken or oversized answer ErrData, anything else neither.
func TestHostileServer(t *testing.T) {
	slow := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if status == 0 {
				time.Sleep(2 * time.Second) // no header at all
				return
			}
			w.WriteHeader(status)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Second)
		}
	}
	for name, c := range map[string]struct {
		h     http.HandlerFunc
		class error // nil: neither
	}{
		"redirect": {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, nil},
		"404":      {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }, nil},
		"503":      {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }, nil},
		"200":      {func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(multistatus())) }, nil},
		"huge": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(207)
			w.Write([]byte(strings.Repeat("x", maxAnswer+1)))
		}, ErrData},
		"malformed": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(207); w.Write([]byte("<a>")) }, ErrData},
		"bad event": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(207)
			w.Write([]byte(multistatus("BEGIN:VCALENDAR")))
		}, ErrData},
		"slow body": {slow(207), ErrCut},
		"no header": {slow(0), ErrCut},
	} {
		ts := httptest.NewServer(c.h)
		cl, _ := NewClient(ts.URL, "svc_anna", "pw")
		cl.limit = 300 * time.Millisecond
		start := time.Now()
		_, err := cl.Query(context.Background(), "anna/calendar", time.Now(), time.Now())
		if err == nil || time.Since(start) > time.Second {
			t.Errorf("%s: %v after %v", name, err, time.Since(start))
		}
		for _, k := range []error{ErrCut, ErrData} {
			if errors.Is(err, k) != (k == c.class) {
				t.Errorf("%s: %v: class %v, want %v", name, err, k, c.class)
			}
		}
		ts.Close()
	}
}

// TestCallerDeadlineIsNoCut: a call ended by the caller's own deadline
// (the turn's) is not a cut at the cap; the same on the object calls,
// whose oversized answers are ErrData.
func TestCallerDeadlineIsNoCut(t *testing.T) {
	var huge atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if huge.Load() {
			w.Header().Set("ETag", `"1"`)
			w.Write([]byte(strings.Repeat("x", maxObject+1)))
			return
		}
		time.Sleep(time.Second)
	}))
	defer ts.Close()
	cl, _ := NewClient(ts.URL, "svc_anna", "pw")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := cl.Query(ctx, "anna/calendar", time.Now(), time.Now()); err == nil || errors.Is(err, ErrCut) || errors.Is(err, ErrData) {
		t.Errorf("caller's deadline: %v", err)
	}
	cl.limit = 100 * time.Millisecond
	if _, err := cl.Get(context.Background(), "anna/bookings", "x.ics"); !errors.Is(err, ErrCut) {
		t.Errorf("GET held past the cap: %v", err)
	}
	huge.Store(true)
	if _, err := cl.Get(context.Background(), "anna/bookings", "x.ics"); !errors.Is(err, ErrData) || errors.Is(err, ErrCut) {
		t.Errorf("GET too large: %v", err)
	}
}

func FuzzParseCalendar(f *testing.F) {
	f.Add(cal(ev("DTSTART:20261221T090000Z", "DTEND:20261221T100000Z")))
	f.Add(cal(ev("DTSTART;VALUE=DATE:20261224")))
	f.Fuzz(func(t *testing.T, s string) {
		if es, err := ParseCalendar(s); err == nil {
			for _, e := range es {
				if !e.AllDay && e.End.Before(e.Start) {
					t.Fatal("event ends before it starts")
				}
			}
		}
	})
}

func FuzzParseMultistatus(f *testing.F) {
	f.Add([]byte(multistatus(cal(ev("DTSTART:20261221T090000Z", "DTEND:20261221T100000Z")))))
	f.Fuzz(func(t *testing.T, b []byte) { _, _ = ParseMultistatus(b) })
}
