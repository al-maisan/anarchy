// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequest(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Depth"))
		w.Header().Set("ETag", `"e1"`)
		w.WriteHeader(207)
	}))
	defer srv.Close()
	for base, want := range map[string]string{srv.URL: "", srv.URL + "/dav/": "/dav", srv.URL + "/dav": "/dav"} {
		c, err := NewClient(base, "u", "p")
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		code, etag, _, err := c.Request(context.Background(), "PROPFIND", []string{"john@example.org", "Work.cal"}, true, "", map[string]string{"Depth": "0"})
		if err != nil || code != 207 || etag != `"e1"` || len(got) != 1 || got[0] != "PROPFIND "+want+"/john@example.org/Work.cal/ 0" {
			t.Errorf("%s: %d %q %v %q", base, code, etag, err, got)
		}
		got = nil
		if _, _, _, err := c.Request(context.Background(), "PUT", []string{"u", "c", "x.ics"}, false, "data", nil); err != nil || got[0] != "PUT "+want+"/u/c/x.ics " {
			t.Errorf("%s: item %q %v", base, got, err)
		}
	}
	c, _ := NewClient(srv.URL, "u", "p")
	got = nil
	for _, segs := range [][]string{nil, {""}, {"."}, {".."}, {".hidden"}, {"a/b"}, {"a%2Fb"}, {"a\\b"}, {"a b"}, {"a\x00"}, {"ä"},
		{strings.Repeat("a", 129)}, {"a", "b", "c", "d", "e"}} {
		if _, _, _, err := c.Request(context.Background(), "PROPFIND", segs, true, "", nil); err == nil || !strings.Contains(err.Error(), "bad path") {
			t.Errorf("%q: %v", segs, err)
		}
	}
	if _, _, _, err := c.Request(context.Background(), "PUT", []string{"u"}, false, strings.Repeat("x", maxObject+1), nil); err == nil {
		t.Error("oversized body sent")
	}
	if len(got) != 0 {
		t.Errorf("sent %q", got)
	}
}
