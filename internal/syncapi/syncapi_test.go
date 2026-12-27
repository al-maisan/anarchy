// SPDX-License-Identifier: AGPL-3.0-or-later

package syncapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/keys"
)

var key = bytes.Repeat([]byte{7}, 32)

const uuid = "0f8fad5b-d9cb-469f-a165-70867728950e"

func setup(t *testing.T) (*Store, *Client, string) {
	t.Helper()
	st := NewStore()
	srv, err := NewServer(key, st, buildinfo.Info{Version: "v1", Commit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	addr := strings.TrimPrefix(ts.URL, "http://")
	c, err := NewClient(addr, key, NewCounter(filepath.Join(t.TempDir(), "counter")))
	if err != nil {
		t.Fatal(err)
	}
	return st, c, addr
}

func newEntry(tenant, name string) *Entry {
	nonce, _ := NewNonce()
	return &Entry{Type: TypeBook, Tenant: tenant, Nonce: nonce, ID: uuid, Slot: "2026-12-21T09:00Z/30", Name: name, Email: "g@example.org"}
}

func hashOf(t *testing.T, e *Entry) string {
	t.Helper()
	b, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return Hash(b)
}

func summary(names ...string) *Public {
	p := &Public{Kind: "summary", CoreTime: 1_800_000_000_000, Host: "book.example.org"}
	for _, n := range names {
		p.Tenants = append(p.Tenants, TenantState{Name: n, GeneratedAt: 1})
	}
	return p
}

// testLimits are valid tenant limits (the default rates of design 3.20).
var testLimits = json.RawMessage(`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`)

func TestRoundTrip(t *testing.T) {
	st, c, _ := setup(t)
	ctx := context.Background()
	if err := st.Add(newEntry("anna-k7q2x9", "A")); !errors.Is(err, ErrUnknownTenant) {
		t.Fatalf("add before the first summary: %v", err)
	}
	if err := c.Push(ctx, summary("anna-k7q2x9", "bob-a1b2c3")); err != nil {
		t.Fatal(err)
	}
	e1, e2, e3 := newEntry("anna-k7q2x9", "A1"), newEntry("anna-k7q2x9", "A2"), newEntry("bob-a1b2c3", "B1")
	for _, e := range []*Entry{e1, e2, e1, e3} { // e1 twice: kept once
		if err := st.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	a1, b1 := hashOf(t, e1), hashOf(t, e3)
	got, err := c.Inbox(ctx, 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("inbox: %v %d", err, len(got))
	}
	// Round-robin: one of each tenant first.
	if (got[0].Hash != a1 && got[0].Hash != b1) || got[0].Hash == got[1].Hash {
		t.Errorf("not round-robin: %v", got)
	}
	for _, p := range got {
		if p.Hash != Hash(p.Bytes) {
			t.Error("hash is not core's own")
		}
		if _, err := ParseEntry(p.Bytes); err != nil {
			t.Errorf("entry: %v", err)
		}
	}
	// A lost ack: the same entries come again.
	again, _ := c.Inbox(ctx, 10)
	if len(again) != 3 {
		t.Fatalf("after a lost ack: %d entries, want 3", len(again))
	}
	if err := c.Ack(ctx, []string{a1, a1, strings.Repeat("0", 64)}); err != nil {
		t.Fatal(err)
	}
	rest, _ := c.Inbox(ctx, 10)
	if len(rest) != 2 {
		t.Fatalf("after the ack: %d entries, want 2", len(rest))
	}
	if err := c.Ack(ctx, []string{a1}); err != nil {
		t.Fatalf("a repeated ack: %v", err)
	}
	for i := 0; i < BacklogPerTenant; i++ {
		st.Add(newEntry("bob-a1b2c3", "B"))
	}
	if err := st.Add(newEntry("bob-a1b2c3", "B")); !errors.Is(err, ErrBacklogFull) {
		t.Errorf("backlog cap: %v", err)
	}
	// Link entries have their own quota: a full book backlog does not stop
	// them, and a full link backlog does not stop bookings (issue #74).
	link := func(i int) *Entry {
		nonce, _ := NewNonce()
		return &Entry{Type: TypeNoMail, Tenant: "bob-a1b2c3", Nonce: nonce, Token: fmt.Sprintf("%043d", i)}
	}
	for i := 0; i < BacklogPerTenant; i++ {
		if err := st.Add(link(i)); err != nil {
			t.Fatalf("link %d with a full book backlog: %v", i, err)
		}
	}
	if err := st.Add(link(BacklogPerTenant)); !errors.Is(err, ErrBacklogFull) {
		t.Errorf("link backlog cap: %v", err)
	}
	// Tenant data push: atomic replace, only for a known tenant.
	td := &Public{Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{"slots":[]}`), Limits: testLimits, KnownIDs: []string{uuid}}
	if err := c.Push(ctx, td); err != nil {
		t.Fatal(err)
	}
	if _, p, ok := st.Tenant("anna-k7q2x9"); !ok || p == nil || string(p.Data) != `{"slots":[]}` {
		t.Errorf("tenant data not stored: %+v", p)
	}
	td.Name = "carl-zzzzzz"
	if err := c.Push(ctx, td); err == nil {
		t.Error("data for an unknown tenant accepted")
	}
	if v, err := c.GetVersion(ctx); err != nil || v.Commit != "abc" {
		t.Errorf("version: %+v %v", v, err)
	}
	if s, err := c.GetStatus(ctx); err != nil || s.Backlog == 0 {
		t.Errorf("status: %+v %v", s, err)
	}
	// A new summary without bob drops bob and his inbox.
	c.Push(ctx, summary("anna-k7q2x9"))
	if _, _, ok := st.Tenant("bob-a1b2c3"); ok {
		t.Error("removed tenant kept")
	}
}

// The round-robin start keeps moving across summaries: with more tenants
// than one pull takes, every tenant gets its turn.
func TestRoundRobinAcrossRuns(t *testing.T) {
	st, c, _ := setup(t)
	ctx := context.Background()
	names := []string{"ten-000", "ten-001", "ten-002", "ten-003", "ten-004", "ten-005"}
	seen := map[string]bool{}
	for run := 0; run < 6; run++ {
		if err := c.Push(ctx, summary(names...)); err != nil {
			t.Fatal(err)
		}
		for _, n := range names {
			st.Add(newEntry(n, "G"))
		}
		got, err := c.Inbox(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range got {
			e, _ := ParseEntry(p.Bytes)
			seen[e.Tenant] = true
		}
		hs := []string{}
		for _, p := range got {
			hs = append(hs, p.Hash)
		}
		c.Ack(ctx, hs)
	}
	if len(seen) != len(names) {
		t.Errorf("only %d of %d tenants were pulled: %v", len(seen), len(names), seen)
	}
}

// A non-UTF-8 name is encoded as U+FFFD before it is stored, so core's
// hash of what it receives matches the stored entry and the ack works.
func TestAddInvalidUTF8(t *testing.T) {
	st, c, _ := setup(t)
	ctx := context.Background()
	c.Push(ctx, summary("anna-k7q2x9"))
	if err := st.Add(newEntry("anna-k7q2x9", "a\xffb")); err != nil {
		t.Fatal(err)
	}
	got, _ := c.Inbox(ctx, 1)
	if len(got) != 1 {
		t.Fatal("entry not pulled")
	}
	c.Ack(ctx, []string{got[0].Hash})
	if again, _ := c.Inbox(ctx, 1); len(again) != 0 {
		t.Error("the ack did not match the stored entry")
	}
}

// call sends a hand-made sync call.
func call(t *testing.T, addr, method, uri string, body []byte, k []byte, counter, ms uint64) int {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+addr+uri, bytes.NewReader(body))
	req.Header.Set(HeaderCounter, strconv.FormatUint(counter, 10))
	req.Header.Set(HeaderTime, strconv.FormatUint(ms, 10))
	req.Header.Set(HeaderMAC, Sign(k, method, uri, counter, ms, body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAuth(t *testing.T) {
	_, _, addr := setup(t)
	other := bytes.Repeat([]byte{8}, 32)
	if code := call(t, addr, "GET", "/sync/version", nil, other, 10, 1); code != 401 {
		t.Errorf("wrong key: %d", code)
	}
	if code := call(t, addr, "GET", "/sync/version", nil, key, 10, 1); code != 200 {
		t.Fatalf("good call: %d", code)
	}
	if code := call(t, addr, "GET", "/sync/version", nil, key, 10, 1); code != 409 {
		t.Errorf("replay: %d", code)
	}
	if code := call(t, addr, "GET", "/sync/version", nil, key, 9, 1); code != 409 {
		t.Errorf("old counter: %d", code)
	}
	// The api's clock plays no part: any core time is fine, also far off.
	for i, ms := range []uint64{1, 9_999_999_999_999} {
		if code := call(t, addr, "GET", "/sync/version", nil, key, uint64(20+i), ms); code != 200 {
			t.Errorf("core time %d: %d", ms, code)
		}
	}
	for name, c := range map[string]struct {
		method, uri string
		body        []byte
		want        int
	}{
		"unknown route":   {"GET", "/sync/other", nil, 404},
		"method":          {"DELETE", "/sync/inbox?max=1", nil, 404},
		"escaped path":    {"GET", "/sync/%69nbox?max=1", nil, 400},
		"query on status": {"GET", "/sync/status?x=1", nil, 400},
		"no max":          {"GET", "/sync/inbox", nil, 400},
		"max too big":     {"GET", "/sync/inbox?max=101", nil, 400},
		"max zero":        {"GET", "/sync/inbox?max=0", nil, 400},
		"body on get":     {"GET", "/sync/version", []byte("x"), 413},
		"ack bad hash":    {"POST", "/sync/ack", []byte(`{"v":"1","hashes":["x"]}`), 400},
		"ack unknown key": {"POST", "/sync/ack", []byte(`{"v":"1","hashes":[],"x":1}`), 400},
		"ack trailing":    {"POST", "/sync/ack", []byte(`{"v":"1","hashes":[]} {}`), 400},
		"public bad kind": {"PUT", "/sync/public", []byte(`{"v":"1","kind":"other"}`), 400},
		"public big":      {"PUT", "/sync/public", bytes.Repeat([]byte(" "), maxBodyTenant+1), 413},
	} {
		if code := call(t, addr, c.method, c.uri, c.body, key, uint64(time.Now().UnixNano()), 1); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	// No headers at all.
	resp, _ := http.Get("http://" + addr + "/sync/version")
	if resp.StatusCode != 401 {
		t.Errorf("no headers: %d", resp.StatusCode)
	}
}

func TestCoreNow(t *testing.T) {
	st := NewStore()
	if _, _, ok := st.CoreNow(time.Now()); ok {
		t.Fatal("core time before the first summary")
	}
	at := time.Now()
	st.setSummary(&Public{Kind: "summary", CoreTime: 5000}, at)
	ms, age, ok := st.CoreNow(at.Add(3 * time.Second))
	if !ok || ms != 8000 || age != 3*time.Second {
		t.Errorf("got %d %v %v", ms, age, ok)
	}
}

func TestCounter(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "counter")
	now := time.UnixMilli(1000)
	c := NewCounter(p)
	c.now = func() time.Time { return now }
	a, _ := c.Next()
	b, _ := c.Next() // the clock did not move: last + 1
	if a != 1000 || b != 1001 {
		t.Fatalf("got %d %d", a, b)
	}
	now = time.UnixMilli(10) // the clock went back: still above the last value
	c2 := NewCounter(p)      // and a new process reads the file
	c2.now = func() time.Time { return now }
	if n, _ := c2.Next(); n != 1002 {
		t.Errorf("after a clock step back: %d", n)
	}
	os.WriteFile(p, []byte("garbage"), 0o600)
	if _, err := c2.Next(); err == nil {
		t.Error("malformed counter file accepted")
	}
}

// hostile returns a client whose server is the given handler.
func hostile(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	c, err := NewClient(strings.TrimPrefix(ts.URL, "http://"), key, NewCounter(filepath.Join(t.TempDir(), "c")))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHostileAPI(t *testing.T) {
	ctx := context.Background()
	for name, h := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.org/", http.StatusFound)
		},
		"huge body": func(w http.ResponseWriter, r *http.Request) {
			w.Write(bytes.Repeat([]byte("a"), maxInbox+10))
		},
		"too many entries": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"v":"1","entries":["a","b"]}`))
		},
		"unknown field": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"v":"1","entries":[],"hash":"x"}`))
		},
		"wrong format": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"v":"2","entries":[]}`))
		},
		"large entry": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(InboxResponse{V: "1", Entries: []string{strings.Repeat("a", MaxEntry+1)}})
		},
		"error status": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
	} {
		if _, err := hostile(t, h).Inbox(ctx, 1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := hostile(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) }).Inbox(ctx, 1); !errors.Is(err, ErrCounter) {
		t.Errorf("409: %v, want ErrCounter", err)
	}
	// Slow drip: the total deadline cuts it (shortened for the test).
	slow := hostile(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"v":"1",`))
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Second)
		w.Write([]byte(`"entries":[]}`))
	})
	slow.hc.Timeout = 300 * time.Millisecond
	start := time.Now()
	if _, err := slow.Inbox(ctx, 1); err == nil || time.Since(start) > time.Second {
		t.Errorf("slow drip: %v after %v", err, time.Since(start))
	}
}

func TestPushChecks(t *testing.T) {
	_, c, _ := setup(t)
	ctx := context.Background()
	ids := make([]string, MaxKnownIDs+1)
	for i := range ids {
		ids[i] = uuid
	}
	for name, p := range map[string]*Public{
		"bad tenant name":   summary("Bad"),
		"duplicate tenant":  summary("anna-k7q2x9", "anna-k7q2x9"),
		"no core time":      {Kind: "summary"},
		"bad pause reason":  {Kind: "summary", CoreTime: 1, Host: "book.example.org", Tenants: []TenantState{{Name: "anna-k7q2x9", Paused: []string{"x y"}}}},
		"data not object":   {Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`[1]`), Limits: testLimits},
		"data too large":    {Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{"a":"` + strings.Repeat("x", MaxPublic) + `"}`), Limits: testLimits},
		"too many ids":      {Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits, KnownIDs: ids},
		"bad id":            {Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits, KnownIDs: []string{"x"}},
		"tenant with time":  {Kind: "tenant", CoreTime: 1, Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits},
		"summary with data": {Kind: "summary", CoreTime: 1, Host: "book.example.org", Data: json.RawMessage(`{}`)},
		"summary no host":   {Kind: "summary", CoreTime: 1},
		"host with port":    {Kind: "summary", CoreTime: 1, Host: "book.example.org:443"},
		"host an address":   {Kind: "summary", CoreTime: 1, Host: "192.0.2.1"},
		"host upper case":   {Kind: "summary", CoreTime: 1, Host: "Book.example.org"},
		"tenant with host":  {Kind: "tenant", Host: "book.example.org", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits},
	} {
		if err := c.Push(ctx, p); err == nil {
			t.Errorf("%s: pushed", name)
		}
	}
}

