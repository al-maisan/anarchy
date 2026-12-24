// SPDX-License-Identifier: AGPL-3.0-or-later

// Package probetest is a small fake CalDAV server for the tests of the
// probe and of `anarchy check`: one collection, the four features of
// design 4, each of which a flag turns off or breaks. Test code only.
package probetest

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/al-maisan/anarchy/internal/probe"
)

// Leftover is a probe object left behind by a crashed run.
const Leftover = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + probe.UID + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// Fake serves one collection (Coll, e.g. "/t/bookings/").
type Fake struct {
	Coll string

	NoExpand      bool // REPORT returns the stored object with its RRULE
	NoIfNoneMatch bool // PUT with If-None-Match: * overwrites
	NoIfMatch     bool // PUT and DELETE ignore If-Match
	SameETag      bool // an update keeps the ETag
	KeepOnDelete  bool // DELETE answers 204 but keeps the object
	ReportFails   bool // REPORT answers 500
	DeleteFails   bool // DELETE answers 500
	NoDelIfMatch  bool // DELETE ignores If-Match
	// Edit, if set, changes the expanded probe instances in REPORT answers.
	Edit func(string) string
	// Hold, if set, is received from before every request is served.
	Hold chan struct{}
	// Seen, if set, gets one value per request (non-blocking).
	Seen chan struct{}
	// Before, if set, is called before each request is served.
	Before func(*http.Request)

	mu   sync.Mutex
	objs map[string]string
	tags map[string]int
	n    int
}

// Set stores an object as if a client had written it.
func (f *Fake) Set(name, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	f.objs[name] = data
	f.n++
	f.tags[name] = f.n
}

// Has says whether an object is stored.
func (f *Fake) Has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objs[name]
	return ok
}

// Get returns a stored object.
func (f *Fake) Get(name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.objs[name]
	return d, ok
}

func (f *Fake) init() {
	if f.objs == nil {
		f.objs, f.tags = map[string]string{}, map[string]int{}
	}
}

func (f *Fake) etag(name string) string { return fmt.Sprintf(`"e%d"`, f.tags[name]) }

// Expanded is what a server with expand returns for the probe event: two
// instances with a RECURRENCE-ID each and no RRULE.
func Expanded() string {
	inst := func(day string) string {
		return "BEGIN:VEVENT\r\nUID:" + probe.UID + "\r\nRECURRENCE-ID:200001" + day + "T100000Z\r\nDTSTART:200001" + day +
			"T100000Z\r\nDTEND:200001" + day + "T103000Z\r\nTRANSP:TRANSPARENT\r\nSUMMARY:anarchy probe\r\nEND:VEVENT\r\n"
	}
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//fake//EN\r\n" + inst("03") + inst("04") + "END:VCALENDAR\r\n"
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.Seen != nil {
		select {
		case f.Seen <- struct{}{}:
		default:
		}
	}
	if f.Hold != nil {
		<-f.Hold
	}
	if f.Before != nil {
		f.Before(r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.init()
	if !strings.HasPrefix(r.URL.Path, f.Coll) {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, f.Coll)
	data, exists := f.objs[name]
	switch r.Method {
	case http.MethodGet:
		if !exists {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", f.etag(name))
		fmt.Fprint(w, data)
	case http.MethodPut:
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("If-None-Match") == "*" && exists && !f.NoIfNoneMatch {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if m := r.Header.Get("If-Match"); m != "" && !f.NoIfMatch && (!exists || m != f.etag(name)) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		f.objs[name] = string(raw)
		if !f.SameETag || !exists {
			f.n++
			f.tags[name] = f.n
		}
		w.Header().Set("ETag", f.etag(name))
		if exists {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
	case http.MethodDelete:
		if !exists {
			http.NotFound(w, r)
			return
		}
		if f.DeleteFails {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !f.NoIfMatch && !f.NoDelIfMatch && r.Header.Get("If-Match") != f.etag(name) {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if !f.KeepOnDelete {
			delete(f.objs, name)
		}
		w.WriteHeader(http.StatusNoContent)
	case "REPORT":
		if f.ReportFails {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`)
		for n, d := range f.objs {
			if !f.NoExpand && strings.Contains(d, "RRULE:FREQ=DAILY;COUNT=2") {
				d = Expanded()
				if f.Edit != nil {
					d = f.Edit(d)
				}
			}
			b.WriteString(`<D:response><D:href>` + f.Coll + n + `</D:href><D:propstat><D:prop><C:calendar-data>` + esc.Replace(d) +
				`</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		}
		b.WriteString(`</D:multistatus>`)
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, b.String())
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
