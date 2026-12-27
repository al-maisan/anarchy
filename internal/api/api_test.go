// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	altcha "github.com/altcha-org/altcha-lib-go/v2"

	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

const (
	anna = "anna-k7q2x9"
	bob  = "bob-a1b2c3"
	uuid = "0f8fad5b-d9cb-469f-a165-70867728950e"
	slot = "2026-12-21T09:00Z/30"
	host = "book.example.org"
)

var syncKey = bytes.Repeat([]byte{7}, 32)

// testLimits are the default rates of design 3.20, no trusted_proxy.
var testLimits = json.RawMessage(`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`)

type env struct {
	t    *testing.T
	api  *Server
	core *syncapi.Client
	pub  *httptest.Server
	now  time.Time

	mu    sync.Mutex
	store *syncapi.Store
	logs  strings.Builder // what anarchy api would log for rejections

	limits json.RawMessage // pushed for both tenants; testLimits when nil
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store := syncapi.NewStore()
	sh, _ := syncapi.NewServer(syncKey, store, buildinfo.Info{})
	ss := httptest.NewServer(sh)
	t.Cleanup(ss.Close)
	c, err := syncapi.NewClient(strings.TrimPrefix(ss.URL, "http://"), syncKey, syncapi.NewCounter(filepath.Join(t.TempDir(), "c")))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, core: c, now: time.Now(), store: store}
	a, err := NewServer(store, func(kind string) { // as cmd/anarchy does
		store.Reject(kind)
		e.mu.Lock()
		e.logs.WriteString("anarchy api: rejected " + kind + "\n")
		e.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	e.api = a
	a.now = func() time.Time { return e.now }
	e.pub = httptest.NewServer(a)
	t.Cleanup(e.pub.Close)
	return e
}

// push sends core's summary (both tenants, given pauses for anna) and
// anna's data, then pulls once (core is collecting).
func (e *env) push(paused []string, generatedAgo time.Duration) {
	e.t.Helper()
	ctx := context.Background()
	coreNow := time.Now().UnixMilli()
	gen := coreNow - generatedAgo.Milliseconds()
	if err := e.core.Push(ctx, &syncapi.Public{Kind: "summary", CoreTime: coreNow, Host: "book.example.org", Tenants: []syncapi.TenantState{
		{Name: anna, Paused: paused, GeneratedAt: gen}, {Name: bob, GeneratedAt: gen}}}); err != nil {
		e.t.Fatal(err)
	}
	start, _ := time.Parse("2006-01-02T15:04Z", "2026-12-21T09:00Z")
	enc := slotenc.Encode([]time.Time{start, start.Add(30 * time.Minute)}, 30*time.Minute)
	data, _ := json.Marshal(map[string]any{"slots": enc, "config": map[string]string{"title": "Anna"}})
	limits := e.limits
	if limits == nil {
		limits = testLimits
	}
	for _, n := range []string{anna, bob} {
		if err := e.core.Push(ctx, &syncapi.Public{Kind: "tenant", Name: n, Data: data, Limits: limits, KnownIDs: []string{uuid}}); err != nil {
			e.t.Fatal(err)
		}
	}
	e.pull()
}

// refill empties the rate tables, for tests of the caps behind the rates.
func (e *env) refill() {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	for _, t := range []*table{&e.api.rates.tenant, &e.api.rates.global, &e.api.rates.ip} {
		clear(t.m)
	}
}

func (e *env) pull() []syncapi.Pulled {
	e.t.Helper()
	got, err := e.core.Inbox(context.Background(), 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var hs []string
	for _, p := range got {
		hs = append(hs, p.Hash)
	}
	if len(hs) > 0 {
		e.core.Ack(context.Background(), hs)
	}
	return got
}

func (e *env) do(method, path, ctype string, body []byte) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.pub.URL+path, bytes.NewReader(body))
	req.Host = host // as the proxy passes it
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

// solve fetches a challenge for tenant and route and returns a payload.
func (e *env) solve(tenant, route string) string {
	e.t.Helper()
	code, body := e.do("GET", "/api/"+tenant+"/challenge/"+route, "", nil)
	if code != 200 {
		e.t.Fatalf("challenge: %d %s", code, body)
	}
	var c altcha.Challenge
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		e.t.Fatal(err)
	}
	// One worker per CPU, each on its own counters (start i, step n); the
	// first solution stops the others. The server checks it like any other.
	n := runtime.GOMAXPROCS(0)
	stop, res := make(chan struct{}), make(chan *altcha.Solution, n)
	for i := range n {
		go func() {
			s, err := altcha.SolveChallenge(altcha.SolveChallengeOptions{Challenge: c, DeriveKey: altcha.DeriveKeyPBKDF2(), CounterStart: i, CounterStep: n, StopChan: stop})
			if err != nil {
				s = nil
			}
			res <- s
		}()
	}
	var sol *altcha.Solution
	for range n {
		if s := <-res; s != nil && sol == nil {
			sol = s
			close(stop)
		}
	}
	if sol == nil {
		e.t.Fatal("solve: no solution")
	}
	b, _ := json.Marshal(altcha.Payload{Challenge: c, Solution: *sol})
	return base64.StdEncoding.EncodeToString(b)
}