func TestParseEntry(t *testing.T) {
	key2, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, "anna-k7q2x9")
	tok, _ := keys.Token(key2, uuid, keys.Confirm, 0)
	nm, _ := keys.NewNoMail(make([]byte, 32))
	nonce, _ := NewNonce()
	good := []*Entry{
		{Type: TypeBook, Tenant: "anna-k7q2x9", Nonce: nonce, ID: uuid, Slot: "2026-12-21T09:00Z/30", Name: "Anna", Email: "a@example.org"},
		{Type: TypeConfirm, Tenant: "anna-k7q2x9", Nonce: nonce, Token: tok},
		{Type: TypeCancel, Tenant: "anna-k7q2x9", Nonce: nonce, Token: tok},
		{Type: TypeReschedule, Tenant: "anna-k7q2x9", Nonce: nonce, Token: tok, Slot: "2026-12-21T09:00Z/30"},
		{Type: TypeNoMail, Tenant: "anna-k7q2x9", Nonce: nonce, Token: nm.Token("g@example.org")},
	}
	for _, e := range good {
		b, err := e.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseEntry(b); err != nil {
			t.Errorf("%s: %v", e.Type, err)
		}
	}
	base := `"v":"1","tenant":"anna-k7q2x9","nonce":"` + nonce + `"`
	for name, b := range map[string]string{
		"wrong format":   `{"v":"2","type":"confirm","tenant":"anna-k7q2x9","nonce":"` + nonce + `","token":"` + tok + `"}`,
		"unknown type":   `{` + base + `,"type":"delete","token":"` + tok + `"}`,
		"extra field":    `{` + base + `,"type":"confirm","token":"` + tok + `","name":"x"}`,
		"missing field":  `{` + base + `,"type":"reschedule","token":"` + tok + `"}`,
		"bad tenant":     `{"v":"1","type":"confirm","tenant":"Anna","nonce":"` + nonce + `","token":"` + tok + `"}`,
		"bad nonce":      `{"v":"1","type":"confirm","tenant":"anna-k7q2x9","nonce":"x","token":"` + tok + `"}`,
		"bad token":      `{` + base + `,"type":"confirm","token":"x"}`,
		"nomail as link": `{` + base + `,"type":"cancel","token":"` + nm.Token("g@example.org") + `"}`,
		"bidi name":      `{` + base + `,"type":"book","id":"` + uuid + `","slot":"2026-12-21T09:00Z/30","name":"a\u202eb","email":"a@example.org","note":""}`,
		"unknown key":    `{` + base + `,"type":"confirm","token":"` + tok + `","hash":"x"}`,
		"duplicate key":  `{` + base + `,"type":"confirm","token":"` + tok + `","token":"` + tok + `"}`,
		"number value":   `{"v":1,"type":"confirm","tenant":"anna-k7q2x9","nonce":"` + nonce + `","token":"` + tok + `"}`,
		"too large":      `{` + base + `,"type":"confirm","token":"` + strings.Repeat("a", MaxEntry) + `"}`,
	} {
		_, err := ParseEntry([]byte(b))
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		// Only another format version is ErrUnknownFormat (core logs it as
		// unknown_format, everything else as malformed).
		if errors.Is(err, ErrUnknownFormat) != (name == "wrong format") {
			t.Errorf("%s: %v, ErrUnknownFormat only for another format version", name, err)
		}
	}
}

