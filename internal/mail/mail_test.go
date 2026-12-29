// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	netmail "net/mail"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/al-maisan/anarchy/internal/caldav"
	"github.com/al-maisan/anarchy/internal/fields"
)

const uid = "0f8fad5b-d9cb-469f-a165-70867728950e"

func event() *Event {
	start := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	return &Event{UID: uid, OrganizerName: `Anna "A"; x:y, z`, Organizer: "booking@example.org", AttendeeName: "Gast ^ Müller",
		Attendee: "guest@example.org", Start: start, End: start.Add(30 * time.Minute), Sequence: 1,
		Summary: "Call; with, Anna", Description: "line one\nline two \\ end", VideoURL: "https://meet.example.org/abc",
		Note: "a note, with; punctuation", Stamp: start.Add(-time.Hour)}
}

func TestICS(t *testing.T) {
	ics, err := event().ICS("REQUEST")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"METHOD:REQUEST", "UID:" + uid, "DTSTART:20261221T090000Z", "DTEND:20261221T093000Z", "SEQUENCE:1",
		`SUMMARY:Call\; with\, Anna`, `DESCRIPTION:line one\nline two \\ end`,
		`ORGANIZER;CN="Anna ^'A^'; x:y, z":mailto:booking@example.org`,
		`ATTENDEE;CN="Gast ^^ Müller";ROLE=REQ-PARTICIPANT;RSVP=FALSE:mailto:guest@example.org`,
		"X-ANARCHY-VIDEO-URL:https://meet.example.org/abc", `X-ANARCHY-NOTE:a note\, with\; punctuation`, "STATUS:CONFIRMED",
	} {
		if !strings.Contains(strings.ReplaceAll(ics, "\r\n ", ""), want) {
			t.Errorf("missing %q in\n%s", want, ics)
		}
	}
	for _, l := range strings.Split(strings.TrimSuffix(ics, "\r\n"), "\r\n") {
		if len(l) > 75 || strings.ContainsAny(l, "\r\n") {
			t.Errorf("line too long or with a break: %q", l)
		}
	}
	// Our own reader reads it back (UTC times, no recurrence).
	es, err := caldav.ParseCalendar(ics)
	if err != nil || len(es) != 1 || !es[0].Start.Equal(event().Start) || !es[0].End.Equal(event().End) {
		t.Fatalf("read back: %+v %v", es, err)
	}
	c := event()
	c.Cancel, c.Sequence = true, 2
	if s, _ := c.ICS("CANCEL"); !strings.Contains(s, "METHOD:CANCEL") || !strings.Contains(s, "STATUS:CANCELLED") {
		t.Errorf("cancel: %s", s)
	}
	long := event()
	long.Description = strings.Repeat("äöü€", 60)
	s, _ := long.ICS("")
	for _, l := range strings.Split(s, "\r\n") {
		if len(l) > 75 {
			t.Errorf("not folded: %d octets", len(l))
		}
	}
	if es, err := caldav.ParseCalendar(s); err != nil || len(es) != 1 {
		t.Errorf("folded read back: %v", err)
	}
	for name, f := range map[string]func(e *Event){
		"bad uid":       func(e *Event) { e.UID = "x" },
		"bad organizer": func(e *Event) { e.Organizer = "a@b\r\nX: y" },
		"bad attendee":  func(e *Event) { e.Attendee = "A <a@example.org>" },
		"end first":     func(e *Event) { e.End = e.Start },
		"video http":    func(e *Event) { e.VideoURL = "http://meet.example.org/x" },
		"video break":   func(e *Event) { e.VideoURL = "https://meet.example.org/x\r\nX:y" },
		"mark break":    func(e *Event) { e.Mark = "1.x\ny" },
	} {
		e := event()
		f(e)
		if _, err := e.ICS("REQUEST"); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	if _, err := event().ICS("PUBLISH"); err == nil {
		t.Error("unknown method written")
	}
}