func bookBody(slot, payload string) []byte {
	b, _ := json.Marshal(map[string]string{"id": uuid, "slot": slot, "name": "Guest", "email": "g@example.org", "note": "", "altcha": payload})
	return b
}

const ct = "application/json"

func TestBeforeFirstPushAndNames(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/api/" + anna + "/slots", "/api/zzz-nobody/slots", "/api/" + anna + "/config"} {
		if code, _ := e.do("GET", p, "", nil); code != 503 {
			t.Errorf("before the first push %s: %d", p, code)
		}
	}
	e.push(nil, time.Minute)
	for p, want := range map[string]int{
		"/api/zzz-nobody/slots":         404,
		"/api/" + anna + "/slots":       200,
		"/api/" + anna + "/config":      200,
		"/api/" + anna + "/unknown":     404,
		"/api/Anna/slots":               404,
		"/api/" + anna + "/slots?x=1":   400,
		"/api/" + anna + "/%73lots":     400,
		"/api/" + anna + "/challenge/x": 404,
	} {
		if code, body := e.do("GET", p, "", nil); code != want {
			t.Errorf("%s: %d %s, want %d", p, code, body, want)
		}
	}
	if code, _ := e.do("POST", "/api/"+anna+"/slots", ct, []byte("{}")); code != 405 {
		t.Errorf("POST slots: %d", code)
	}
	if code, _ := e.do("GET", "/api/"+anna+"/book", "", nil); code != 405 {
		t.Errorf("GET book: %d", code)
	}
}

func TestSlotsStaleAndPaused(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	code, body := e.do("GET", "/api/"+anna+"/slots", "", nil)
	if code != 200 || !strings.Contains(body, `"new_bookings":true`) || !strings.Contains(body, `"runs":[[0,2]]`) {
		t.Fatalf("slots: %d %s", code, body)
	}
	e.push(nil, 16*time.Minute)
	if code, _ := e.do("GET", "/api/"+anna+"/slots", "", nil); code != 503 {
		t.Errorf("stale slots: %d", code)
	}
	e.push(nil, time.Minute)
	e.now = time.Now().Add(16 * time.Minute) // no push for 16 min: stale by core's clock
	if code, _ := e.do("GET", "/api/"+anna+"/slots", "", nil); code != 503 {
		t.Errorf("stale after time passed: %d", code)
	}
	e.now = time.Now()
	e.push([]string{"manual"}, time.Minute)
	if code, body := e.do("GET", "/api/"+anna+"/slots", "", nil); code != 200 || !strings.Contains(body, `"new_bookings":false`) {
		t.Errorf("paused manual: %d %s", code, body)
	}
	e.push([]string{"clock"}, time.Minute)
	if code, _ := e.do("GET", "/api/"+anna+"/slots", "", nil); code != 503 {
		t.Errorf("paused clock: %d", code)
	}
}

