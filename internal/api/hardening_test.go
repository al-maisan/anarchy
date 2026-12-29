// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// send does one request with the given headers (Host as the proxy passes
// it, unless set) and returns the answer.
func (e *env) send(method, path string, hdr map[string]string, body []byte) (int, http.Header, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.pub.URL+path, bytes.NewReader(body))
	req.Host = host
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// hardened checks the response headers every answer carries (design 3.15).
func hardened(h http.Header) string {
	for _, kv := range securityHeaders {
		if h.Get(kv[0]) != kv[1] {
			return "missing " + kv[0]
		}
	}
	if h.Get("Content-Type") != "application/json; charset=utf-8" || h.Get("Cache-Control") != "no-store" {
		return "content type or cache control"
	}
	for k := range h {
		if strings.HasPrefix(k, "Access-Control-") || k == "Set-Cookie" || k == "Content-Encoding" || k == "Server" || k == "Vary" {
			return "has " + k
		}
	}
	return ""
}

// TestRequestRules: one row per rule of "Request checks" (design 3.15)
// that the handler enforces; each asserts status, the fixed body and the
// counted kind.
func TestRequestRules(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	big := []byte(`{"id":"` + strings.Repeat("a", 16<<10) + `"}`)
	jsonCT := map[string]string{"Content-Type": ct}
	for name, c := range map[string]struct {
		method, path string
		hdr          map[string]string
		body         []byte
		code         int
		err, kind    string
	}{
		"other host":               {"GET", "/api/" + anna + "/slots", map[string]string{"Host": "evil.example.org"}, nil, 421, "misdirected", "host"},
		"host with port":           {"GET", "/api/" + anna + "/slots", map[string]string{"Host": "book.example.org:8443"}, nil, 421, "misdirected", "host"},
		"host as address":          {"GET", "/api/" + anna + "/slots", map[string]string{"Host": "127.0.0.1"}, nil, 421, "misdirected", "host"},
		"query":                    {"GET", "/api/" + anna + "/slots?a=1", nil, nil, 400, "bad_request", "query"},
		"empty query":              {"GET", "/api/" + anna + "/slots?", nil, nil, 400, "bad_request", "query"},
		"encoded slash":            {"GET", "/api/" + anna + "%2Fslots", nil, nil, 400, "bad_request", "path"},
		"encoded slash, lowercase": {"GET", "/api/" + anna + "%2fslots", nil, nil, 400, "bad_request", "path"},
		"encoded dot segment":      {"GET", "/api/" + anna + "/%2e%2e/" + anna + "/slots", nil, nil, 400, "bad_request", "path"},
		"encoded dot, uppercase":   {"GET", "/api/" + anna + "/%2E/slots", nil, nil, 400, "bad_request", "path"},
		"encoded letter":           {"GET", "/api/" + anna + "/%73lots", nil, nil, 400, "bad_request", "path"},
		"double slash":             {"GET", "/api//" + anna + "/slots", nil, nil, 400, "bad_request", "path"},
		"dot segment":              {"GET", "/api/" + anna + "/../" + anna + "/slots", nil, nil, 400, "bad_request", "path"},
		"dot":                      {"GET", "/api/" + anna + "/./slots", nil, nil, 400, "bad_request", "path"},
		"target over 512":          {"GET", "/api/" + anna + "/" + strings.Repeat("a", 512), nil, nil, 400, "bad_request", "smuggling"},
		"unknown route":            {"GET", "/api/" + anna + "/admin", nil, nil, 404, "not_found", "path"},
		"outside /api":             {"GET", "/etc/passwd", nil, nil, 404, "not_found", "path"},
		"bad name":                 {"GET", "/api/Anna-K7Q2X9/slots", nil, nil, 404, "not_found", "path"},
		"HEAD":                     {"HEAD", "/api/" + anna + "/slots", nil, nil, 405, "", "method"},
		"OPTIONS":                  {"OPTIONS", "/api/" + anna + "/slots", nil, nil, 405, "method", "method"},
		"TRACE":                    {"TRACE", "/api/" + anna + "/slots", nil, nil, 405, "method", "method"},
		"PUT":                      {"PUT", "/api/" + anna + "/book", nil, nil, 405, "method", "method"},
		"DELETE":                   {"DELETE", "/api/" + anna + "/book", nil, nil, 405, "method", "method"},
		"PATCH":                    {"PATCH", "/api/" + anna + "/book", nil, nil, 405, "method", "method"},
		"GET a POST route":         {"GET", "/api/" + anna + "/confirm", nil, nil, 405, "method", "method"},
		"POST a GET route":         {"POST", "/api/" + anna + "/challenge/book", jsonCT, []byte(`{}`), 405, "method", "method"},
		"no content type":          {"POST", "/api/" + anna + "/book", nil, []byte(`{}`), 415, "unsupported_type", "content_type"},
		"text/plain":               {"POST", "/api/" + anna + "/book", map[string]string{"Content-Type": "text/plain"}, []byte(`{}`), 415, "unsupported_type", "content_type"},
		"form":                     {"POST", "/api/" + anna + "/book", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(`a=b`), 415, "unsupported_type", "content_type"},
		"latin1 charset":           {"POST", "/api/" + anna + "/book", map[string]string{"Content-Type": "application/json; charset=latin1"}, []byte(`{}`), 415, "unsupported_type", "content_type"},
		"extra parameter":          {"POST", "/api/" + anna + "/book", map[string]string{"Content-Type": "application/json; charset=utf-8; a=b"}, []byte(`{}`), 415, "unsupported_type", "content_type"},
		"too large":                {"POST", "/api/" + anna + "/book", jsonCT, big, 413, "too_large", "size"},
		"not an object":            {"POST", "/api/" + anna + "/book", jsonCT, []byte(`[]`), 400, "bad_request", "json"},
		"trailing data":            {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":"x","altcha":"y"} {}`), 400, "bad_request", "json"},
		"unknown key":              {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":"x","altcha":"y","z":"1"}`), 400, "bad_request", "json"},
		"duplicate key":            {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":"x","token":"x","altcha":"y"}`), 400, "bad_request", "json"},
		"number for string":        {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":1,"altcha":"y"}`), 400, "bad_request", "json"},
		"nested":                   {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":{"a":{"b":{"c":{}}}},"altcha":"y"}`), 400, "bad_request", "json"},
		"missing field":            {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"altcha":"y"}`), 400, "bad_request", "json"},
		"bad UTF-8":                {"POST", "/api/" + anna + "/confirm", jsonCT, []byte("{\"token\":\"\xff\",\"altcha\":\"y\"}"), 400, "bad_request", "json"},
		"NUL":                      {"POST", "/api/" + anna + "/confirm", jsonCT, []byte("{\"token\":\"\x00\",\"altcha\":\"y\"}"), 400, "bad_request", "json"},
		"field rule (token)":       {"POST", "/api/" + anna + "/confirm", jsonCT, []byte(`{"token":"x","altcha":"y"}`), 400, "bad_request", "field"},
		"field rule (email)":       {"POST", "/api/" + anna + "/book", jsonCT, []byte(`{"id":"` + uuid + `","slot":"` + slot + `","name":"A","email":"no","altcha":"y"}`), 400, "bad_request", "field"},
		"slot not offered":         {"POST", "/api/" + anna + "/book", jsonCT, []byte(`{"id":"` + uuid + `","slot":"2026-12-21T11:00Z/30","name":"A","email":"a@example.org","altcha":"eA"}`), 400, "bad_request", "field"},
		"proof of work wrong":      {"POST", "/api/" + anna + "/book", jsonCT, []byte(`{"id":"` + uuid + `","slot":"` + slot + `","name":"A","email":"a@example.org","altcha":"eA"}`), 400, "bad_request", "proof"},
		"charset=UTF-8 accepted":   {"POST", "/api/" + anna + "/book", map[string]string{"Content-Type": "application/json; charset=UTF-8"}, []byte(`[]`), 400, "bad_request", "json"},
	} {
		before := e.store.Rejections()[c.kind]
		code, h, body := e.send(c.method, c.path, c.hdr, c.body)
		if code != c.code {
			t.Errorf("%s: %d %s, want %d", name, code, body, c.code)
			continue
		}
		if c.err != "" && strings.TrimSpace(body) != `{"error":"`+c.err+`"}` {
			t.Errorf("%s: body %q", name, body)
		}
		if p := hardened(h); p != "" {
			t.Errorf("%s: headers: %s", name, p)
		}
		if c.code == 405 && h.Get("Allow") == "" {
			t.Errorf("%s: no Allow", name)
		}
		if got := e.store.Rejections()[c.kind]; got != before+1 {
			t.Errorf("%s: kind %s counted %d → %d", name, c.kind, before, got)
		}
	}
	// Good answers carry the same headers.
	for _, p := range []string{"slots", "config", "challenge/book"} {
		if code, h, _ := e.send("GET", "/api/"+anna+"/"+p, nil, nil); code != 200 || hardened(h) != "" {
			t.Errorf("%s: %d %s", p, code, hardened(h))
		}
	}
	// Host matching ignores case (DNS names do), nothing else.
	if code, _, _ := e.send("GET", "/api/"+anna+"/slots", map[string]string{"Host": "BOOK.example.org"}, nil); code != 200 {
		t.Errorf("upper-case host: %d", code)
	}
}

// TestInFlightAndPanic: a full in-flight cap (global, or one tenant's)
// answers 503, a panic 500; both with fixed bodies, both counted, and a
// panic frees its slots.
func TestInFlightAndPanic(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	for range maxInFlight {
		e.api.busy <- struct{}{}
	}
	code, h, body := e.send("GET", "/api/"+anna+"/slots", nil, nil)
	if code != 503 || strings.TrimSpace(body) != `{"error":"busy"}` || h.Get("Retry-After") == "" || e.store.Rejections()["in_flight"] != 1 {
		t.Errorf("full: %d %q %v", code, body, e.store.Rejections())
	}
	for range maxInFlight {
		<-e.api.busy
	}
	if code, _, _ := e.send("GET", "/api/"+anna+"/slots", nil, nil); code != 200 {
		t.Errorf("after: %d", code)
	}
	// 4 in flight on anna's page: a 5th there gets 503, bob's page passes.
	for range maxInFlightTenant {
		if !e.api.takeFlight(anna) {
			t.Fatal("tenant slot refused below the cap")
		}
	}
	code, h, body = e.send("GET", "/api/"+anna+"/slots", nil, nil)
	if code != 503 || strings.TrimSpace(body) != `{"error":"busy"}` || h.Get("Retry-After") == "" || hardened(h) != "" || e.store.Rejections()["in_flight"] != 2 {
		t.Errorf("tenant full: %d %q %v", code, body, e.store.Rejections())
	}
	if code, _, _ := e.send("GET", "/api/"+bob+"/slots", nil, nil); code != 200 {
		t.Errorf("other tenant: %d", code)
	}
	for range maxInFlightTenant {
		e.api.freeFlight(anna)
	}
	if code, _, _ := e.send("GET", "/api/"+anna+"/slots", nil, nil); code != 200 || len(e.api.flight) != 0 {
		t.Errorf("tenant after: %d %v", code, e.api.flight)
	}
	// A panic after the tenant's slot was taken frees it too.
	p := e.api.pow
	e.api.pow = nil // the challenge route dereferences it
	code, _, body = e.send("GET", "/api/"+anna+"/challenge/book", nil, nil)
	if code != 500 || strings.TrimSpace(body) != `{"error":"internal"}` || len(e.api.flight) != 0 || len(e.api.busy) != 0 {
		t.Errorf("panic with a tenant slot: %d %q %v", code, body, e.api.flight)
	}
	e.api.pow = p
	e.api.store = nil // the next request dereferences it
	code, h, body = e.send("GET", "/api/"+anna+"/slots", nil, nil)
	if code != 500 || strings.TrimSpace(body) != `{"error":"internal"}` || hardened(h) != "" || e.store.Rejections()["panic"] != 2 {
		t.Errorf("panic: %d %q %s %v", code, body, hardened(h), e.store.Rejections())
	}
	if len(e.api.busy) != 0 || len(e.api.flight) != 0 {
		t.Errorf("a panic kept its in-flight slot: %d %v", len(e.api.busy), e.api.flight)
	}
}

// TestNoOracle: unknown, repeated (used) and known tokens on every link
// route get the same status and body (design 3.15). The api cannot tell
// expired ones; their form is the same as a known one's.
func TestNoOracle(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	k, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, anna)
	known, _ := keys.Token(k, uuid, keys.Confirm, 0)
	unknown, _ := keys.Token(k, "1f8fad5b-d9cb-469f-a165-70867728950e", keys.Confirm, 0)
	other, _ := keys.Token(k, uuid, keys.Cancel, 0) // a known ID with the wrong purpose
	var first string
	for _, route := range []string{"confirm", "cancel"} {
		for name, tok := range map[string]string{"known": known, "unknown": unknown, "wrong purpose": other, "repeat": known} {
			b, _ := json.Marshal(map[string]string{"token": tok, "altcha": e.solve(anna, route)})
			code, h, body := e.send("POST", "/api/"+anna+"/"+route, map[string]string{"Content-Type": ct}, b)
			got := strings.Join([]string{http.StatusText(code), body, h.Get("Content-Length")}, "|")
			if first == "" {
				first = got
			}
			if code != 202 || got != first {
				t.Errorf("%s %s: %q, want %q", route, name, got, first)
			}
		}
	}
}

// TestCanary: a random canary in every field and header never comes back
// in an answer or a log line, on good and refused requests alike.
func TestCanary(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	canary := "cAnArY" + strings.Repeat("7", 5)
	mail := canary + "@example.org"
	hdr := map[string]string{"Content-Type": ct, "User-Agent": canary, "Referer": "https://" + canary + ".example.org/", "Cookie": "c=" + canary,
		"X-Canary": canary, "Accept-Language": canary, "Origin": "https://" + canary + ".example.org"}
	bodies := map[string][]byte{
		"book":       []byte(`{"id":"` + uuid + `","slot":"` + slot + `","name":"` + canary + `","email":"` + mail + `","note":"` + canary + `","altcha":"` + e.solve(anna, "book") + `"}`),
		"book bad":   []byte(`{"id":"` + canary + `","slot":"` + canary + `","name":"` + canary + `","email":"` + canary + `","note":"` + canary + `","altcha":"` + canary + `"}`),
		"confirm":    []byte(`{"token":"` + canary + `","altcha":"` + canary + `"}`),
		"reschedule": []byte(`{"token":"` + canary + `","slot":"` + canary + `","altcha":"` + canary + `"}`),
		"nomail":     []byte(`{"token":"` + canary + `","altcha":"` + canary + `","` + canary + `":"1"}`),
		"junk":       []byte(canary),
	}
	var seen bytes.Buffer
	check := func(what string, code int, h http.Header, body string) {
		seen.WriteString(body)
		for k, vs := range h {
			seen.WriteString(k + strings.Join(vs, ""))
		}
		if strings.Contains(strings.ToLower(seen.String()), strings.ToLower(canary)) {
			t.Errorf("%s (%d): canary in the answer", what, code)
		}
		seen.Reset()
	}
	for route, b := range bodies {
		r := strings.Fields(route)[0]
		if r == "junk" {
			r = "book"
		}
		code, h, body := e.send("POST", "/api/"+anna+"/"+r, hdr, b)
		check(route, code, h, body)
	}
	for _, p := range []string{"/api/" + canary + "/slots", "/api/" + anna + "/" + canary, "/api/" + anna + "/slots?" + canary, "/" + canary} {
		code, h, body := e.send("GET", p, hdr, nil)
		check(p, code, h, body)
	}
	code, h, body := e.send("GET", "/api/"+anna+"/slots", map[string]string{"Host": canary + ".example.org"}, nil)
	check("host", code, h, body)
	// The pre-check's refusals echo nothing either.
	addr, _ := rawServer(t, e.api)
	for _, req := range []string{
		"GET /" + canary + " HTTP/1.0\r\nHost: " + canary + "\r\n\r\n",
		"GET /x HTTP/1.1\r\nHost: book.example.org\r\nX-" + canary + ": a\r\n b\r\n\r\n",
		"GET /x HTTP/1.1\r\nHost: book.example.org\r\nX-A: " + canary + strings.Repeat("a", MaxHeaderBlock) + "\r\n\r\n",
	} {
		status, body, h := raw(t, addr, req)
		check("raw "+status, 0, h, body)
	}
	e.mu.Lock()
	logs := e.logs.String()
	e.mu.Unlock()
	if logs == "" || strings.Contains(strings.ToLower(logs), strings.ToLower(canary)) {
		t.Errorf("logs %q", logs)
	}
	for _, l := range strings.Split(strings.TrimSpace(logs), "\n") {
		if k, ok := strings.CutPrefix(l, "anarchy api: rejected "); !ok || !contains(syncapi.RejectKinds, k) {
			t.Errorf("log line %q is not a fixed kind", l)
		}
	}
	// The book entry itself carries the data to core, as it must.
	if got := e.pull(); len(got) != 1 || !bytes.Contains(got[0].Bytes, []byte(canary)) {
		t.Errorf("book entry %+v", got)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// TestLengthRules: through the pre-check and the real handler, a chunked
// body gets 411 and a second Content-Length 400 (#20).
func TestLengthRules(t *testing.T) {
	e := newEnv(t)
	e.push(nil, 0)
	addr, _ := rawServer(t, e.api)
	head := "POST /api/" + anna + "/book HTTP/1.1\r\nHost: " + host + "\r\nContent-Type: application/json\r\n"
	for name, c := range map[string]struct{ req, status, body string }{
		"chunked":       {head + "Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n", "411 Length Required", `{"error":"length_required"}`},
		"second length": {head + "Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}", "400 Bad Request", `{"error":"bad_request"}`},
	} {
		status, body, h := raw(t, addr, c.req)
		if status != c.status || strings.TrimSpace(body) != c.body || hardened(h) != "" {
			t.Errorf("%s: %q %q %s", name, status, body, hardened(h))
		}
	}
}