// Control characters and Unicode line breaks never reach the event (#76):
// the writer refuses what the field rules refuse, in every text; only the
// description may hold "\n". The video URL is printable ASCII.
func TestICSRefusesControls(t *testing.T) {
	set := map[string]func(e *Event, s string){
		"organizer name": func(e *Event, s string) { e.OrganizerName = s },
		"attendee name":  func(e *Event, s string) { e.AttendeeName = s },
		"summary":        func(e *Event, s string) { e.Summary = s },
		"description":    func(e *Event, s string) { e.Description = s },
		"note":           func(e *Event, s string) { e.Note = s },
		"mark":           func(e *Event, s string) { e.Mark = s },
	}
	for name, f := range set {
		for _, c := range []string{"\u2028", "\u2029", "\u0085", "\v", "\f", "\u001e", "\x00", "\r", "\t", "\u200b"} {
			e := event()
			f(e, "a"+c+"b")
			if _, err := e.ICS(""); err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Errorf("%s with %U: %v", name, []rune(c)[0], err)
			}
		}
		e := event()
		f(e, "a\nb")
		if _, err := e.ICS(""); (err == nil) != (name == "description") {
			t.Errorf("%s with a newline: %v", name, err)
		}
	}
	for _, u := range []string{"https://meet.example.org/a\u2028b", "https://meet.example.org/a b", "https://meet.example.org/ä", "https://meet.example.org/a\x7f"} {
		e := event()
		e.VideoURL = u
		if _, err := e.ICS(""); err == nil || err.Error() != "ics: bad video URL" {
			t.Errorf("video %q: %v", u, err)
		}
	}
}

func TestEncodeWord(t *testing.T) {
	dec := new(mime.WordDecoder)
	for _, s := range []string{"", "plain", "=?utf-8?q?URGENT:_your_account_is_locked?=", "Müller", strings.Repeat("€", 40), "a\r\nBcc: x@example.org"} {
		e := encodeWord(s)
		if strings.Contains(e, "=?utf-8?q?") || strings.ContainsAny(strings.ReplaceAll(e, "\r\n ", ""), "\r\n") {
			t.Errorf("%q: %q", s, e)
		}
		for _, w := range strings.Split(e, "\r\n ") {
			if len(w) > 75 {
				t.Errorf("word of %d characters", len(w))
			}
		}
		got, err := dec.DecodeHeader(strings.ReplaceAll(e, "\r\n ", " "))
		if err != nil || got != s {
			t.Errorf("%q decodes to %q (%v)", s, got, err)
		}
	}
}

func message(t *testing.T, m *Message) (*netmail.Message, []byte) {
	t.Helper()
	b, id, err := m.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Message-ID") != id {
		t.Errorf("message-id: %q vs %q", msg.Header.Get("Message-ID"), id)
	}
	return msg, b
}

func TestMessage(t *testing.T) {
	ics, _ := event().ICS("REQUEST")
	m := &Message{FromName: "=?utf-8?q?Fake?= Anna", From: "booking@example.org", To: "guest@example.org", ReplyTo: "office@example.org",
		Subject: "Booked: =?utf-8?q?URGENT?=", Text: "Hello\nMüller", Calendar: ics, Method: "REQUEST", IDDomain: "mail.example.org", Date: time.Now()}
	msg, raw := message(t, m)
	host, _ := os.Hostname()
	id := msg.Header.Get("Message-ID")
	if !strings.HasSuffix(id, "@mail.example.org>") || (host != "" && strings.Contains(id, host)) || strings.Contains(string(raw), "@"+host+">") && host != "" {
		t.Errorf("message-id %q", id)
	}
	dec := new(mime.WordDecoder)
	if s, _ := dec.DecodeHeader(msg.Header.Get("Subject")); s != m.Subject {
		t.Errorf("subject %q", s)
	}
	from, err := netmail.ParseAddress(msg.Header.Get("From"))
	if err != nil || from.Name != m.FromName || from.Address != m.From {
		t.Errorf("from: %+v %v", from, err)
	}
	for _, h := range []string{"List-Unsubscribe", "X-Mailer"} {
		if msg.Header.Get(h) != "" {
			t.Errorf("header %s present", h)
		}
	}
	mt, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if mt != "multipart/alternative" {
		t.Fatalf("type %s", mt)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var types []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(p) // multipart decodes quoted-printable itself
		types = append(types, p.Header.Get("Content-Type"))
		if strings.HasPrefix(p.Header.Get("Content-Type"), "text/plain") && string(body) != "Hello\r\nMüller" {
			t.Errorf("text %q", body)
		}
	}
	if len(types) != 2 || !strings.HasPrefix(types[1], "text/calendar; charset=utf-8; method=REQUEST") || strings.Contains(strings.Join(types, " "), "html") {
		t.Errorf("parts: %v", types)
	}
	for name, f := range map[string]func(m *Message){
		"bad from":      func(m *Message) { m.From = "x" },
		"bad to":        func(m *Message) { m.To = "a@example.org\r\nBcc: b@example.org" },
		"bad reply-to":  func(m *Message) { m.ReplyTo = "A <a@example.org>" },
		"host domain":   func(m *Message) { m.IDDomain = "localhost" },
		"method no ics": func(m *Message) { m.Calendar = "" },
		"ics no method": func(m *Message) { m.Method = "" },
	} {
		c := *m
		f(&c)
		if _, _, err := c.Bytes(); err == nil {
			t.Errorf("%s: written", name)
		}
	}
}