func TestChallenge(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	p := e.solve(anna, "book")
	if code, _ := e.do("POST", "/api/"+bob+"/book", ct, bookBody(slot, p)); code != 400 {
		t.Errorf("challenge of another tenant: %d", code)
	}
	l, _ := json.Marshal(map[string]string{"token": token(t), "altcha": p})
	if code, _ := e.do("POST", "/api/"+anna+"/confirm", ct, l); code != 400 {
		t.Errorf("challenge of another route: %d", code)
	}
	if code, body := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, p)); code != 202 {
		t.Fatalf("good booking: %d %s", code, body)
	}
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, p)); code != 400 {
		t.Errorf("used challenge: %d", code)
	}
	old := e.solve(anna, "book")
	e.api.pow.now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, old)); code != 400 {
		t.Errorf("expired challenge: %d", code)
	}
	e.api.pow.now = time.Now
	full := e.solve(anna, "book")
	e.api.pow.mu.Lock()
	e.api.pow.perTen[anna] = replayPerTen
	e.api.pow.mu.Unlock()
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, full)); code != 503 {
		t.Errorf("full replay cache: %d", code)
	}
	for name, bad := range map[string]string{"garbage": "eA==", "not base64": "!!", "empty json": base64.StdEncoding.EncodeToString([]byte("{}"))} {
		if code, _ := e.do("POST", "/api/"+bob+"/book", ct, bookBody(slot, bad)); code != 400 {
			t.Errorf("%s payload: %d", name, code)
		}
	}
	// A restart (a new key) voids old challenges.
	other, _ := newPoW(time.Now)
	if _, err := other.verify(e.solve(anna, "book"), anna, "book"); err == nil {
		t.Error("a challenge of another process verified")
	}
}

// Each challenge costs at most one key derivation: a replay, a second try
// after a wrong solution and a forged signature derive nothing more.
func TestOneDerivationPerChallenge(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	n := 0
	real := altcha.DeriveKeyPBKDF2()
	e.api.pow.derive = func(p altcha.ChallengeParameters, salt, password []byte) ([]byte, error) {
		n++
		return real(p, salt, password)
	}
	good := e.solve(anna, "book")
	raw, _ := base64.StdEncoding.DecodeString(good)
	var pl altcha.Payload
	json.Unmarshal(raw, &pl)
	wrong := pl
	wrong.Solution.Counter++
	wb, _ := json.Marshal(wrong)
	forged := pl
	forged.Challenge.Signature = strings.Repeat("0", len(pl.Challenge.Signature))
	fb, _ := json.Marshal(forged)
	enc := base64.StdEncoding.EncodeToString

	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, enc(fb))); code != 400 {
		t.Errorf("forged signature: %d", code)
	}
	if n != 0 {
		t.Errorf("a forged signature cost %d derivations", n)
	}
	e.api.pow.mu.Lock()
	if left := e.api.pow.perTen[anna]; left != 0 {
		t.Errorf("a forged signature kept %d replay-cache slots", left)
	}
	if len(e.api.pow.failed) != 0 {
		t.Error("a forged signature was remembered")
	}
	e.api.pow.mu.Unlock()
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, enc(wb))); code != 400 {
		t.Errorf("wrong solution: %d", code)
	}
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, good)); code != 400 {
		t.Errorf("the right solution after a wrong try on the same challenge: %d", code)
	}
	for i := 0; i < 3; i++ {
		e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, enc(wb)))
	}
	if n != 1 {
		t.Errorf("one challenge cost %d derivations, want 1", n)
	}
	e.api.pow.mu.Lock()
	if len(e.api.pow.failed) != 1 || e.api.pow.perTen[anna] != 0 {
		t.Errorf("after a wrong solution: %d failed, %d replay slots", len(e.api.pow.failed), e.api.pow.perTen[anna])
	}
	e.api.pow.sweep(e.api.pow.elapsed() + challengeTTL + time.Second)
	if len(e.api.pow.failed) != 0 {
		t.Error("an expired failed challenge is kept")
	}
	e.api.pow.mu.Unlock()
	// A forged signature did not use up the real challenge of another payload.
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 202 {
		t.Errorf("a fresh challenge: %d", code)
	}
}

