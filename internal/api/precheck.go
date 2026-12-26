// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
)

// Limits of the raw pre-check (design 3.15).
const (
	MaxHeaderBlock = 8 << 10 // request line plus header fields plus the blank line
	MaxHeaderLines = 64      // header fields
	MaxTarget      = 512     // request target (path)
)

// PreCheck wraps the public listener: before Go's parser sees a request,
// the first header block of each connection is checked byte by byte
// (design 3.15). Go merges obsolete folded lines and accepts some forms on
// its own, so these rules are enforced here: HTTP/1.1 only, origin-form
// target of at most MaxTarget bytes, no CONNECT, no obs-fold, no bare CR
// or LF, no control or non-ASCII byte, token header names, at most
// MaxHeaderLines fields in at most MaxHeaderBlock bytes, exactly one Host,
// at most one valid Content-Length, and Transfer-Encoding only as a lone
// "chunked" (the handler then answers 411). A refused connection gets a
// fixed JSON answer and is closed; reject is told the kind.
//
// The public server runs without keep-alive, so the first header block is
// the only one Go reads on a connection.
func PreCheck(l net.Listener, reject func(kind string)) net.Listener {
	return &preListener{Listener: l, reject: reject}
}

type preListener struct {
	net.Listener
	reject func(string)
}

func (l *preListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &preConn{Conn: c, reject: l.reject}, nil
}

type preConn struct {
	net.Conn
	reject func(string)
	once   sync.Once
	buf    []byte // checked bytes not yet handed to the reader
	err    error
}

func (c *preConn) Read(p []byte) (int, error) {
	c.once.Do(c.check)
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		return n, nil
	}
	if c.err != nil {
		return 0, c.err
	}
	return c.Conn.Read(p)
}

// check reads up to the end of the first header block and checks it.
func (c *preConn) check() {
	var b []byte
	tmp := make([]byte, 1024)
	for {
		if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 {
			if i+4 > MaxHeaderBlock {
				c.refuse(431, "header")
				return
			}
			if code, kind := checkBlock(b[:i+2]); code != 0 {
				c.refuse(code, kind)
				return
			}
			c.buf = b
			return
		}
		if len(b) >= MaxHeaderBlock {
			c.refuse(431, "header")
			return
		}
		n, err := c.Conn.Read(tmp[:min(len(tmp), MaxHeaderBlock+4-len(b))])
		b = append(b, tmp[:n]...)
		if err != nil {
			if len(b) > 0 && bytes.Contains(b, []byte("\r\n\r\n")) {
				continue
			}
			c.err = err // a timeout or a client that went away: Go just closes
			return
		}
	}
}

func (c *preConn) refuse(code int, kind string) {
	if c.reject != nil {
		c.reject(kind)
	}
	e := map[int]string{400: "bad_request", 431: "too_large"}[code]
	body := `{"error":"` + e + `"}` + "\n"
	var h strings.Builder
	h.WriteString("HTTP/1.1 " + strconv.Itoa(code) + " " + map[int]string{400: "Bad Request", 431: "Request Header Fields Too Large"}[code] + "\r\n")
	for _, kv := range securityHeaders {
		h.WriteString(kv[0] + ": " + kv[1] + "\r\n")
	}
	h.WriteString("Content-Type: application/json; charset=utf-8\r\nCache-Control: no-store\r\nConnection: close\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body)
	_, _ = c.Conn.Write([]byte(h.String())) // the client is gone: nobody left to tell
	c.err = io.EOF
}

// tchar of RFC 9110 5.6.2.
func tchar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
}

// checkBlock checks the header block (request line and fields, each line
// ending in CRLF, without the final empty line). It returns 0 when the
// block passes, else the status and the rejection kind.
func checkBlock(b []byte) (int, string) {
	for i, x := range b {
		switch {
		case x == '\r' && (i+1 == len(b) || b[i+1] != '\n'), x == '\n' && (i == 0 || b[i-1] != '\r'):
			return 400, "smuggling" // bare CR or LF
		case x == '\t', x == '\r', x == '\n':
		case x < 0x20 || x >= 0x7f:
			return 400, "smuggling" // NUL, other controls, non-ASCII
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\r\n"), "\r\n")
	if len(lines)-1 > MaxHeaderLines {
		return 431, "header"
	}
	rl := strings.Split(lines[0], " ")
	if len(rl) != 3 || rl[2] != "HTTP/1.1" || rl[0] == "" || rl[0] == "CONNECT" {
		return 400, "smuggling"
	}
	for i := range len(rl[0]) {
		if !tchar(rl[0][i]) {
			return 400, "smuggling"
		}
	}
	if !strings.HasPrefix(rl[1], "/") { // absolute-form, authority-form, "*"
		return 400, "smuggling"
	}
	if len(rl[1]) > MaxTarget {
		return 400, "path"
	}
	var host, cl, te int
	for _, l := range lines[1:] {
		// An obs-fold line starts with a space or tab, so it fails the
		// token-name rule below like any other malformed field line.
		name, value, ok := strings.Cut(l, ":")
		if !ok || name == "" {
			return 400, "smuggling"
		}
		for i := range len(name) {
			if !tchar(name[i]) {
				return 400, "smuggling" // also a space before the colon
			}
		}
		value = strings.Trim(value, " \t")
		switch strings.ToLower(name) {
		case "host":
			host++
		case "content-length":
			cl++
			if value == "" || len(value) > 10 || strings.Trim(value, "0123456789") != "" {
				return 400, "smuggling"
			}
		case "transfer-encoding":
			te++
			if !strings.EqualFold(value, "chunked") {
				return 400, "smuggling"
			}
		}
	}
	if host != 1 || cl > 1 || te > 1 || cl == 1 && te == 1 {
		return 400, "smuggling"
	}
	return 0, ""
}