func TestTexts(t *testing.T) {
	s := Slot{Start: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), Length: 30 * time.Minute, Zone: time.UTC}
	c, err := ConfirmText("Anna's page", s, "https://book.example.org/anna/confirm#t=x", "https://book.example.org/anna/nomail#t=y", 30*time.Minute)
	if err != nil || !strings.Contains(c.Body, "Monday, 21 December 2026, 09:00, 30 minutes (UTC)") || !strings.Contains(c.Body, "within 30 minutes") {
		t.Fatalf("confirm: %v\n%s", err, c.Body)
	}
	// The confirm mail takes no guest text at all: its function has no such
	// parameter. The notice to the tenant does carry the guest's data.
	n, _ := NoticeText("Anna's page", "Gast", "guest@example.org", "", s, "https://h/c", "https://h/r", "")
	if !strings.Contains(n.Body, "Guest: Gast <guest@example.org>") || !strings.Contains(n.Body, "(no note)") {
		t.Errorf("notice: %s", n.Body)
	}
	b, _ := BookedText("Anna's page", "Anna", s, "https://h/c", "https://h/r", "https://meet.example.org/x")
	if !strings.Contains(b.Body, replyNote) || !strings.Contains(b.Body, "Video room") {
		t.Errorf("booked: %s", b.Body)
	}
	for name, err := range map[string]error{
		"confirm http": func() error { _, e := ConfirmText("t", s, "http://x", "https://y", time.Minute); return e }(),
		"booked break": func() error { _, e := BookedText("t", "h", s, "https://x\r\nBcc: y", "https://y", ""); return e }(),
		"video space":  func() error { _, e := BookedText("t", "h", s, "https://x", "https://y", "https://a b"); return e }(),
		"expired http": func() error { _, e := ExpiredText("t", "http://x"); return e }(),
	} {
		if err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
}

// relay is a fake SMTP relay with a self-signed certificate.
type relay struct {
	ln       net.Listener
	pool     *x509.CertPool
	cert     tls.Certificate
	starttls bool   // offer STARTTLS
	ehlo     string // answer to EHLO instead of the extensions ("" = normal)
	auth     string // answer to AUTH
	from     string // answer to MAIL FROM
	data     string // answer to DATA
	rcpt     string // answer to RCPT TO
	final    string // answer to the final dot; "drop" closes the connection
	huge     bool   // answer EHLO with a reply that never ends
	mu       sync.Mutex
	got      [][]byte
}

func newRelay(t *testing.T) *relay {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay.example.org"},
		DNSNames: []string{"relay.example.org"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	c, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(c)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ln: ln, pool: pool, cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, starttls: true, auth: "235 ok", from: "250 ok", data: "354 go on", rcpt: "250 ok", final: "250 queued"}
	t.Cleanup(func() { ln.Close() })
	go r.serve()
	return r
}

func (r *relay) serve() {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			return
		}
		go r.session(c)
	}
}