func token(t *testing.T) string {
	k, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, anna)
	tok, err := keys.Token(k, uuid, keys.Confirm, 0)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestBookAndBackPressure(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody("2026-12-21T10:00Z/30", e.solve(anna, "book"))); code != 400 {
		t.Errorf("slot not offered: %d", code)
	}
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 202 {
		t.Fatalf("booking: %d", code)
	}
	got := e.pull()
	if len(got) != 1 {
		t.Fatalf("%d entries", len(got))
	}
	en, err := syncapi.ParseEntry(got[0].Bytes)
	if err != nil || en.Type != "book" || en.Tenant != anna || en.Slot != slot || en.Name != "Guest" {
		t.Errorf("entry: %+v %v", en, err)
	}
	e.now = time.Now().Add(121 * time.Second) // core has not pulled for 121 s
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 503 {
		t.Errorf("back-pressure: %d", code)
	}
	e.now = time.Now()
	e.push([]string{"manual"}, time.Minute)
	if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 503 {
		t.Errorf("booking while paused: %d", code)
	}
	for name, c := range map[string]struct {
		ctype string
		body  []byte
		want  int
	}{
		"wrong type": {"text/plain", []byte("{}"), 415},
		"charset":    {"application/json; charset=latin1", []byte("{}"), 415},
		"too large":  {ct, bytes.Repeat([]byte(" "), 16<<10+1), 413},
		"bad json":   {ct, []byte(`{"id":1}`), 400},
	} {
		if code, _ := e.do("POST", "/api/"+bob+"/book", c.ctype, c.body); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	// Chunked bodies need a Content-Length.
	req, _ := http.NewRequest("POST", e.pub.URL+"/api/"+bob+"/book", strings.NewReader("{}"))
	req.Header.Set("Content-Type", ct)
	req.Host = host
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 411 {
		t.Errorf("chunked: %v %v", err, resp)
	}
}

func TestLinks(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	link := func(route, tok, s string) (int, string) {
		m := map[string]string{"token": tok, "altcha": e.solve(anna, route)}
		if s != "" {
			m["slot"] = s
		}
		b, _ := json.Marshal(m)
		return e.do("POST", "/api/"+anna+"/"+route, ct, b)
	}
	tok := token(t)
	if code, _ := link("confirm", tok, ""); code != 202 {
		t.Fatalf("confirm: %d", code)
	}
	if code, _ := link("confirm", tok, ""); code != 202 {
		t.Errorf("repeat: %d", code)
	}
	if got := e.pull(); len(got) != 1 {
		t.Errorf("known ID and a repeat: %d entries, want 1", len(got))
	}
	k, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, anna)
	unknown, _ := keys.Token(k, "1f8fad5b-d9cb-469f-a165-70867728950e", keys.Cancel, 0)
	if code, _ := link("cancel", unknown, ""); code != 202 {
		t.Errorf("unknown ID: %d", code)
	}
	if got := e.pull(); len(got) != 0 {
		t.Errorf("unknown ID queued: %d", len(got))
	}
	if code, _ := link("reschedule", tok, "2026-12-21T10:00Z/30"); code != 400 {
		t.Errorf("reschedule to a slot not offered: %d", code)
	}
	// A full repeat filter answers 503 for that page only, never a silent 202.
	e.api.mu.Lock()
	full := map[string]time.Time{}
	for i := 0; i < repeatMax; i++ {
		full[strings.Repeat("x", i+1)] = e.now
	}
	e.api.repeats[anna] = full
	e.api.mu.Unlock()
	if code, _ := link("cancel", tok, ""); code != 503 {
		t.Errorf("full repeat filter: %d, want 503", code)
	}
	e.api.mu.Lock()
	delete(e.api.repeats, anna)
	e.api.mu.Unlock()
	nm, _ := keys.NewNoMail(make([]byte, 32))
	if code, _ := link("nomail", nm.Token("g@example.org"), ""); code != 202 {
		t.Errorf("nomail: %d", code)
	}
	if got := e.pull(); len(got) != 1 {
		t.Errorf("nomail: %d entries", len(got))
	}
}

