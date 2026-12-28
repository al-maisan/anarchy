// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	altcha "github.com/altcha-org/altcha-lib-go/v2"

	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// A bucket holds a minute's worth, refills evenly, and a request takes a
// token of every bucket it needs or of none.
func TestLimiterBuckets(t *testing.T) {
	l, err := newLimiter()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	g := []want{{&l.global, "book", 3}}
	for i := range 3 {
		if !l.allow(now, g) {
			t.Fatalf("token %d refused", i)
		}
	}
	if l.allow(now, g) {
		t.Fatal("a fourth token in the same minute")
	}
	if l.allow(now.Add(19*time.Second), g) || !l.allow(now.Add(20*time.Second), g) || l.allow(now.Add(20*time.Second), g) {
		t.Error("3 per minute: one token every 20 s")
	}
	// No partial take: an empty tenant bucket leaves the global one alone.
	l, _ = newLimiter()
	ws := []want{{&l.global, "book", 100}, {&l.tenant, "anna book", 1}}
	if !l.allow(now, ws) || l.allow(now, ws) {
		t.Fatal("tenant rate 1")
	}
	if got := l.global.m["book"].level(100, now); got != 99 {
		t.Errorf("global tokens %v, want 99: the refused request took one", got)
	}
	// The global rate holds across tenants: 100 per route in all.
	l, _ = newLimiter()
	for i := range syncapi.GlobalRate {
		if !l.allow(now, []want{{&l.global, "book", syncapi.GlobalRate}, {&l.tenant, string(rune('a'+i%20)) + " book", 10}}) {
			t.Fatalf("global token %d refused", i)
		}
	}
	if l.allow(now, []want{{&l.global, "book", syncapi.GlobalRate}, {&l.tenant, "fresh book", 10}}) {
		t.Error("101st book in a minute, from a fresh tenant")
	}
	if !l.allow(now, []want{{&l.global, "confirm", syncapi.GlobalRate}, {&l.tenant, "fresh confirm", 10}}) {
		t.Error("the book rate stopped confirm")
	}
}

// A full table drops only buckets that are full again; while every bucket
// is in use, a new key is refused (fail closed).
func TestLimiterTableFull(t *testing.T) {
	l, _ := newLimiter()
	l.ip.max = 2
	now := time.Now()
	for _, k := range []string{"a", "b"} {
		if !l.allow(now, []want{{&l.ip, k, 10}}) {
			t.Fatal(k)
		}
	}
	if l.allow(now, []want{{&l.ip, "c", 10}}) {
		t.Fatal("a third key in a full table")
	}
	if !l.allow(now, []want{{&l.ip, "a", 10}}) {
		t.Fatal("a known key refused in a full table")
	}
	later := now.Add(6 * time.Second) // b is full again (one token back), a not
	if !l.allow(later, []want{{&l.ip, "c", 10}}) || l.ip.m["a"] == nil || l.ip.m["b"] != nil || len(l.ip.m) != 2 {
		t.Errorf("prune: %v", l.ip.m)
	}
	// The keys of the request itself are never dropped while it runs.
	l, _ = newLimiter()
	l.ip.max = 2
	l.allow(now, []want{{&l.ip, "a", 10}})
	l.allow(now, []want{{&l.ip, "b", 10}})
	later = now.Add(time.Minute) // both full again
	if !l.allow(later, []want{{&l.ip, "a", 10}, {&l.ip, "c", 10}}) {
		t.Fatal("refused")
	}
	if l.ip.m["a"] == nil || l.ip.m["c"] == nil || l.ip.m["b"] != nil || l.ip.m["a"].level(10, later) != 9 {
		t.Errorf("a's token got lost: %v", l.ip.m)
	}
}

// A table never grows past its size, also when a request's own idle
// bucket could be dropped and made again.
func TestLimiterTableBound(t *testing.T) {
	l, _ := newLimiter()
	l.ip.max = 2
	now := time.Now()
	l.allow(now.Add(-time.Minute), []want{{&l.ip, "a", 10}}) // full again by now
	l.allow(now, []want{{&l.ip, "b", 10}})                   // in use
	if l.allow(now, []want{{&l.ip, "a", 10}, {&l.ip, "c", 10}}) || len(l.ip.m) > l.ip.max {
		t.Errorf("table of %d holds %d buckets", l.ip.max, len(l.ip.m))
	}
}

func ipReq(vs ...string) *http.Request {
	r, _ := http.NewRequest("POST", "/", nil)
	for _, v := range vs {
		r.Header.Add("X-Real-IP", v)
	}
	return r
}

