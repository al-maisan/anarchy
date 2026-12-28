// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/probe"
	"github.com/al-maisan/anarchy/internal/probe/probetest"
)

// lister answers depth-1 PROPFINDs with sizes[path] items (a missing path
// is a 500) and passes every other request to next.
type lister struct {
	mu    sync.Mutex
	sizes map[string]int
	seen  []string
	delay time.Duration // before each listing
	next  http.Handler
}

func (l *lister) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "PROPFIND" {
		l.next.ServeHTTP(w, r)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, r.URL.Path)
	time.Sleep(l.delay)
	n, ok := l.sizes[r.URL.Path]
	if !ok || r.Header.Get("Depth") != "1" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>` + r.URL.Path + `</D:href></D:response>`)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `<D:response><D:href>%s%d.ics</D:href></D:response>`, r.URL.Path, i)
	}
	b.WriteString(`</D:multistatus>`)
	w.WriteHeader(http.StatusMultiStatus)
	w.Write([]byte(b.String()))
}

const (
	annaBusy     = "/anna-k7q2x9/calendar/"
	annaBookings = "/anna-k7q2x9/bookings/"
)

func warmEnv(t *testing.T, sizes map[string]int) *lister {
	t.Helper()
	etc, _, _ := coreEnv(t)
	l := &lister{sizes: sizes, next: http.NotFoundHandler()}
	serveRadicale(t, etc, l)
	return l
}

func TestWarmUsage(t *testing.T) {
	for _, args := range [][]string{{"x"}, {"--tenant"}, {"--tenant", "a", "b"}, {"--all"}} {
		var out, errb bytes.Buffer
		if code := run(append([]string{"warm"}, args...), &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "usage: anarchy warm") {
			t.Errorf("%q: exit %d, %q", args, code, errb.String())
		}
	}
}

// warm reads both collections of each tenant, counts the items and names
// a busy calendar above the guideline; it needs the service directories.
func TestWarm(t *testing.T) {
	l := warmEnv(t, map[string]int{annaBusy: caldav.SizeGuideline + 1, annaBookings: 3})
	for _, args := range [][]string{{"warm"}, {"warm", "--tenant", "anna-k7q2x9"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != exitOK {
			t.Fatalf("%q: exit %d: %s", args, code, errb.String())
		}
		o := out.String()
		for _, want := range []string{"tenant anna-k7q2x9: busy calendar 2001 items, bookings 3 items", "holds 2001 items, above the guideline of 2000", "ok (1 tenants)"} {
			if !strings.Contains(o, want) {
				t.Errorf("%q: no %q in %q", args, want, o)
			}
		}
	}
	if len(l.seen) != 4 || l.seen[0] != annaBusy || l.seen[1] != annaBookings {
		t.Errorf("reads: %q", l.seen)
	}
	l.mu.Lock()
	l.sizes[annaBusy] = caldav.SizeGuideline
	l.mu.Unlock()
	var out, errb bytes.Buffer
	if code := run([]string{"warm"}, &out, &errb); code != exitOK || strings.Contains(out.String(), "guideline") {
		t.Errorf("at the guideline: exit %d, %q", code, out.String())
	}
	errb.Reset()
	if code := run([]string{"warm", "--tenant", "bert"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "not a configured tenant") {
		t.Errorf("unknown tenant: exit %d, %q", code, errb.String())
	}
	t.Setenv("STATE_DIRECTORY", "rel")
	errb.Reset()
	if code := run([]string{"warm"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "must be absolute") {
		t.Errorf("relative state: exit %d, %q", code, errb.String())
	}
}

// A failed read exits 1 and names the tenant and the collection.
func TestWarmReadFails(t *testing.T) {
	warmEnv(t, map[string]int{annaBusy: 1})
	var out, errb bytes.Buffer
	if code := run([]string{"warm"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "tenant anna-k7q2x9: bookings: caldav: PROPFIND status 500") ||
		!strings.Contains(errb.String(), "1 of 1 tenants not warmed") || strings.Contains(out.String(), "ok (") {
		t.Errorf("exit %d, %q, %q", code, out.String(), errb.String())
	}
}

// check names a busy calendar above the guideline, and one it could not
// count; neither fails the check.
func TestCheckSize(t *testing.T) {
	f := &probetest.Fake{}
	etc, _, _ := coreEnv(t)
	f.Coll = annaBookings
	l := &lister{sizes: map[string]int{annaBusy: caldav.SizeGuideline + 5}, next: f}
	serveRadicale(t, etc, l)
	f.Set(probe.Name, probetest.Leftover)
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "tenant anna-k7q2x9: the busy calendar holds 2005 items") {
		t.Errorf("above: exit %d, %q, %q", code, out.String(), errb.String())
	}
	l.mu.Lock()
	delete(l.sizes, annaBusy)
	l.mu.Unlock()
	out.Reset()
	if code := run([]string{"check"}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "busy calendar not counted") ||
		!strings.Contains(out.String(), "anarchyctl warm --tenant anna-k7q2x9") {
		t.Errorf("not counted: exit %d, %q", code, out.String())
	}
}

// warm reads with its own long limit, not the 4 s cap of core's calls.
func TestWarmLongLimit(t *testing.T) {
	l := warmEnv(t, map[string]int{annaBusy: 1, annaBookings: 1})
	l.delay = caldav.Deadline + 500*time.Millisecond
	var out, errb bytes.Buffer
	if code := run([]string{"warm"}, &out, &errb); code != exitOK {
		t.Errorf("exit %d: %s", code, errb.String())
	}
}

// After one cut read check counts no other busy calendar (the cold cache
// rule of design 3.16), and neither fails the check.
func TestCheckSizeStopsAfterCut(t *testing.T) {
	etc, creds, _ := coreEnv(t)
	tpl, err := os.ReadFile(filepath.Join(etc, "tenants", "anna-k7q2x9.toml"))
	if err != nil {
		t.Fatal(err)
	}
	const bert = "bert-m3p8z2"
	for p, b := range map[string]string{filepath.Join(etc, "tenants", bert+".toml"): string(tpl), filepath.Join(creds, "radicale_svc_"+bert): "s\n"} {
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	listTenants(t, etc, "anna-k7q2x9", "bert-m3p8z2")
	probes := map[string]*probetest.Fake{}
	mux := http.NewServeMux()
	for _, n := range []string{"anna-k7q2x9", "bert-m3p8z2"} {
		f := &probetest.Fake{Coll: "/" + n + "/bookings/"}
		f.Set(probe.Name, probetest.Leftover)
		probes[n] = f
		mux.Handle(f.Coll, f)
	}
	l := &lister{sizes: map[string]int{annaBusy: 1, "/bert-m3p8z2/calendar/": 1}, delay: caldav.Deadline + 500*time.Millisecond, next: mux}
	serveRadicale(t, etc, l)
	var out, errb bytes.Buffer
	if code := run([]string{"check"}, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	o := out.String()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) != 1 || !strings.Contains(o, "tenant anna-k7q2x9: busy calendar not counted (caldav: call cut at its cap") ||
		!strings.Contains(o, "tenant bert-m3p8z2: busy calendar not counted (an earlier read was cut); after `anarchyctl warm` it is") {
		t.Errorf("reads %q, output %q", l.seen, o)
	}
}
