// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rawServer serves h behind the pre-check, like anarchy-api's public
// socket (no keep-alive); kinds collects the rejected kinds.
func rawServer(t *testing.T, h http.Handler) (addr string, kinds func() []string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10}
	srv.SetKeepAlivesEnabled(false)
	go srv.Serve(PreCheck(l, func(k string) { mu.Lock(); got = append(got, k); mu.Unlock() }))
	t.Cleanup(func() { srv.Close() })
	return l.Addr().String(), func() []string { mu.Lock(); defer mu.Unlock(); k := got; got = nil; return k }
}

// raw sends req as bytes and returns the status line and the body.
func raw(t *testing.T, addr, req string) (string, string, http.Header) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	go c.Write([]byte(req))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "no answer: " + err.Error(), "", nil
	}
	b, _ := io.ReadAll(resp.Body)
	return resp.Status, string(b), resp.Header
}

func TestPreCheck(t *testing.T) {
	var reached atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Write([]byte("ok"))
	})
	addr, kinds := rawServer(t, h)
	ok := "GET /api/anna-k7q2x9/slots HTTP/1.1\r\nHost: book.example.org\r\n"
	many := ""
	for i := range MaxHeaderLines {
		many += "X-A" + strings.Repeat("a", i%3) + ": 1\r\n"
	}
	for name, c := range map[string]struct {
		req, status, kind string
	}{
		"bare LF line end":        {"GET / HTTP/1.1\nHost: x\r\n\r\n", "400 Bad Request", "smuggling"},
		"bare CR in value":        {ok + "X-A: a\rb\r\n\r\n", "400 Bad Request", "smuggling"},
		"bare LF in value":        {ok + "X-A: a\nb\r\n\r\n", "400 Bad Request", "smuggling"},
		"NUL in value":            {ok + "X-A: a\x00b\r\n\r\n", "400 Bad Request", "smuggling"},
		"DEL in value":            {ok + "X-A: a\x7fb\r\n\r\n", "400 Bad Request", "smuggling"},
		"non-ASCII in value":      {ok + "X-A: \xc3\xa4\r\n\r\n", "400 Bad Request", "smuggling"},
		"obs-fold":                {ok + "X-A: a\r\n b\r\n\r\n", "400 Bad Request", "smuggling"},
		"tab fold":                {ok + "X-A: a\r\n\tb\r\n\r\n", "400 Bad Request", "smuggling"},
		"space before colon":      {ok + "X-A : a\r\n\r\n", "400 Bad Request", "smuggling"},
		"non-token name":          {ok + "X(A): a\r\n\r\n", "400 Bad Request", "smuggling"},
		"no colon":                {ok + "X-A a\r\n\r\n", "400 Bad Request", "smuggling"},
		"empty name":              {ok + ": a\r\n\r\n", "400 Bad Request", "smuggling"},
		"HTTP/1.0":                {"GET /api/anna-k7q2x9/slots HTTP/1.0\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"HTTP/2 preface":          {"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n", "400 Bad Request", "smuggling"},
		"absolute-form":           {"GET http://book.example.org/api/anna-k7q2x9/slots HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"authority-form CONNECT":  {"CONNECT book.example.org:443 HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"CONNECT origin-form":     {"CONNECT /x HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"asterisk":                {"OPTIONS * HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"two spaces":              {"GET  /x HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"bad method":              {"G(T /x HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"no Host":                 {"GET /x HTTP/1.1\r\n\r\n", "400 Bad Request", "smuggling"},
		"two Host":                {ok + "Host: other.example.org\r\n\r\n", "400 Bad Request", "smuggling"},
		"two Content-Length":      {ok + "Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}", "400 Bad Request", "smuggling"},
		"bad Content-Length":      {ok + "Content-Length: 2, 2\r\n\r\n{}", "400 Bad Request", "smuggling"},
		"signed Content-Length":   {ok + "Content-Length: +2\r\n\r\n{}", "400 Bad Request", "smuggling"},
		"huge Content-Length":     {ok + "Content-Length: 99999999999\r\n\r\n", "400 Bad Request", "smuggling"},
		"empty Content-Length":    {ok + "Content-Length: \r\n\r\n", "400 Bad Request", "smuggling"},
		"CL and TE":               {ok + "Content-Length: 2\r\nTransfer-Encoding: chunked\r\n\r\n{}", "400 Bad Request", "smuggling"},
		"TE not chunked":          {ok + "Transfer-Encoding: gzip, chunked\r\n\r\n", "400 Bad Request", "smuggling"},
		"two TE":                  {ok + "Transfer-Encoding: chunked\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n", "400 Bad Request", "smuggling"},
		"TE with odd case value":  {ok + "Transfer-Encoding: identity\r\n\r\n", "400 Bad Request", "smuggling"},
		"target too long":         {"GET /" + strings.Repeat("a", MaxTarget) + " HTTP/1.1\r\nHost: book.example.org\r\n\r\n", "400 Bad Request", "path"},
		"65 header fields":        {ok + many + "\r\n", "431 Request Header Fields Too Large", "header"},
		"header block over 8 KB":  {ok + "X-A: " + strings.Repeat("a", MaxHeaderBlock) + "\r\n\r\n", "431 Request Header Fields Too Large", "header"},
		"block of 8 KB + 1":       {ok + "X-A: " + strings.Repeat("a", MaxHeaderBlock-len(ok)-8) + "\r\n\r\n", "431 Request Header Fields Too Large", "header"},
		"no end of header within": {ok + "X-A: " + strings.Repeat("a", MaxHeaderBlock+100), "431 Request Header Fields Too Large", "header"},
	} {
		reached.Store(0)
		status, body, hdr := raw(t, addr, c.req)
		if status != c.status {
			t.Errorf("%s: %q, want %q", name, status, c.status)
			continue
		}
		want := map[string]string{"400 Bad Request": `{"error":"bad_request"}`, "431 Request Header Fields Too Large": `{"error":"too_large"}`}[c.status]
		if strings.TrimSpace(body) != want || hdr.Get("Content-Type") != "application/json; charset=utf-8" || hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: body %q, headers %v", name, body, hdr)
		}
		if k := kinds(); len(k) != 1 || k[0] != c.kind {
			t.Errorf("%s: kinds %v, want %s", name, k, c.kind)
		}
		if reached.Load() != 0 {
			t.Errorf("%s: reached the handler", name)
		}
	}
	// What passes reaches the handler: 64 fields, a target of 512 bytes, a
	// lone chunked (the handler answers 411), a header block of exactly
	// 8 KB, a tab inside a value.
	exact := ok + "X-A: " + strings.Repeat("a", MaxHeaderBlock-len(ok)-9) + "\r\n\r\n"
	for name, req := range map[string]string{
		"plain":            ok + "\r\n",
		"64 fields":        "GET /x HTTP/1.1\r\nHost: book.example.org\r\n" + many[:strings.LastIndex(strings.TrimSuffix(many, "\r\n"), "\r\n")+2] + "\r\n",
		"target of 512":    "GET /" + strings.Repeat("a", MaxTarget-1) + " HTTP/1.1\r\nHost: book.example.org\r\n\r\n",
		"lone chunked":     ok + "Transfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
		"8 KB block":       exact,
		"tab in value":     ok + "X-A: a\tb\r\n\r\n",
		"Content-Length 0": ok + "Content-Length: 0\r\n\r\n",
	} {
		if len(req) > 0 && name == "8 KB block" && len(exact) != MaxHeaderBlock {
			t.Fatalf("8 KB block is %d bytes", len(exact))
		}
		reached.Store(0)
		if status, body, _ := raw(t, addr, req); status != "200 OK" || body != "ok" || reached.Load() != 1 {
			t.Errorf("%s: %q %q reached %d", name, status, body, reached.Load())
		}
		if k := kinds(); len(k) != 0 {
			t.Errorf("%s: kinds %v", name, k)
		}
	}
}

// chunkConn delivers scripted reads, so a test can choose where the
// header block's end falls relative to the 8 KB limit.
type chunkConn struct {
	net.Conn
	chunks [][]byte
	out    strings.Builder
}

func (c *chunkConn) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[0])
	if c.chunks[0] = c.chunks[0][n:]; len(c.chunks[0]) == 0 {
		c.chunks = c.chunks[1:]
	}
	return n, nil
}
func (c *chunkConn) Write(p []byte) (int, error) { return c.out.Write(p) }

// TestPreCheckBlockEnd: a block whose end arrives in the same read that
// crosses 8 KB is measured by where it ends, whatever the segmentation.
func TestPreCheckBlockEnd(t *testing.T) {
	ok := "GET /x HTTP/1.1\r\nHost: book.example.org\r\nX-A: "
	for _, total := range []int{MaxHeaderBlock, MaxHeaderBlock + 1, MaxHeaderBlock + 4} {
		block := ok + strings.Repeat("a", total-len(ok)-4) + "\r\n\r\n"
		for _, first := range []int{1000, 7500, MaxHeaderBlock - 1} {
			cc := &chunkConn{chunks: [][]byte{[]byte(block[:first]), []byte(block[first:])}}
			pc := &preConn{Conn: cc}
			buf := make([]byte, 16<<10)
			n, err := pc.Read(buf)
			refused := strings.HasPrefix(cc.out.String(), "HTTP/1.1 431 ")
			if want := total > MaxHeaderBlock; refused != want || (!want && (err != nil || n == 0)) {
				t.Errorf("block of %d, first read %d: refused %v (want %v), read %d %v", total, first, refused, want, n, err)
			}
		}
	}
}