// Client keys (design 3.15): one per IPv4 address, for IPv6 the /64 and
// the /48; an IPv4-mapped address is its IPv4 address; anything but one
// plain address literal is refused. Keys are salted per start.
func TestClientKeys(t *testing.T) {
	l, _ := newLimiter()
	keys := func(v string) []want {
		ws, ok := l.clientKeys(ipReq(v), "X-Real-IP")
		if !ok {
			t.Fatalf("%s refused", v)
		}
		return ws
	}
	v4 := keys("192.0.2.1")
	if len(v4) != 1 || v4[0].rate != ipRate || len(v4[0].key) != ipHashSize || strings.Contains(v4[0].key, "192.0.2.1") {
		t.Fatalf("v4 %+v", v4)
	}
	if keys("::ffff:192.0.2.1")[0].key != v4[0].key || keys("192.0.2.2")[0].key == v4[0].key {
		t.Error("v4 keys")
	}
	a, b, c := keys("2001:db8:1:1::1"), keys("2001:db8:1:1:ffff::2"), keys("2001:db8:1:2::1")
	if len(a) != 2 || a[0].rate != ipRate || a[1].rate != netRate {
		t.Fatalf("v6 %+v", a)
	}
	if a[0].key != b[0].key || a[1].key != b[1].key || a[0].key == c[0].key || a[1].key != c[1].key || keys("2001:db8:2:1::1")[1].key == a[1].key {
		t.Error("v6 keys: same /64 and same /48 must match, others not")
	}
	if a[0].key == a[1].key {
		t.Error("the /64 and /48 keys share a bucket")
	}
	l2, _ := newLimiter()
	if ws, _ := l2.clientKeys(ipReq("192.0.2.1"), "X-Real-IP"); ws[0].key == v4[0].key {
		t.Error("the salt is not new per start")
	}
	for _, r := range []*http.Request{ipReq(), ipReq("192.0.2.1", "192.0.2.2"), ipReq("192.0.2.1:80"), ipReq(" 192.0.2.1"),
		ipReq("fe80::1%eth0"), ipReq("192.0.2.1, 192.0.2.2"), ipReq(""), ipReq("[2001:db8::1]"), ipReq("192.0.2.0/24")} {
		if _, ok := l.clientKeys(r, "X-Real-IP"); ok {
			t.Errorf("%q accepted", r.Header.Values("X-Real-IP"))
		}
	}
}

func (e *env) postH(tenant, route string, body []byte, hdr map[string]string) (int, http.Header, string) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.pub.URL+"/api/"+tenant+"/"+route, bytes.NewReader(body))
	req.Host = host
	req.Header.Set("Content-Type", ct)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	return resp.StatusCode, resp.Header, b.String()
}

// The tenant's rates (design 3.4, 3.18) cost a solved challenge per token:
// junk (here a used solution) takes none, so it cannot stop the page.
// Past the book rate a valid solution gets 429 with Retry-After and is
// spent (a retry costs no derivation); the other page books on, the
// page's other routes too, and a token comes back per 6 s.
func TestTenantRate(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	used := e.solve(anna, "book")
	if code, _, body := e.postH(anna, "book", bookBody(slot, used), nil); code != 202 {
		t.Fatalf("first: %d %s", code, body)
	}
	for i := range 3 * syncapi.GlobalRate { // past the tenant's and the global rate
		if code, _, _ := e.postH(anna, "book", bookBody(slot, used), nil); code != 400 {
			t.Fatalf("junk %d: %d", i+1, code)
		}
	}
	for i := 1; i < 10; i++ {
		if code, _, body := e.postH(anna, "book", bookBody(slot, e.solve(anna, "book")), nil); code != 202 {
			t.Fatalf("valid %d after the junk: %d %s", i+1, code, body)
		}
	}
	fresh := e.solve(anna, "book")
	code, h, body := e.postH(anna, "book", bookBody(slot, fresh), nil)
	if code != 429 || h.Get("Retry-After") != "60" || strings.TrimSpace(body) != `{"error":"rate_limited"}` {
		t.Fatalf("11th: %d %q %s", code, h.Get("Retry-After"), body)
	}
	if n := e.store.Rejections()["rate"]; n != 1 {
		t.Errorf("rate rejections %d", n)
	}
	e.api.pow.mu.Lock()
	kept := e.api.pow.perTen[anna]
	e.api.pow.mu.Unlock()
	if kept != 10 {
		t.Errorf("replay cache holds %d of anna's, want 10: the refused one takes no place", kept)
	}
	n := 0
	real := e.api.pow.derive
	e.api.pow.derive = func(p altcha.ChallengeParameters, salt, password []byte) ([]byte, error) {
		n++
		return real(p, salt, password)
	}
	e.now = e.now.Add(6 * time.Second)
	if code, _, _ := e.postH(anna, "book", bookBody(slot, fresh), nil); code != 400 || n != 0 {
		t.Errorf("the solution refused at 429, again: %d, %d derivations", code, n)
	}
	e.api.pow.derive = real
	if code, _, body := e.postH(bob, "book", bookBody(slot, e.solve(bob, "book")), nil); code != 202 {
		t.Errorf("bob while anna is limited: %d %s", code, body)
	}
	b, _ := json.Marshal(map[string]string{"token": token(t), "altcha": e.solve(anna, "confirm")})
	if code, _, _ := e.postH(anna, "confirm", b, nil); code != 202 {
		t.Errorf("anna's confirm while her book rate is used up: %d", code)
	}
	if code, _, body := e.postH(anna, "book", bookBody(slot, e.solve(anna, "book")), nil); code != 202 {
		t.Errorf("after 6 s: %d %s", code, body)
	}
	if code, _, _ := e.postH(anna, "book", bookBody(slot, e.solve(anna, "book")), nil); code != 429 {
		t.Errorf("a second token after 6 s: %d", code)
	}
}

