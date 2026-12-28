// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeStore is a CalDAV object store with ETags and the conditional
// requests of RFC 7232, enough to test the client's answers.
type fakeStore struct {
	mu   sync.Mutex
	objs map[string]string
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, p, _ := r.BasicAuth(); u != "svc_anna" || p != "pw" {
		w.WriteHeader(401)
		return
	}
	cur, ok := f.objs[r.URL.Path]
	etag := fmt.Sprintf(`"%d-%d"`, len(cur), len(f.objs))
	switch r.Method {
	case "GET":
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", etag)
		io.WriteString(w, cur)
	case "PUT":
		if r.Header.Get("If-None-Match") == "*" && ok || r.Header.Get("If-Match") != "" && (!ok || r.Header.Get("If-Match") != etag) {
			w.WriteHeader(412)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objs[r.URL.Path] = string(b)
		w.Header().Set("ETag", fmt.Sprintf(`"%d-%d"`, len(b), len(f.objs)))
		if ok {
			w.WriteHeader(204)
		} else {
			w.WriteHeader(201)
		}
	case "DELETE":
		if !ok {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("If-Match") != etag {
			w.WriteHeader(412)
			return
		}
		delete(f.objs, r.URL.Path)
		w.WriteHeader(204)
	}
}

func TestObjects(t *testing.T) {
	ts := httptest.NewServer(&fakeStore{objs: map[string]string{}})
	defer ts.Close()
	c, _ := NewClient(ts.URL, "svc_anna", "pw")
	ctx := context.Background()
	const coll, name = "anna-k7q2x9/bookings", "0f8fad5b-d9cb-469f-a165-70867728950e.ics"
	if _, err := c.Get(ctx, coll, name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	etag, err := c.Put(ctx, coll, name, "BEGIN:VCALENDAR", "")
	if err != nil || etag == "" {
		t.Fatalf("create: %q %v", etag, err)
	}
	// A second create (a replay, or another request for the same name) is a
	// 412: If-None-Match: * protects the first.
	if _, err := c.Put(ctx, coll, name, "OTHER", ""); !errors.Is(err, ErrPrecondition) {
		t.Errorf("second create: %v", err)
	}
	o, err := c.Get(ctx, coll, name)
	if err != nil || o.Data != "BEGIN:VCALENDAR" || o.ETag != etag {
		t.Fatalf("get: %+v %v", o, err)
	}
	if _, err := c.Put(ctx, coll, name, "NEW", `"stale"`); !errors.Is(err, ErrPrecondition) {
		t.Errorf("update with a stale ETag: %v", err)
	}
	e2, err := c.Put(ctx, coll, name, "NEW", o.ETag)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := c.Delete(ctx, coll, name, o.ETag); !errors.Is(err, ErrPrecondition) {
		t.Errorf("delete with an old ETag: %v", err)
	}
	if err := c.Delete(ctx, coll, name, e2); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := c.Delete(ctx, coll, name, e2); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete again: %v", err)
	}
	for _, bad := range []string{"../x.ics", "X.ics", "a.txt", ".ics", strings.Repeat("a", 70) + ".ics", "a/b.ics"} {
		if _, err := c.Get(ctx, coll, bad); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("object name %q: %v", bad, err)
		}
	}
}

// Refused before anything is sent: an If-Match that is not an ETag, and
// objects over the size cap; an answer over the cap is refused too.
func TestObjectRefusals(t *testing.T) {
	hits := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, strings.Repeat("x", maxObject+1))
	}))
	defer ts.Close()
	c, _ := NewClient(ts.URL, "svc_anna", "pw")
	ctx := context.Background()
	for _, bad := range []string{"not-an-etag", `"a"` + "\r\nX-Injected: 1", `"a b"`, `""`, `W/"a`, `"` + strings.Repeat("a", 129) + `"`, `"a"x`} {
		if _, err := c.Put(ctx, "a/bookings", "x.ics", "d", bad); err == nil || err.Error() != "caldav: bad ETag" {
			t.Errorf("Put If-Match %q: %v", bad, err)
		}
		if err := c.Delete(ctx, "a/bookings", "x.ics", bad); err == nil || err.Error() != "caldav: bad ETag" {
			t.Errorf("Delete If-Match %q: %v", bad, err)
		}
	}
	if _, err := c.Put(ctx, "a/bookings", "x.ics", strings.Repeat("x", maxObject+1), ""); err == nil || err.Error() != "caldav: object too large" {
		t.Errorf("large object: %v", err)
	}
	if hits != 0 {
		t.Fatalf("%d refused requests reached the server", hits)
	}
	if _, err := c.Get(ctx, "a/bookings", "x.ics"); !errors.Is(err, ErrData) || !strings.HasSuffix(err.Error(), "caldav: answer too large") {
		t.Errorf("large answer: %v", err)
	}
}

// Only a clean 404 is "not found" and only a 412 a precondition failure;
// an error status changes nothing (design 3.5: "any error: no change").
func TestObjectErrors(t *testing.T) {
	for _, code := range []int{500, 403, 401, 409} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		c, _ := NewClient(ts.URL, "svc_anna", "pw")
		_, gerr := c.Get(context.Background(), "a/bookings", "x.ics")
		_, perr := c.Put(context.Background(), "a/bookings", "x.ics", "d", "")
		derr := c.Delete(context.Background(), "a/bookings", "x.ics", `"e"`)
		for _, err := range []error{gerr, perr, derr} {
			if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPrecondition) {
				t.Errorf("status %d: %v", code, err)
			}
		}
		ts.Close()
	}
	// An odd ETag from the server is never sent back.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", "\"a\r\nX-Injected: 1\"")
		io.WriteString(w, "x")
	}))
	defer ts.Close()
	c, _ := NewClient(ts.URL, "svc_anna", "pw")
	if o, err := c.Get(context.Background(), "a/bookings", "x.ics"); err == nil || err.Error() != "caldav: GET without a usable ETag" {
		t.Errorf("odd ETag: %+v %v", o, err)
	}
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "x") }))
	defer none.Close()
	c, _ = NewClient(none.URL, "svc_anna", "pw")
	if o, err := c.Get(context.Background(), "a/bookings", "x.ics"); err == nil || err.Error() != "caldav: GET without a usable ETag" {
		t.Errorf("no ETag: %+v %v", o, err)
	}
}
