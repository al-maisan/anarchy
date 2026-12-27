// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/api"
	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/slotenc"
	"github.com/al-maisan/anarchy/internal/syncapi"
)

// The browser test runs the pages in headless Chrome against a real
// anarchy-api, behind a server with the headers of the Caddy example. It
// needs ANARCHY_CHROME (the browser binary); without it, it is skipped.

const tenant = "anna-k7q2x9"

// caddyHeaders reads the site-wide headers of the Caddy example, so the
// test serves the pages with the same CSP and the same policies.
func caddyHeaders(t *testing.T) http.Header {
	t.Helper()
	b, err := os.ReadFile("../examples/caddy/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "\n\theader {\n")
	j := strings.Index(s[i+1:], "\n\t}\n")
	if i < 0 || j < 0 {
		t.Fatal("Caddyfile: no site header block")
	}
	h := http.Header{}
	line := regexp.MustCompile(`^\t\t([A-Za-z-]+) (?:"([^"]*)"|(\S+))$`)
	for _, l := range strings.Split(s[i+len("\n\theader {\n"):i+1+j], "\n") {
		if strings.HasPrefix(l, "\t\t-") || strings.HasPrefix(l, "\t\t#") {
			continue
		}
		m := line.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("Caddyfile header line %q", l)
		}
		h.Set(m[1], m[2]+m[3])
	}
	if !strings.Contains(h.Get("Content-Security-Policy"), "require-trusted-types-for 'script'") {
		t.Fatalf("Caddyfile CSP: %q", h.Get("Content-Security-Policy"))
	}
	return h
}

type site struct {
	mu   sync.Mutex
	seen []string // every request: method, request URI and body
}

func (s *site) log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.seen...)
}

var (
	bookRe = regexp.MustCompile(`^/[a-z0-9-]{3,30}/(reschedule)?$`)
	linkRe = regexp.MustCompile(`^/[a-z0-9-]{3,30}/(confirm|cancel|nomail)$`)
	fileRe = regexp.MustCompile(`^/_/[a-z0-9./-]+$`)
)

// handler serves like the Caddy example: /api/* to anarchy-api, the two
// pages on the booking paths, files under /_/, and 404 for the rest.
func (s *site) handler(apiH http.Handler, hdr http.Header) http.Handler {
	files := http.FileServer(http.Dir("."))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		s.mu.Lock()
		s.seen = append(s.seen, r.Method+" "+r.RequestURI+" "+string(body))
		s.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		for k, v := range hdr {
			w.Header()[k] = v
		}
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/api/"):
			r.Host = "book.example.org" // the proxy passes the public host (design 3.15)
			apiH.ServeHTTP(w, r)
		case bookRe.MatchString(p):
			http.ServeFile(w, r, "book.html")
		case linkRe.MatchString(p):
			w.Header().Set("X-Robots-Tag", "noindex, nofollow")
			http.ServeFile(w, r, "link.html")
		case fileRe.MatchString(p) && !strings.Contains(p, "..") && !strings.HasSuffix(p, "/"):
			files.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// cdp is a minimal Chrome DevTools Protocol client over the debugging pipe.
type cdp struct {
	w       io.Writer
	mu      sync.Mutex
	id      int
	pending map[int]chan json.RawMessage
	logs    []string // console messages, exceptions and log entries
}

type cdpMsg struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (c *cdp) read(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m cdpMsg
		if json.Unmarshal(b[:len(b)-1], &m) != nil {
			continue
		}
		c.mu.Lock()
		if m.ID != 0 {
			if ch := c.pending[m.ID]; ch != nil {
				if m.Error != nil {
					ch <- json.RawMessage(`{"cdpError":` + string(m.Error) + `}`)
				} else {
					ch <- m.Result
				}
				delete(c.pending, m.ID)
			}
		} else if m.Method == "Runtime.consoleAPICalled" || m.Method == "Runtime.exceptionThrown" || m.Method == "Log.entryAdded" {
			c.logs = append(c.logs, m.Method+" "+string(m.Params))
		}
		c.mu.Unlock()
	}
}