// Flooding one page until 503 (its backlog full) leaves the other page's
// bookings alone (design 3.16, 3.18).
func TestFloodOnePage(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	for i := 0; ; i++ {
		e.refill() // past the rate: here the backlog is tested
		code, _, body := e.postH(anna, "book", bookBody(slot, e.solve(anna, "book")), nil)
		if code == 503 {
			if i != syncapi.BacklogPerTenant {
				t.Fatalf("503 after %d bookings", i)
			}
			break
		}
		if code != 202 || i > syncapi.BacklogPerTenant {
			t.Fatalf("booking %d: %d %s", i, code, body)
		}
	}
	if code, _, body := e.postH(bob, "book", bookBody(slot, e.solve(bob, "book")), nil); code != 202 {
		t.Errorf("bob while anna is full: %d %s", code, body)
	}
	b, _ := json.Marshal(map[string]string{"token": token(t), "altcha": e.solve(anna, "confirm")})
	if code, _, _ := e.postH(anna, "confirm", b, nil); code != 202 {
		t.Errorf("anna's confirm with her book backlog full: %d", code)
	}
}

// With trusted_proxy (design 3.1, 3.15) the client address comes from the
// header: one per request, else 400; one address has 10 POSTs per minute
// over all routes and pages, another address has its own.
func TestPerIPRate(t *testing.T) {
	e := newEnv(t)
	e.limits = json.RawMessage(`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":true,"client_ip_header":"X-Real-IP"}`)
	e.push(nil, time.Minute)
	used := e.solve(anna, "book")
	e.postH(anna, "book", bookBody(slot, used), map[string]string{"X-Real-IP": "198.51.100.9"})
	if code, _, body := e.postH(anna, "book", bookBody(slot, used), nil); code != 400 || !strings.Contains(body, "bad_request") || e.store.Rejections()["header"] != 1 {
		t.Errorf("no client address: %d %s %v", code, body, e.store.Rejections())
	}
	ip := map[string]string{"X-Real-IP": "192.0.2.1"}
	for i := range ipRate {
		tenant := anna
		if i%2 == 1 {
			tenant = bob
		}
		if code, _, _ := e.postH(tenant, "book", bookBody(slot, used), ip); code == 429 {
			t.Fatalf("post %d from one address: 429", i+1)
		}
	}
	if code, _, _ := e.postH(bob, "book", bookBody(slot, used), ip); code != 429 {
		t.Errorf("11th post from one address (bob's own rate not used up): %d", code)
	}
	cb, _ := json.Marshal(map[string]string{"token": token(t), "altcha": used})
	if code, _, _ := e.postH(anna, "confirm", cb, ip); code != 429 {
		t.Errorf("a link post from that address: %d", code)
	}
	if code, _, _ := e.postH(bob, "book", bookBody(slot, used), map[string]string{"X-Real-IP": "::ffff:192.0.2.1"}); code != 429 {
		t.Errorf("the same address, IPv4-mapped: %d", code)
	}
	if code, _, _ := e.postH(bob, "book", bookBody(slot, used), map[string]string{"X-Real-IP": "192.0.2.2"}); code == 429 {
		t.Error("another address: 429")
	}
}