func FuzzParseEntry(f *testing.F) {
	nonce, _ := NewNonce()
	b, _ := (&Entry{Type: TypeBook, Tenant: "anna-k7q2x9", Nonce: nonce, ID: uuid, Slot: "2026-12-21T09:00Z/30", Name: "Anna", Email: "a@example.org"}).Marshal()
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		if e, err := ParseEntry(b); err == nil && !tenantRe.MatchString(e.Tenant) {
			t.Fatal("accepted a bad tenant name")
		}
	})
}

func FuzzDecodeInbox(f *testing.F) {
	f.Add([]byte(`{"v":"1","entries":["a"]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if es, err := decodeInbox(b, 3); err == nil {
			for _, e := range es {
				if len(es) > 3 || e.Hash != Hash(e.Bytes) {
					t.Fatal("bad pull accepted")
				}
			}
		}
	})
}

// The summary's answer names the tenants without data: all of them after
// an api restart, none once their data is pushed (design 3.9).
func TestSummaryNoData(t *testing.T) {
	_, c, _ := setup(t)
	ctx := context.Background()
	got, err := c.PushSummary(ctx, summary("anna-k7q2x9", "bob-a1b2c3"))
	if err != nil || strings.Join(got, ",") != "anna-k7q2x9,bob-a1b2c3" {
		t.Fatalf("first summary: %v %v", got, err)
	}
	td := &Public{Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits}
	if err := c.Push(ctx, td); err != nil {
		t.Fatal(err)
	}
	if got, err = c.PushSummary(ctx, summary("anna-k7q2x9", "bob-a1b2c3")); err != nil || strings.Join(got, ",") != "bob-a1b2c3" {
		t.Fatalf("after anna's data: %v %v", got, err)
	}
	// An api restart: a new store holds no data.
	_, c, _ = setup(t)
	if got, err = c.PushSummary(ctx, summary("anna-k7q2x9", "bob-a1b2c3")); err != nil || len(got) != 2 {
		t.Fatalf("after a restart: %v %v", got, err)
	}
	if _, err := c.PushSummary(ctx, td); err == nil {
		t.Error("PushSummary sent tenant data")
	}
}

// Core trusts the answer only as far as the summary it sent.
func TestSummaryReplyRefused(t *testing.T) {
	p := summary("anna-k7q2x9", "bob-a1b2c3")
	for name, b := range map[string]string{
		"unknown tenant": `{"v":"1","no_data":["carl-zzzzzz"]}`,
		"name twice":     `{"v":"1","no_data":["anna-k7q2x9","anna-k7q2x9"]}`,
		"too many":       `{"v":"1","no_data":["anna-k7q2x9","bob-a1b2c3","anna-k7q2x9"]}`,
		"null":           `{"v":"1","no_data":null}`,
		"missing":        `{"v":"1"}`,
		"other format":   `{"v":"2","no_data":[]}`,
		"extra field":    `{"v":"1","no_data":[],"x":1}`,
	} {
		if _, err := decodeSummaryReply([]byte(b), p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got, err := decodeSummaryReply([]byte(`{"v":"1","no_data":[]}`), p); err != nil || len(got) != 0 {
		t.Errorf("empty answer: %v %v", got, err)
	}
}

// TestRejections: the public API's rejection counters reach core through
// /sync/status; only the fixed kinds are kept, and the client refuses an
// answer with any other key (design 3.15).
func TestRejections(t *testing.T) {
	st, c, _ := setup(t)
	st.Reject("host")
	st.Reject("host")
	st.Reject("smuggling")
	st.Reject("made-up")
	s, err := c.GetStatus(context.Background())
	if err != nil || len(s.Rejections) != 2 || s.Rejections["host"] != 2 || s.Rejections["smuggling"] != 1 {
		t.Fatalf("status %+v %v", s, err)
	}
	for name, b := range map[string]string{
		"control (valid)": `{"v":"` + Format + `","version":"v1","commit":"abc","uptime_s":1,"backlog":0,"backlog_cap":1,"rejections":{"host":1}}`,
		"unknown kind":    `{"v":"` + Format + `","version":"v1","commit":"abc","uptime_s":1,"backlog":0,"backlog_cap":1,"rejections":{"evil":1}}`,
		"negative":        `{"v":"` + Format + `","version":"v1","commit":"abc","uptime_s":1,"backlog":0,"backlog_cap":1,"rejections":{"host":-1}}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(b)) }))
		c2, _ := NewClient(strings.TrimPrefix(srv.URL, "http://"), key, NewCounter(filepath.Join(t.TempDir(), "c")))
		if _, err := c2.GetStatus(context.Background()); (err == nil) != (name == "control (valid)") {
			t.Errorf("%s: %v", name, err)
		}
		srv.Close()
	}
}