func (c *cdp) call(t *testing.T, session, method string, params any) json.RawMessage {
	t.Helper()
	r, err := c.try(session, method, params)
	if err != nil {
		t.Fatalf("cdp %s: %v", method, err)
	}
	return r
}

// try is call that returns its error, for a page that may be navigating.
func (c *cdp) try(session, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.id++
	id := c.id
	ch := make(chan json.RawMessage, 1)
	c.pending[id] = ch
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	b, _ := json.Marshal(msg)
	_, err := c.w.Write(append(b, 0))
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if strings.HasPrefix(string(r), `{"cdpError"`) {
			return nil, errors.New(string(r))
		}
		return r, nil
	case <-time.After(30 * time.Second):
		return nil, errors.New("no answer")
	}
}

func (c *cdp) takeLogs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.logs
	c.logs = nil
	return l
}

type tab struct {
	t       *testing.T
	c       *cdp
	session string
}

// eval runs an expression in the page and returns its value as JSON.
func (b *tab) eval(expr string) string {
	b.t.Helper()
	r := b.c.call(b.t, b.session, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true})
	var v struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception json.RawMessage `json:"exceptionDetails"`
	}
	json.Unmarshal(r, &v)
	if v.Exception != nil {
		b.t.Fatalf("eval %s: %s", expr, v.Exception)
	}
	return string(v.Result.Value)
}

// wait polls expr until it is true.
func (b *tab) wait(expr string) {
	b.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if b.eval(expr) == "true" {
			return
		}
	}
	b.t.Fatalf("timed out waiting for %s (status %s, logs %q)", expr, b.eval(`document.getElementById("status").textContent`), b.c.takeLogs())
}

// expectLoadErrors takes the console log until each URL was logged as a
// load error with this status; any other entry fails the test. Requests
// running in parallel may log after the page shows its status, so it waits
// for all of them.
func (b *tab) expectLoadErrors(status int, urls ...string) {
	b.t.Helper()
	seen := map[string]bool{}
	for end := time.Now().Add(10 * time.Second); len(seen) < len(urls) && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		for _, l := range b.c.takeLogs() {
			var e struct {
				Entry struct{ Source, Level, Text, URL string } `json:"entry"`
			}
			raw, ok := strings.CutPrefix(l, "Log.entryAdded ")
			ok = ok && json.Unmarshal([]byte(raw), &e) == nil && e.Entry.Source == "network" && e.Entry.Level == "error" &&
				strings.Contains(e.Entry.Text, fmt.Sprintf("status of %d", status)) && slices.Contains(urls, e.Entry.URL) && !seen[e.Entry.URL]
			if !ok {
				b.t.Errorf("unexpected console entry: %s", l)
				continue
			}
			seen[e.Entry.URL] = true
		}
	}
	for _, u := range urls {
		if !seen[u] {
			b.t.Errorf("no %d logged for %s", status, u)
		}
	}
}

// waitReload waits until the document that set window.old is gone and
// its successor has loaded. Evaluations during the navigation may fail
// (the old context is destroyed) or see a half-built page; both count as
// "not yet".
func (b *tab) waitReload() {
	b.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		r, err := b.c.try(b.session, "Runtime.evaluate", map[string]any{"expression": `!window.old && document.readyState === "complete"`, "returnByValue": true})
		var v struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		}
		if err == nil && json.Unmarshal(r, &v) == nil && v.Result.Value {
			return
		}
	}
	b.t.Fatalf("timed out waiting for the reload")
}

// open loads url as a new document: through about:blank, since a URL that
// differs from the current one only in its fragment loads nothing.
func (b *tab) open(url string) {
	b.t.Helper()
	b.c.call(b.t, b.session, "Page.navigate", map[string]any{"url": "about:blank"})
	b.wait(`location.href === "about:blank" && document.readyState === "complete"`)
	b.c.call(b.t, b.session, "Page.navigate", map[string]any{"url": url})
	b.wait(`document.readyState === "complete"`)
}