// A name not in the tenant set is counted as kind name and logged without
// the name (design 3.15); the limits are never served (design 3.12).
func TestUnknownNameAndLimitsHidden(t *testing.T) {
	e := newEnv(t)
	e.limits = json.RawMessage(`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":true,"client_ip_header":"X-Real-IP"}`)
	e.push(nil, time.Minute)
	if code, _ := e.do("GET", "/api/nobody-x1y2z3/slots", "", nil); code != 404 {
		t.Errorf("unknown name: %d", code)
	}
	if n := e.store.Rejections()["name"]; n != 1 || strings.Contains(e.logs.String(), "nobody") || !strings.Contains(e.logs.String(), "rejected name\n") {
		t.Errorf("name rejections %d, log %q", n, e.logs.String())
	}
	for _, path := range []string{"/config", "/slots", "/challenge/book"} {
		_, body := e.do("GET", "/api/"+anna+path, "", nil)
		for _, s := range []string{"rates", "trusted_proxy", "X-Real-IP", "client_ip"} {
			if strings.Contains(body, s) {
				t.Errorf("%s serves %q: %s", path, s, body)
			}
		}
	}
}

// A tenant that left the tenant set takes its per-tenant data with it once
// another tenant gets new data, so the maps stay bounded by the tenants.
func TestGoneTenantPruned(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	e.do("GET", "/api/"+bob+"/challenge/book", "", nil)
	e.do("GET", "/api/"+bob+"/slots", "", nil)
	b, _ := json.Marshal(map[string]string{"token": token(t), "altcha": e.solve(bob, "confirm")})
	e.postH(bob, "confirm", b, nil)
	held := func() bool {
		e.api.mu.Lock()
		defer e.api.mu.Unlock()
		for k := range e.api.views {
			if k.Name == bob {
				return true
			}
		}
		return e.api.repeats[bob] != nil || e.api.rate[bob] != nil
	}
	if !held() {
		t.Fatal("bob has no per-tenant data to prune")
	}
	now := time.Now().UnixMilli()
	if _, err := e.core.PushSummary(t.Context(), &syncapi.Public{Kind: "summary", CoreTime: now, Host: host,
		Tenants: []syncapi.TenantState{{Name: anna, Paused: []string{}, GeneratedAt: now}}}); err != nil {
		t.Fatal(err)
	}
	if !held() {
		t.Fatal("pruned before any tenant got new data: the test would prove nothing")
	}
	_, pub, _ := e.store.Tenant(anna)
	if err := e.core.Push(t.Context(), &syncapi.Public{Kind: "tenant", Name: anna, Data: pub.Data, Limits: testLimits}); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do("GET", "/api/"+anna+"/slots", "", nil); code != 200 { // parses anna's new data
		t.Fatalf("anna's slots: %d", code)
	}
	if held() {
		t.Error("bob's data is still held")
	}
}

// Every link route has its own tenant rate, taken after a valid proof
// like book's: junk takes none, rate valid posts get 202, the next 429.
func TestLinkRates(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	other := e.solve(anna, "book") // refused by the proof on a link route
	for route, n := range map[string]int{"confirm": 10, "cancel": 5, "reschedule": 5, "nomail": 5} {
		e.api.mu.Lock()
		e.api.rate[anna] = nil // easy challenges only: 30 in a minute would make them hard (slow on a busy runner)
		e.api.mu.Unlock()
		body := func(altcha string) []byte {
			m := map[string]string{"token": token(t), "altcha": altcha}
			switch route {
			case "reschedule":
				m["slot"] = slot
			case "nomail":
				nm, _ := keys.NewNoMail(make([]byte, 32))
				m["token"] = nm.Token("g@example.org")
			}
			b, _ := json.Marshal(m)
			return b
		}
		for i := range 2 * n {
			if code, _, _ := e.postH(anna, route, body(other), nil); code != 400 {
				t.Fatalf("%s junk %d: %d", route, i+1, code)
			}
		}
		for i := range n {
			if code, _, b := e.postH(anna, route, body(e.solve(anna, route)), nil); code != 202 {
				t.Fatalf("%s %d: %d %s", route, i+1, code, b)
			}
		}
		if code, _, _ := e.postH(anna, route, body(e.solve(anna, route)), nil); code != 429 {
			t.Errorf("%s past its rate of %d: %d", route, n, code)
		}
	}
}