func TestRestart(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	r := newEnv(t) // a fresh api: no state until core pushes again
	if code, _ := r.do("GET", "/api/"+anna+"/slots", "", nil); code != 503 {
		t.Errorf("after a restart: %d", code)
	}
	r.push(nil, time.Minute)
	if code, _ := r.do("GET", "/api/"+anna+"/slots", "", nil); code != 200 {
		t.Errorf("after the next push: %d", code)
	}
}

// The api's code path holds no CalDAV, SMTP or config code (design 2).
func TestNoCoreCode(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skip("go list not available:", err)
	}
	for _, bad := range []string{"internal/caldav", "internal/slots\n", "internal/config", "net/smtp", "BurntSushi"} {
		if strings.Contains(string(out)+"\n", bad) {
			t.Errorf("api depends on %s", strings.TrimSpace(bad))
		}
	}
}

// Issue #72: wrong solutions on challenges of ours take no place in the
// replay cache, so replayPerTen junk posts cannot block a page.
func TestWrongSolutionsKeepNoSlot(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	for i := 0; i < replayPerTen; i++ {
		code, body := e.do("GET", "/api/"+anna+"/challenge/book", "", nil)
		if code != 200 {
			t.Fatalf("challenge %d: %d", i, code)
		}
		var c altcha.Challenge
		json.Unmarshal([]byte(body), &c)
		b, _ := json.Marshal(altcha.Payload{Challenge: c, Solution: altcha.Solution{Counter: 1, DerivedKey: strings.Repeat("00", 32)}})
		e.refill() // more than the rate: the proof's cache is tested here
		if code, _ := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, base64.StdEncoding.EncodeToString(b))); code != 400 {
			t.Fatalf("junk %d: %d", i, code)
		}
	}
	e.api.pow.mu.Lock()
	kept := e.api.pow.perTen[anna]
	e.api.pow.mu.Unlock()
	if kept != 0 {
		t.Errorf("after junk: %d replay slots kept", kept)
	}
	e.now = e.now.Add(61 * time.Second) // past the challenge rate window, so the next ones are easy again
	if code, body := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 202 {
		t.Errorf("good booking after junk: %d %s", code, body)
	}
	l, _ := json.Marshal(map[string]string{"token": token(t), "altcha": e.solve(anna, "cancel")})
	if code, body := e.do("POST", "/api/"+anna+"/cancel", ct, l); code != 202 {
		t.Errorf("good cancel after junk: %d %s", code, body)
	}
}

// The hard prefix starts before easy challenges alone could fill the
// tenant's replay cache within a challenge's life.
func TestHardBeforeCacheFull(t *testing.T) {
	if easy := hardRate * int(challengeTTL/time.Minute); easy > replayPerTen/2 {
		t.Errorf("%d easy challenges per %v, cache %d", easy, challengeTTL, replayPerTen)
	}
}

// Issue #73: a link request that is not held (full backlog → 503) is not
// recorded as seen: the retry after core pulled gets 202 and is queued.
func TestRetryAfterFullBacklog(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	nm, _ := keys.NewNoMail(make([]byte, 32))
	for i := 0; i < syncapi.BacklogPerTenant; i++ {
		if err := e.api.store.Add(&syncapi.Entry{Type: syncapi.TypeNoMail, Tenant: anna, Nonce: strings.Repeat("A", 21) + string(rune('A'+i)), Token: nm.Token(fmt.Sprintf("g%d@example.org", i))}); err != nil {
			t.Fatal(err)
		}
	}
	confirm := func() int {
		b, _ := json.Marshal(map[string]string{"token": token(t), "altcha": e.solve(anna, "confirm")})
		code, _ := e.do("POST", "/api/"+anna+"/confirm", ct, b)
		return code
	}
	if code := confirm(); code != 503 {
		t.Fatalf("full backlog: %d, want 503", code)
	}
	if got := e.pull(); len(got) != syncapi.BacklogPerTenant {
		t.Fatalf("pulled %d", len(got))
	}
	if code := confirm(); code != 202 {
		t.Fatalf("retry: %d", code)
	}
	got := e.pull()
	if len(got) != 1 {
		t.Fatalf("retry not queued: %d entries", len(got))
	}
	if en, err := syncapi.ParseEntry(got[0].Bytes); err != nil || en.Type != syncapi.TypeConfirm || en.Token != token(t) {
		t.Errorf("queued %+v %v", en, err)
	}
	// Once held, a repeat is dropped as before.
	if code := confirm(); code != 202 || len(e.pull()) != 0 {
		t.Errorf("repeat after it was held: %d", code)
	}
}