func startChrome(t *testing.T, bin string) *tab {
	t.Helper()
	inR, inW, _ := os.Pipe()   // we write commands, Chrome reads fd 3
	outR, outW, _ := os.Pipe() // Chrome writes fd 4, we read
	profile, err := os.MkdirTemp("", "anarchy-chrome-")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"--headless=new", "--remote-debugging-pipe", "--user-data-dir=" + profile,
		"--no-first-run", "--no-default-browser-check", "--disable-extensions", "--disable-background-networking",
		"--disable-sync", "--disable-component-update", "--window-size=1280,900", "about:blank"}
	if os.Getenv("ANARCHY_CHROME_NO_SANDBOX") == "1" {
		args = append(args, "--no-sandbox")
	}
	cmd := exec.Command(bin, args...)
	cmd.ExtraFiles = []*os.File{inR, outW}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	inR.Close()
	outW.Close()
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		inW.Write([]byte(`{"id":1000000,"method":"Browser.close"}` + "\x00"))
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-done
		}
		inW.Close()
		os.RemoveAll(profile)
	})
	c := &cdp{w: inW, pending: map[int]chan json.RawMessage{}}
	go c.read(outR)
	var target struct {
		TargetID string `json:"targetId"`
	}
	json.Unmarshal(c.call(t, "", "Target.createTarget", map[string]any{"url": "about:blank"}), &target)
	var att struct {
		SessionID string `json:"sessionId"`
	}
	json.Unmarshal(c.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}), &att)
	b := &tab{t: t, c: c, session: att.SessionID}
	for _, m := range []string{"Runtime.enable", "Log.enable", "Page.enable"} {
		c.call(t, b.session, m, map[string]any{})
	}
	return b
}

// core plays anarchy-core's side of the sync API.
type core struct {
	t      *testing.T
	c      *syncapi.Client
	starts []time.Time
}

func (k *core) push(known, paused []string) {
	k.t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	if err := k.c.Push(ctx, &syncapi.Public{Kind: "summary", CoreTime: now, Host: "book.example.org", Tenants: []syncapi.TenantState{{Name: tenant, Paused: paused, GeneratedAt: now}}}); err != nil {
		k.t.Fatal(err)
	}
	cfg := map[string]any{"title": "Book a call with Anna", "display_name": "Anna", "time_zone": "Europe/Berlin", "privacy_host": "Example Hosting", "keep_days": 30}
	data, _ := json.Marshal(map[string]any{"slots": slotenc.Encode(k.starts, 30*time.Minute), "config": cfg})
	if err := k.c.Push(ctx, &syncapi.Public{Kind: "tenant", Name: tenant, Data: data, Limits: json.RawMessage(`{"rates":{"book":10,"confirm":10,"cancel":5,"reschedule":5,"nomail":5},"trusted_proxy":false,"client_ip_header":""}`), KnownIDs: known}); err != nil {
		k.t.Fatal(err)
	}
}

func (k *core) pull() []*syncapi.Entry {
	k.t.Helper()
	got, err := k.c.Inbox(context.Background(), 100)
	if err != nil {
		k.t.Fatal(err)
	}
	var out []*syncapi.Entry
	var hs []string
	for _, p := range got {
		e, err := syncapi.ParseEntry(p.Bytes)
		if err != nil {
			k.t.Fatal(err)
		}
		out = append(out, e)
		hs = append(hs, p.Hash)
	}
	if len(hs) > 0 {
		k.c.Ack(context.Background(), hs)
	}
	return out
}