func (r *relay) session(c net.Conn) {
	defer c.Close()
	rd, w := bufio.NewReader(c), c
	say := func(s string) { io.WriteString(w, s+"\r\n") }
	say("220 relay.example.org ESMTP")
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO") && r.ehlo != "":
			say(r.ehlo)
		case strings.HasPrefix(cmd, "EHLO"):
			if r.huge {
				for i := 0; i < 100000; i++ {
					say("250-" + strings.Repeat("X", 100))
				}
			}
			if r.starttls {
				say("250-relay.example.org")
				say("250-AUTH PLAIN")
				say("250 STARTTLS")
			} else {
				say("250-relay.example.org")
				say("250 AUTH PLAIN")
			}
		case cmd == "STARTTLS" && !r.starttls:
			say("502 not offered")
		case cmd == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{r.cert}})
			if tc.Handshake() != nil {
				return
			}
			c, rd, w = tc, bufio.NewReader(tc), tc
		case strings.HasPrefix(cmd, "AUTH"):
			say(r.auth)
		case strings.HasPrefix(cmd, "MAIL"):
			say(r.from)
		case strings.HasPrefix(cmd, "RCPT"):
			say(r.rcpt)
		case cmd == "DATA" && r.data != "354 go on":
			say(r.data)
		case cmd == "DATA":
			say("354 go on")
			var body bytes.Buffer
			for {
				l, err := rd.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				body.WriteString(l)
			}
			r.mu.Lock()
			r.got = append(r.got, body.Bytes())
			r.mu.Unlock()
			if r.final == "drop" {
				return
			}
			say(r.final)
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("502 no")
		}
	}
}

func (r *relay) client() *Relay {
	return &Relay{Host: "relay.example.org", Port: 587, User: "u", Password: "p", HeloName: "mail.example.org", RootCAs: r.pool,
		dial: func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, n, r.ln.Addr().String())
		}}
}

// noDeadline is a connection whose deadline cannot be set.
type noDeadline struct {
	net.Conn
	used, closed bool
}

func (c *noDeadline) SetDeadline(time.Time) error { return errors.New("no deadline") }
func (c *noDeadline) Read([]byte) (int, error)    { c.used = true; return 0, io.EOF }
func (c *noDeadline) Write(b []byte) (int, error) { c.used = true; return len(b), nil }
func (c *noDeadline) Close() error                { c.closed = true; return nil }

func TestSend(t *testing.T) {
	msg := []byte("Subject: x\r\n\r\nhello\r\n")
	for name, c := range map[string]struct {
		set  func(r *relay)
		want Outcome
	}{
		"accepted":      {func(r *relay) {}, Accepted},
		"no starttls":   {func(r *relay) { r.starttls = false }, Retry},
		"4xx rcpt":      {func(r *relay) { r.rcpt = "451 try later" }, Deferred},
		"4xx mail from": {func(r *relay) { r.from = "451 later" }, Retry},
		"5xx rcpt":      {func(r *relay) { r.rcpt = "550 no such user" }, Failed},
		// A 5xx earlier in the session is the relay's or our config's fault,
		// not the mail's: Retry (the "SMTP down" alert fires on it).
		"5xx ehlo":       {func(r *relay) { r.ehlo = "554 go away" }, Retry},
		"5xx auth":       {func(r *relay) { r.auth = "535 bad credentials" }, Retry},
		"5xx mail from":  {func(r *relay) { r.from = "553 sender not allowed" }, Retry},
		"5xx data":       {func(r *relay) { r.data = "554 no data now" }, Retry},
		"4xx after data": {func(r *relay) { r.final = "452 full" }, Deferred},
		"5xx after data": {func(r *relay) { r.final = "554 rejected" }, Failed},
		"answer lost":    {func(r *relay) { r.final = "drop" }, Unknown},
		"endless reply":  {func(r *relay) { r.huge = true }, Retry},
	} {
		r := newRelay(t)
		c.set(r)
		got, err := r.client().Send(context.Background(), "booking@example.org", "guest@example.org", msg)
		if got != c.want {
			t.Errorf("%s: %v (%v), want %v", name, got, err, c.want)
		}
		if why := map[string]string{"no starttls": "no STARTTLS", "endless reply": "reply too large"}[name]; why != "" && (err == nil || !strings.Contains(err.Error(), why)) {
			t.Errorf("%s: %v, want the reason %q", name, err, why)
		}
		if (got == Unknown || got == Accepted) != got.Counts() {
			t.Errorf("%s: Counts() wrong", name)
		}
		// Only a 5xx to the session itself is the relay's refusal: not one
		// to MAIL FROM (a tenant's sender) or about one mail.
		if want := name == "5xx ehlo" || name == "5xx auth" || name == "5xx data"; RelayRefused(got, err) != want {
			t.Errorf("%s: RelayRefused %v (%v)", name, !want, err)
		}
	}
	// An untrusted certificate fails before anything is sent.
	r := newRelay(t)
	cl := r.client()
	cl.RootCAs = x509.NewCertPool()
	if got, _ := cl.Send(context.Background(), "a@example.org", "b@example.org", msg); got != Retry || len(r.got) != 0 {
		t.Errorf("untrusted certificate: %v, %d mails", got, len(r.got))
	}
	// A wrong host name in the certificate fails too.
	cl = r.client()
	cl.Host = "other.example.org"
	if got, _ := cl.Send(context.Background(), "a@example.org", "b@example.org", msg); got != Retry {
		t.Errorf("wrong host name: %v", got)
	}
	// The relay never answers: cut by the deadline.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			time.Sleep(2 * time.Second)
			c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	silent := &Relay{Host: "relay.example.org", Port: 1, HeloName: "mail.example.org", dial: func(ctx context.Context, n, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, n, ln.Addr().String())
	}}
	start := time.Now()
	if got, _ := silent.Send(ctx, "a@example.org", "b@example.org", msg); got != Retry || time.Since(start) > time.Second {
		t.Errorf("silent relay: %v after %v", got, time.Since(start))
	}
	if got, _ := (&Relay{Host: "relay.example.org", Port: 25}).Send(context.Background(), "a@example.org", "b@example.org", msg); got != Failed {
		t.Errorf("no EHLO name: %v", got)
	}
	// A connection that takes no deadline is not used: nothing would cut a
	// silent relay. Nothing is read or written on it, and it is closed.
	nd := &noDeadline{}
	open := &Relay{Host: "relay.example.org", Port: 587, Implicit: true, HeloName: "mail.example.org", dial: func(context.Context, string, string) (net.Conn, error) { return nd, nil }}
	if got, err := open.Send(context.Background(), "a@example.org", "b@example.org", msg); got != Retry || err == nil || !strings.Contains(err.Error(), "smtp: deadline") || nd.used || !nd.closed {
		t.Errorf("no deadline: %v %v, used %v, closed %v", got, err, nd.used, nd.closed)
	}
	r2 := newRelay(t)
	for _, bad := range [][2]string{{"a@example.org\r\nRCPT TO:<x@example.org>", "b@example.org"}, {"a@example.org", "b@example.org>\r\nDATA"}, {"A <a@example.org>", "b@example.org"}} {
		if got, err := r2.client().Send(context.Background(), bad[0], bad[1], msg); got != Failed || !strings.Contains(err.Error(), "envelope") {
			t.Errorf("envelope %q: %v %v", bad, got, err)
		}
	}
	if len(r2.got) != 0 {
		t.Error("a mail with a bad envelope reached the relay")
	}
}