// Issue #74: made-up nomail tokens fill only the link backlog; bookings on
// that page still get 202.
func TestNoMailJunkKeepsBooking(t *testing.T) {
	e := newEnv(t)
	e.push(nil, time.Minute)
	nm, _ := keys.NewNoMail(make([]byte, 32))
	for i := 0; i < syncapi.BacklogPerTenant; i++ {
		e.now = e.now.Add(4 * time.Second) // under the hard-proof rate, within the 120 s since the pull
		b, _ := json.Marshal(map[string]string{"token": nm.Token(fmt.Sprintf("junk%d@example.org", i)), "altcha": e.solve(anna, "nomail")})
		e.refill() // more than the rate: the backlog is tested here
		if code, body := e.do("POST", "/api/"+anna+"/nomail", ct, b); code != 202 {
			t.Fatalf("junk %d: %d %s", i, code, body)
		}
	}
	b, _ := json.Marshal(map[string]string{"token": nm.Token("one-more@example.org"), "altcha": e.solve(anna, "nomail")})
	if code, _ := e.do("POST", "/api/"+anna+"/nomail", ct, b); code != 503 {
		t.Errorf("link backlog full: %d, want 503", code)
	}
	if code, body := e.do("POST", "/api/"+anna+"/book", ct, bookBody(slot, e.solve(anna, "book"))); code != 202 {
		t.Errorf("booking after junk: %d %s", code, body)
	}
}

// Slots and reschedule agree on every pause reason (design 3.18): the
// reasons that keep the slots on the page take a move, every other one
// (also an unknown one, and a mix) answers 503 to both and queues nothing.
func TestReschedulePaused(t *testing.T) {
	for _, c := range []struct {
		paused []string
		moves  bool
	}{
		{nil, true}, {[]string{"manual"}, true}, {[]string{"confirm_budget"}, true}, {[]string{"bookings_cap"}, true},
		{[]string{"quota"}, true}, {[]string{"mail_global_confirm"}, true}, {[]string{"manual", "quota"}, true},
		{[]string{"mail_total"}, false}, {[]string{"mail_global_total"}, false}, {[]string{"no_expand"}, false},
		{[]string{"gone_mass"}, false}, {[]string{"error"}, false}, {[]string{"config"}, false}, {[]string{"clock"}, false},
		{[]string{"new_reason"}, false}, {[]string{"manual", "mail_total"}, false},
	} {
		e := newEnv(t)
		e.push(c.paused, time.Minute)
		k, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, anna)
		tok, _ := keys.Token(k, uuid, keys.Reschedule, 0)
		b, _ := json.Marshal(map[string]string{"token": tok, "slot": "2026-12-21T09:30Z/30", "altcha": e.solve(anna, "reschedule")})
		sc, _ := e.do("GET", "/api/"+anna+"/slots", "", nil)
		rc, body := e.do("POST", "/api/"+anna+"/reschedule", ct, b)
		got := e.pull()
		if c.moves && (sc != 200 || rc != 202 || len(got) != 1) || !c.moves && (sc != 503 || rc != 503 || len(got) != 0) {
			t.Errorf("%v: slots %d, reschedule %d %s, %d queued", c.paused, sc, rc, body, len(got))
		}
	}
}
