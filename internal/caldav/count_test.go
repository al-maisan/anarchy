// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func listing(hrefs ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
	for _, h := range hrefs {
		fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:getetag>"1"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, h)
	}
	b.WriteString(`</D:multistatus>`)
	return b.String()
}

// countItems counts the items of a listing, not the collection, and
// refuses every broken form.
func TestCountItems(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		n    int
		err  string
	}{
		"empty collection": {listing("/anna/calendar/"), 0, ""},
		"three items":      {listing("/anna/calendar/", "/anna/calendar/a.ics", "/anna/calendar/b.ics", "/anna/calendar/c%20d.ics"), 3, ""},
		"no answer":        {"", 0, ""},
		"malformed":        {"<D:multistatus xmlns:D=\"DAV:\"><D:response>", 0, "malformed XML"},
		"nested":           {`<D:multistatus xmlns:D="DAV:"><D:response><D:response><D:href>/x</D:href></D:response></D:response></D:multistatus>`, 0, "nested response"},
		"no href":          {`<D:multistatus xmlns:D="DAV:"><D:response></D:response></D:multistatus>`, 0, "without an href"},
		"two hrefs":        {`<D:multistatus xmlns:D="DAV:"><D:response><D:href>/a</D:href><D:href>/b</D:href></D:response></D:multistatus>`, 0, "two hrefs"},
		"long href":        {listing("/" + strings.Repeat("a", 4097)), 0, "href too long"},
		"too deep":         {strings.Repeat("<a>", maxXMLDepth+1) + strings.Repeat("</a>", maxXMLDepth+1), 0, "too deep"},
		"other namespace":  {`<multistatus><response><href>/a.ics</href></response></multistatus>`, 0, ""},
	} {
		n, err := countItems([]byte(c.body))
		if n != c.n || (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %d %v, want %d %q", name, n, err, c.n, c.err)
		}
	}
	many := make([]string, maxObjects*5+1)
	for i := range many {
		many[i] = fmt.Sprintf("/a/c/%d.ics", i)
	}
	if _, err := countItems([]byte(listing(many...))); err == nil || !strings.Contains(err.Error(), "too many items") {
		t.Errorf("too many: %v", err)
	}
}

// Count asks for a depth-1 listing of the escaped path, needs 207, and
// classes its errors like every call: a broken answer is ErrData, one held
// past the limit (WithLimit) ErrCut.
func TestCount(t *testing.T) {
	var mu sync.Mutex
	var gotDepth, gotPath, gotMethod string
	status, body, delay := 207, listing("/a/c/", "/a/c/x.ics"), time.Duration(0)
	set := func(st int, b string, d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		status, body, delay = st, b, d
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotDepth, gotPath, gotMethod = r.Header.Get("Depth"), r.URL.EscapedPath(), r.Method
		st, b, d := status, body, delay
		mu.Unlock()
		time.Sleep(d)
		w.WriteHeader(st)
		w.Write([]byte(b))
	}))
	defer ts.Close()
	c, _ := NewClient(ts.URL, "svc_a", "pw")
	ctx := context.Background()
	n, err := c.Count(ctx, []string{"a?b", "c"})
	mu.Lock()
	if n != 1 || err != nil || gotDepth != "1" || gotMethod != "PROPFIND" || gotPath != "/a%3Fb/c/" {
		t.Errorf("listing: %d %v, depth %q, %s %s", n, err, gotDepth, gotMethod, gotPath)
	}
	mu.Unlock()
	for _, segs := range [][]string{{"..", "c"}, {"a b", "c"}, {"a%2F", "c"}, {"a/b"}, {}} {
		if _, err := c.Count(ctx, segs); err == nil || !strings.Contains(err.Error(), "bad path") {
			t.Errorf("path %q: %v", segs, err)
		}
	}
	set(404, body, 0)
	if _, err := c.Count(ctx, []string{"a", "c"}); err == nil || errors.Is(err, ErrData) {
		t.Errorf("404: %v", err)
	}
	set(207, "<D:multistatus xmlns:D=\"DAV:\"><D:response>", 0)
	if _, err := c.Count(ctx, []string{"a", "c"}); !errors.Is(err, ErrData) {
		t.Errorf("broken: %v", err)
	}
	set(207, listing("/a/c/"), 300*time.Millisecond)
	if _, err := c.WithLimit(100*time.Millisecond).Count(ctx, []string{"a", "c"}); !errors.Is(err, ErrCut) {
		t.Errorf("past the limit: %v", err)
	}
	if n, err := c.WithLimit(time.Second).Count(ctx, []string{"a", "c"}); n != 0 || err != nil {
		t.Errorf("within a longer limit: %d %v", n, err)
	}
	if c.limit != Deadline {
		t.Error("WithLimit changed the original client")
	}
}

func FuzzCountItems(f *testing.F) {
	f.Add([]byte(listing("/a/c/", "/a/c/x.ics")))
	f.Fuzz(func(t *testing.T, b []byte) {
		if n, err := countItems(b); n < 0 || (err != nil && n != 0) {
			t.Fatalf("%d %v", n, err)
		}
	})
}