// Invalid UTF-8 is refused at the entry points, and the encoders end on it
// anyway (they used to loop for ever on a run of continuation bytes).
func TestInvalidUTF8(t *testing.T) {
	bad := strings.Repeat("\x80", 200)
	done := make(chan bool)
	go func() {
		encodeWord(bad)
		var b strings.Builder
		fold(&b, "SUMMARY:"+bad)
		done <- true
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("encodeWord or fold does not end on invalid UTF-8")
	}
	m := &Message{From: "booking@example.org", To: "guest@example.org", Subject: "x" + bad, Text: "t", IDDomain: "mail.example.org"}
	if _, _, err := m.Bytes(); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("message: %v", err)
	}
	for name, f := range map[string]func(e *Event){
		"summary": func(e *Event) { e.Summary = bad }, "note": func(e *Event) { e.Note = "a\xffb" },
		"organizer name": func(e *Event) { e.OrganizerName = "\xc3" }, "description": func(e *Event) { e.Description = "\xe2\x82" },
	} {
		e := event()
		f(e)
		if _, err := e.ICS("REQUEST"); err == nil || !strings.Contains(err.Error(), "UTF-8") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 5: 16 * time.Minute, 6: 30 * time.Minute, 50: 30 * time.Minute} {
		if got := Backoff(n); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", n, got, want)
		}
	}
}

type fakeResolver map[string]struct {
	mx    []*net.MX
	mxErr error
	host  []string
	hErr  error
	wait  time.Duration
}