func TestBrowser(t *testing.T) {
	bin := os.Getenv("ANARCHY_CHROME")
	if bin == "" {
		t.Skip("ANARCHY_CHROME not set")
	}
	key := make([]byte, 32)
	store := syncapi.NewStore()
	sh, _ := syncapi.NewServer(key, store, buildinfo.Info{})
	ss := httptest.NewServer(sh)
	defer ss.Close()
	sc, err := syncapi.NewClient(strings.TrimPrefix(ss.URL, "http://"), key, syncapi.NewCounter(filepath.Join(t.TempDir(), "c")))
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(48 * time.Hour)
	k := &core{t: t, c: sc, starts: []time.Time{day.Add(9 * time.Hour), day.Add(9*time.Hour + 30*time.Minute)}}
	k.push(nil, nil)
	k.pull() // core is collecting: POSTs are accepted
	a, err := api.NewServer(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &site{}
	web := httptest.NewServer(s.handler(a, caddyHeaders(t)))
	defer web.Close()
	b := startChrome(t, bin)

	// Book: the week view shows the two free slots; pick one, fill the
	// dialog, solve the proof of work, send.
	b.open(web.URL + "/" + tenant + "/")
	b.wait(`document.querySelectorAll(".slot").length === 2`)
	if got := b.eval(`document.querySelectorAll("#calendar [role=columnheader]").length >= 7`); got != "true" {
		t.Errorf("wide screen: no week view")
	}
	if got := b.eval(`document.title`); got != `"Book a call with Anna"` {
		t.Errorf("title %s", got)
	}
	if got := b.eval(`document.getElementById("privacy").textContent`); !strings.Contains(got, "You book with Anna. This page is hosted by Example Hosting.") || !strings.Contains(got, "until 30 days after") {
		t.Errorf("privacy note %s", got)
	}
	if l := b.c.takeLogs(); len(l) > 0 {
		t.Errorf("browser console on the booking page:\n%s", strings.Join(l, "\n"))
	}
	// The ALTCHA policy exists once: creating it again throws, and so does
	// any policy the CSP does not name.
	for _, name := range []string{"svelte-trusted-html", "anarchy", "other"} {
		if got := b.eval(`(() => { try { trustedTypes.createPolicy("` + name + `", {}); return "created"; } catch (e) { return "refused"; } })()`); got != `"refused"` {
			t.Errorf("policy %s: %s", name, got)
		}
	}
	// No HTML sink works: the CSP's Trusted Types refuse a string.
	if got := b.eval(`(() => { try { document.body.insertAdjacentHTML("beforeend", "<b>x</b>"); return "written"; } catch (e) { return "refused"; } })()`); got != `"refused"` {
		t.Errorf("innerHTML sink: %s", got)
	}
	b.c.takeLogs() // the refusals above are logged
	b.eval(`document.querySelectorAll(".slot")[1].click()`)
	b.wait(`document.getElementById("dialog").open`)
	if got := b.eval(`document.getElementById("dialog-title").textContent`); !strings.Contains(got, "10:30 AM") || !strings.Contains(got, "Europe/Berlin") {
		t.Errorf("dialog title %s (want 10:30 in Berlin)", got)
	}
	b.eval(`document.getElementById("name").value = "Test Guest"; document.getElementById("email").value = "guest@example.org"; document.getElementById("note").value = "<b>hi</b>"`)
	// Without the proof of work the form does not send (the widget's
	// checkbox is required).
	n0 := len(s.log())
	b.eval(`document.getElementById("send").click()`)
	time.Sleep(time.Second)
	for _, l := range s.log()[n0:] {
		if strings.HasPrefix(l, "POST") {
			t.Fatalf("sent without proof of work: %s", l)
		}
	}
	b.eval(`document.getElementById("altcha").verify()`)
	b.wait(`document.getElementById("altcha").getState() === "verified"`)
	b.eval(`document.getElementById("send").click()`)
	b.wait(`document.getElementById("status").textContent.startsWith("Check your inbox")`)
	got := k.pull()
	slot := slotenc.ID(k.starts[1], 30*time.Minute)
	if len(got) != 1 || got[0].Type != "book" || got[0].Slot != slot || got[0].Name != "Test Guest" || got[0].Email != "guest@example.org" || got[0].Note != "<b>hi</b>" || !keys.ValidRequestID(got[0].ID) {
		t.Fatalf("book entries %+v", got)
	}
	id := got[0].ID

	// Confirm: loading the page sends nothing with the token; only the
	// button does, once.
	k.push([]string{id}, nil)
	tk, _ := keys.Masters{1: make([]byte, 32)}.TenantKey(1, tenant)
	token, _ := keys.Token(tk, id, keys.Confirm, 0)
	before := len(s.log())
	b.open(web.URL + "/" + tenant + "/confirm#t=" + token + "&s=" + slot)
	b.wait(`!document.getElementById("form").hidden`)
	if got := b.eval(`document.getElementById("slot").textContent`); !strings.Contains(got, "10:30 AM") {
		t.Errorf("link page slot %s", got)
	}
	for _, l := range s.log()[before:] {
		if strings.Contains(l, token) || strings.Contains(l, token[37:]) {
			t.Fatalf("page load sent the token: %s", l)
		}
	}
	b.eval(`document.getElementById("altcha").verify()`)
	b.wait(`document.getElementById("altcha").getState() === "verified"`)
	for _, l := range s.log()[before:] {
		if strings.Contains(l, token[37:]) {
			t.Fatalf("the proof of work sent the token: %s", l)
		}
	}
	b.eval(`document.getElementById("send").click()`)
	b.wait(`document.getElementById("status").textContent.startsWith("Thank you")`)
	n := 0
	for _, l := range s.log()[before:] {
		if strings.Contains(l, token[37:]) {
			n++
			if !strings.HasPrefix(l, "POST /api/"+tenant+"/confirm {") {
				t.Errorf("token sent in %s", l)
			}
		}
	}
	if n != 1 {
		t.Errorf("token sent %d times", n)
	}
	if got := k.pull(); len(got) != 1 || got[0].Type != "confirm" || got[0].Token != token {
		t.Fatalf("confirm entries %+v", got)
	}

	// Reschedule: the slot picker, then only the proof of work; the body
	// carries the token and the new slot.
	rt, _ := keys.Token(tk, id, keys.Reschedule, 0)
	b.open(web.URL + "/" + tenant + "/reschedule#t=" + rt + "&s=" + slot)
	b.wait(`document.querySelectorAll(".slot").length === 2`)
	if got := b.eval(`document.getElementById("status").textContent`); !strings.Contains(got, "Booking: ") || !strings.Contains(got, "10:30 AM") {
		t.Errorf("reschedule status %s", got)
	}
	b.eval(`document.querySelectorAll(".slot")[0].click()`)
	b.wait(`document.getElementById("dialog").open && document.getElementById("fields").hidden`)
	b.eval(`document.getElementById("altcha").verify()`)
	b.wait(`document.getElementById("altcha").getState() === "verified"`)
	b.eval(`document.getElementById("send").click()`)
	b.wait(`document.getElementById("status").textContent.startsWith("Thank you")`)
	if got := k.pull(); len(got) != 1 || got[0].Type != "reschedule" || got[0].Token != rt || got[0].Slot != slotenc.ID(k.starts[0], 30*time.Minute) {
		t.Fatalf("reschedule entries %+v", got)
	}

	// Paused for new bookings: the booking page says so and shows no
	// slots; moving a booking still works.
	k.push([]string{id}, []string{"manual"})
	b.open(web.URL + "/" + tenant + "/")
	b.wait(`document.getElementById("status").textContent === "New bookings are paused. Existing bookings can still be moved."`)
	if got := b.eval(`document.querySelectorAll(".slot").length`); got != "0" {
		t.Errorf("paused page shows %s slots", got)
	}
	b.open(web.URL + "/" + tenant + "/reschedule#t=" + rt + "&s=" + slot)
	b.wait(`document.querySelectorAll(".slot").length === 2`)

	// Paused for a reason that stops moves (design 3.18): a 503 from the
	// slots, or from the POST after the page was loaded, shows the design's
	// text, not "busy" (#114).
	const off = "Cannot reschedule now, please reply to this mail."
	k.push([]string{id}, []string{"mail_total"})
	b.open(web.URL + "/" + tenant + "/reschedule#t=" + rt + "&s=" + slot)
	b.wait(`document.getElementById("status").textContent === "` + off + `"`)
	if got := b.eval(`document.querySelectorAll(".slot").length`); got != "0" {
		t.Errorf("moves stopped: %s slots shown", got)
	}
	b.expectLoadErrors(503, web.URL+"/api/"+tenant+"/slots")
	b.open(web.URL + "/" + tenant + "/") // the booking page keeps "busy"
	b.wait(`document.getElementById("status").textContent === "The booking page is busy. Please try again in a few minutes."`)
	b.expectLoadErrors(503, web.URL+"/api/"+tenant+"/slots")
	k.push([]string{id}, nil)
	b.open(web.URL + "/" + tenant + "/reschedule#t=" + rt + "&s=" + slot)
	b.wait(`document.querySelectorAll(".slot").length === 2`)
	b.eval(`document.querySelectorAll(".slot")[1].click()`)
	b.wait(`document.getElementById("dialog").open`)
	b.eval(`document.getElementById("altcha").verify()`)
	b.wait(`document.getElementById("altcha").getState() === "verified"`)
	k.push([]string{id}, []string{"mail_total"})
	b.eval(`document.getElementById("send").click()`)
	b.wait(`document.getElementById("dialog-status").textContent === "` + off + `"`)
	b.expectLoadErrors(503, web.URL+"/api/"+tenant+"/reschedule")
	if got := k.pull(); len(got) != 0 {
		t.Errorf("moves stopped: %d entries queued", len(got))
	}
	k.push([]string{id}, nil)

	// An unknown page says so.
	b.open(web.URL + "/nobody-here/")
	b.wait(`document.getElementById("status").textContent === "This page does not exist."`)
	// The page asks for config and slots at once and shows the status on
	// the first 404, so the second 404 may be logged later: take both
	// here, and nothing else (#91).
	b.expectLoadErrors(404, web.URL+"/api/nobody-here/config", web.URL+"/api/nobody-here/slots")

	// A link page with a broken token sends nothing.
	before = len(s.log())
	b.open(web.URL + "/" + tenant + "/cancel#t=" + token[:40])
	b.wait(`document.getElementById("status").textContent.includes("not complete")`)
	for _, l := range s.log()[before:] {
		if strings.HasPrefix(l, "POST") || strings.Contains(l, "/api/") {
			t.Errorf("broken link sent %s", l)
		}
	}
	// The token corrected in the same tab (only the fragment changes, so
	// the browser loads nothing by itself): the page loads again and
	// takes it, still without sending it (#92).
	before = len(s.log())
	b.eval(`window.old = 1; location.hash = "t=` + token + `"`)
	b.waitReload()
	b.wait(`document.getElementById("form")?.hidden === false && !document.getElementById("status")?.textContent.includes("not complete")`)
	for _, l := range s.log()[before:] {
		if strings.HasPrefix(l, "POST") || strings.Contains(l, token[37:]) {
			t.Errorf("corrected link sent %s", l)
		}
	}

	// The move end to end, with the real core (move_test.go).
	browserMove(t, b)

	// On a phone the list view is shown.
	b.c.call(t, b.session, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 400, "height": 800, "deviceScaleFactor": 1, "mobile": true})
	b.open(web.URL + "/" + tenant + "/")
	b.wait(`document.querySelectorAll(".slot").length === 2`)
	if got := b.eval(`document.querySelector("#calendar [role=table]") === null && document.querySelector("#calendar [role=list]") !== null`); got != "true" {
		t.Errorf("phone: no list view")
	}

	// No console error, warning or CSP report anywhere.
	if l := b.c.takeLogs(); len(l) > 0 {
		t.Errorf("browser console:\n%s", strings.Join(l, "\n"))
	}
}