// The api-only limits (design 3.12): strict JSON with every field, the
// rates 1..GlobalRate with a sum of at most TenantRateSum, and the client
// IP header exactly with trusted_proxy. Each refusal names its rule.
func TestParseLimits(t *testing.T) {
	const rates = `{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5}`
	l, err := ParseLimits([]byte(`{"rates":` + rates + `,"trusted_proxy":true,"client_ip_header":"X-Real-IP"}`))
	if err != nil || l.Rates != (Rates{10, 10, 5, 5, 5}) || !l.TrustedProxy || l.ClientIPHeader != "X-Real-IP" {
		t.Fatalf("valid: %+v %v", l, err)
	}
	for _, ok := range []string{string(testLimits), // the default rates, and a sum of exactly 40
		`{"rates":{"book":16,"confirm":10,"cancel":5,"reschedule":5,"nomail":4},"trusted_proxy":false,"client_ip_header":""}`} {
		if _, err := ParseLimits([]byte(ok)); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	for in, want := range map[string]string{
		`{}`: "a field is missing",
		`{"rates":` + rates + `,"trusted_proxy":false}`:                                                                             "a field is missing",
		`{"trusted_proxy":false,"client_ip_header":""}`:                                                                             "a field is missing",
		`{"rates":null,"trusted_proxy":false,"client_ip_header":""}`:                                                                "a field is missing",
		`{"rates":` + rates + `,"trusted_proxy":false,"client_ip_header":"","x":1}`:                                                 "malformed JSON",
		`{"rates":` + rates + `,"trusted_proxy":false,"client_ip_header":""}{}`:                                                     "trailing data",
		`{"rates":` + rates + `,"trusted_proxy":"no","client_ip_header":""}`:                                                        "malformed JSON",
		`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5},"trusted_proxy":false,"client_ip_header":""}`:                  "a rate must be 1..100",
		`{"rates":{"book":0,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`:        "a rate must be 1..100",
		`{"rates":{"book":-1,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`:       "a rate must be 1..100",
		`{"rates":{"book":101,"confirm":1,"cancel":1,"reschedule":1,"nomail":1},"trusted_proxy":false,"client_ip_header":""}`:       "a rate must be 1..100",
		`{"rates":{"book":16,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`:       "add up to 41 per minute; at most 40",
		`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5,"x":1},"trusted_proxy":false,"client_ip_header":""}`: "malformed JSON",
		`{"rates":` + rates + `,"trusted_proxy":true,"client_ip_header":""}`:                                                        "set it exactly when trusted_proxy is true",
		`{"rates":` + rates + `,"trusted_proxy":false,"client_ip_header":"X-Real-IP"}`:                                              "set it exactly when trusted_proxy is true",
		`{"rates":` + rates + `,"trusted_proxy":true,"client_ip_header":"X Real"}`:                                                  "not a header name",
		`{"rates":` + rates + `,"trusted_proxy":true,"client_ip_header":"` + strings.Repeat("a", 65) + `"}`:                         "not a header name",
		`{"rates":` + rates + `,"trusted_proxy":false,"client_ip_header":"","pad":"` + strings.Repeat("x", MaxLimits) + `"}`:        "limits too large",
	} {
		if _, err := ParseLimits([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", in, err, want)
		}
	}
	// A tenant push with bad limits is refused by both sides.
	p := &Public{V: Format, Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: json.RawMessage(`{}`)}
	if err := p.check(); err == nil || !strings.Contains(err.Error(), "tenant: limits: a field is missing") {
		t.Errorf("push with {} limits: %v", err)
	}
	if (Rates{}).Of("slots") != 0 || (Rates{1, 2, 3, 4, 5}).Of(TypeNoMail) != 5 || (Rates{1, 2, 3, 4, 5}).Of(TypeReschedule) != 4 {
		t.Error("Of")
	}
}

// Known request IDs are held as 16-byte keys (design 3.4, memory): only
// the exact pushed IDs match; another form of the same bytes, a dashless
// or upper-case ID, or a tenant that is not set never does.
func TestKnownIDs(t *testing.T) {
	s := NewStore()
	s.setSummary(&Public{Kind: "summary", CoreTime: 1, Host: "book.example.org", Tenants: []TenantState{{Name: "anna-k7q2x9"}, {Name: "bob-a1b2c3"}}}, time.Now())
	const id = "0f8fad5b-d9cb-469f-a165-70867728950e"
	p := &Public{V: Format, Kind: "tenant", Name: "anna-k7q2x9", Data: json.RawMessage(`{}`), Limits: testLimits, KnownIDs: []string{id}}
	if err := s.setTenant(p); err != nil {
		t.Fatal(err)
	}
	if p.KnownIDs != nil {
		t.Error("the ID list is held twice")
	}
	if !s.Known("anna-k7q2x9", id) {
		t.Error("pushed ID not known")
	}
	for _, other := range []string{strings.ToUpper(id), strings.ReplaceAll(id, "-", ""), "0f8fad5bd-9cb-469f-a165-70867728950e",
		"1f8fad5b-d9cb-469f-a165-70867728950e", id + "0", "", "0f8fad5b-d9cb-469f-a165-70867728950"} {
		if s.Known("anna-k7q2x9", other) {
			t.Errorf("%q known", other)
		}
	}
	if s.Known("bob-a1b2c3", id) || s.Known("cara-q1w2e3", id) {
		t.Error("another tenant knows anna's ID")
	}
}