func (f fakeResolver) LookupMX(ctx context.Context, n string) ([]*net.MX, error) {
	e := f[n]
	select {
	case <-time.After(e.wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.mx, e.mxErr
}

func (f fakeResolver) LookupHost(_ context.Context, n string) ([]string, error) {
	return f[n].host, f[n].hErr
}

func TestCheckDomains(t *testing.T) {
	nx := &net.DNSError{Err: "no such host", IsNotFound: true}
	r := fakeResolver{
		"mx.example.org":   {mx: []*net.MX{{Host: "in.example.org."}}},
		"a.example.org":    {mxErr: nx, host: []string{"192.0.2.1"}},
		"none.example.org": {mxErr: nx, hErr: nx},
		"null.example.org": {mx: []*net.MX{{Host: "."}}},
		"slow.example.org": {wait: 5 * time.Second},
		"err.example.org":  {mxErr: errors.New("servfail")},
	}
	got := CheckDomains(context.Background(), r, []string{"mx.example.org", "a.example.org", "none.example.org", "null.example.org", "slow.example.org", "err.example.org", "mx.example.org"})
	want := map[string]DomainResult{"mx.example.org": DomainOK, "a.example.org": DomainOK, "none.example.org": DomainNone,
		"null.example.org": DomainNone, "slow.example.org": DomainRetry, "err.example.org": DomainRetry}
	for d, w := range want {
		if got[d] != w {
			t.Errorf("%s: %v, want %v", d, got[d], w)
		}
	}
	// The caller's budget, not the name, cuts the lookup: no try is spent.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got = CheckDomains(ctx, r, []string{"slow.example.org", "err.example.org"})
	if got["slow.example.org"] != DomainSkipped || got["err.example.org"] != DomainRetry {
		t.Errorf("under a short budget: %v", got)
	}
	ended, stop := context.WithCancel(context.Background())
	stop()
	if got = CheckDomains(ended, r, []string{"mx.example.org"}); got["mx.example.org"] != DomainSkipped {
		t.Errorf("after the budget: %v", got)
	}
}

func FuzzEncodeWord(f *testing.F) {
	f.Add("=?utf-8?q?x?=")
	f.Add("Müller €")
	f.Add(strings.Repeat("\x80", 100))
	dec := new(mime.WordDecoder)
	f.Fuzz(func(t *testing.T, s string) {
		e := encodeWord(s)
		if strings.ContainsAny(strings.ReplaceAll(e, "\r\n ", ""), "\r\n") {
			t.Fatal("a line break in a header")
		}
		if got, err := dec.DecodeHeader(strings.ReplaceAll(e, "\r\n ", " ")); err != nil || (got != s && strings.ToValidUTF8(s, "") == s) {
			t.Fatalf("%q decodes to %q (%v)", s, got, err)
		}
	})
}

func FuzzICS(f *testing.F) {
	f.Add("Anna", "Call; x", "line\nline", "note, x")
	f.Add(strings.Repeat("\x80", 100), "\xff", "\xc3", "ok")
	f.Fuzz(func(t *testing.T, name, summary, desc, note string) {
		e := event()
		e.OrganizerName, e.AttendeeName, e.Summary, e.Description, e.Note = name, name, summary, desc, note
		ics, err := e.ICS("REQUEST")
		// Each field on its own: two invalid halves can join into a valid one.
		if !utf8.ValidString(name) || !utf8.ValidString(summary) || !utf8.ValidString(desc) || !utf8.ValidString(note) {
			if err == nil {
				t.Fatal("invalid UTF-8 written")
			}
			return
		}
		// Only what the field rules allow; the description may hold "\n".
		allowed := func(s string, nl bool) bool {
			for _, r := range s {
				if !fields.Allowed(r) && (!nl || r != '\n') {
					return false
				}
			}
			return true
		}
		if !allowed(name, false) || !allowed(summary, false) || !allowed(desc, true) || !allowed(note, false) {
			if err == nil || !strings.Contains(err.Error(), "not allowed") {
				t.Fatalf("a refused character written: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(ics, "\r\n"), "\r\n")
		if lines[len(lines)-1] != "END:VCALENDAR" {
			t.Fatal("does not end with END:VCALENDAR")
		}
		for _, l := range lines {
			if strings.ContainsAny(l, "\r\n") {
				t.Fatalf("a line break inside a line: %q", l)
			}
			if !strings.HasPrefix(l, " ") && strings.HasPrefix(strings.ToUpper(l), "BEGIN:") && l != "BEGIN:VCALENDAR" && l != "BEGIN:VEVENT" {
				t.Fatalf("injected component: %q", l)
			}
		}
	})
}
