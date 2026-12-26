// SPDX-License-Identifier: AGPL-3.0-or-later

package probe_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/probe"
	"github.com/al-maisan/anarchy/internal/probe/probetest"
)

const coll = "t/bookings"

func serve(t *testing.T, f *probetest.Fake) *caldav.Client {
	t.Helper()
	f.Coll = "/" + coll + "/"
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	c, err := caldav.NewClient(s.URL, "svc_t", "pw")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestProbeWorks(t *testing.T) {
	f := &probetest.Fake{}
	c := serve(t, f)
	// A probe left by a crashed run is removed first; other objects stay.
	f.Set(probe.Name, probetest.Leftover)
	f.Set("other.ics", "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")
	if err := probe.Run(context.Background(), c, coll); err != nil {
		t.Fatal(err)
	}
	if f.Has(probe.Name) {
		t.Error("probe left behind")
	}
	if !f.Has("other.ics") {
		t.Error("another object was touched")
	}
}

// Every missing or broken feature fails the probe with its own reason,
// and the probe is removed afterwards where the server allows it.
func TestProbeRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *probetest.Fake
		want string
	}{
		{"no expand", &probetest.Fake{NoExpand: true}, "no server-side expand"},
		{"query fails", &probetest.Fake{ReportFails: true}, "calendar-query: caldav: status 500"},
		{"no If-None-Match", &probetest.Fake{NoIfNoneMatch: true}, "If-None-Match: * over an existing object: want 412, got success"},
		{"no If-Match", &probetest.Fake{NoIfMatch: true}, "PUT with an old If-Match: want 412, got success"},
		{"same ETag", &probetest.Fake{SameETag: true}, "the ETag did not change"},
		{"delete keeps", &probetest.Fake{KeepOnDelete: true}, "GET after DELETE: want 404, got success"},
		{"DELETE ignores If-Match", &probetest.Fake{NoDelIfMatch: true}, "DELETE with an old If-Match: want 412, got success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := serve(t, tc.f)
			err := probe.Run(context.Background(), c, coll)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if tc.f.Has(probe.Name) && !tc.f.KeepOnDelete {
				t.Error("probe left behind after a failure")
			}
		})
	}
}

// A leftover probe that cannot be deleted stops the check before anything
// is written.
func TestProbeLeftover(t *testing.T) {
	f := &probetest.Fake{DeleteFails: true}
	c := serve(t, f)
	f.Set(probe.Name, probetest.Leftover)
	err := probe.Run(context.Background(), c, coll)
	if err == nil || !strings.Contains(err.Error(), "leftover: delete probe: caldav: DELETE status 500") {
		t.Fatalf("got %v", err)
	}
}

// A server that changed the probe instances (opaque, one instance, other
// day or length) is refused.
func TestProbeInstances(t *testing.T) {
	for name, edit := range map[string]func(string) string{
		"opaque": func(s string) string { return strings.ReplaceAll(s, "TRANSP:TRANSPARENT", "TRANSP:OPAQUE") },
		"one instance": func(s string) string {
			return s[:strings.Index(s, "BEGIN:VEVENT\r\nUID:"+probe.UID+"\r\nRECURRENCE-ID:20000104")] + "END:VCALENDAR\r\n"
		},
		"other day":    func(s string) string { return strings.ReplaceAll(s, "20000104T1", "20000105T1") },
		"other length": func(s string) string { return strings.ReplaceAll(s, "T103000Z", "T110000Z") },
		"other uid":    func(s string) string { return strings.ReplaceAll(s, "UID:"+probe.UID, "UID:x") },
	} {
		t.Run(name, func(t *testing.T) {
			f := &probetest.Fake{Edit: edit}
			c := serve(t, f)
			if err := probe.Run(context.Background(), c, coll); err == nil || !strings.Contains(err.Error(), "calendar-query:") {
				t.Fatalf("accepted: %v", err)
			}
			if f.Has(probe.Name) {
				t.Error("probe left behind")
			}
		})
	}
}

// An object under the probe's name that is not the probe (the tenant user
// can write the collection) is never deleted: not as a leftover, and not
// by the clean-up after a failed step. The check fails and names the rule.
func TestProbeKeepsForeign(t *testing.T) {
	const foreign = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:anarchy-probe-x\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	want := probe.Name + " is not anarchy's probe; remove it by hand"
	f := &probetest.Fake{}
	c := serve(t, f)
	f.Set(probe.Name, foreign)
	if err := probe.Run(context.Background(), c, coll); err == nil || err.Error() != "leftover: "+want {
		t.Fatalf("got %v", err)
	}
	// A foreign object that appears after the leftover check: the first
	// PUT gets 412, and the clean-up keeps the object.
	f = &probetest.Fake{}
	f.Before = func(r *http.Request) {
		if r.Method == http.MethodPut && !f.Has(probe.Name) {
			f.Set(probe.Name, foreign)
		}
	}
	c = serve(t, f)
	err := probe.Run(context.Background(), c, coll)
	if err == nil || !strings.Contains(err.Error(), "PUT If-None-Match: *") {
		t.Fatalf("got %v", err)
	}
	if o, ok := f.Get(probe.Name); !ok || o != foreign {
		t.Errorf("foreign object deleted or changed: %q", o)
	}
}

// failPut fails the n-th Put with err.
type failPut struct {
	probe.Calendar
	n   int
	err error
}

func (f *failPut) Put(ctx context.Context, coll, name, data, ifMatch string) (string, error) {
	if f.n--; f.n == 0 {
		return "", f.err
	}
	return f.Calendar.Put(ctx, coll, name, data, ifMatch)
}

// A step that must get a 412 but fails another way names the step and keeps
// the cause.
func TestProbeWrongError(t *testing.T) {
	boom := errors.New("boom")
	f := &probetest.Fake{}
	err := probe.Run(context.Background(), &failPut{Calendar: serve(t, f), n: 2, err: boom}, coll)
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "over an existing object: want 412, got: boom") {
		t.Fatalf("got %v", err)
	}
	if f.Has(probe.Name) {
		t.Error("probe left behind after a failure")
	}
}
