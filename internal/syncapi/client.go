// SPDX-License-Identifier: AGPL-3.0-or-later

package syncapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Deadline is the total time of one sync call (design 3.9).
const Deadline = 5 * time.Second

// ErrCounter is the api's answer when core's counter is not above its
// floor (design 3.13): core alerts "restart anarchy-api" instead of
// counting the api as unreachable.
var ErrCounter = errors.New("sync counter below the api's floor")

// Counter is core's sync counter, kept on disk: the next value is
// max(last + 1, now in ms), written durably before the call is sent, so even
// a wiped state continues above the api's floor (design 3.9).
type Counter struct {
	mu   sync.Mutex
	path string
	now  func() time.Time
}

// NewCounter keeps the counter in the file at path.
func NewCounter(path string) *Counter { return &Counter{path: path, now: time.Now} }

// readCounter reads the counter file: a regular file, not a symlink, never
// waited on (a FIFO is refused), at most 32 bytes.
func readCounter(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("sync counter file: not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, 33))
	if err == nil && len(b) > 32 {
		err = errors.New("sync counter file: too large")
	}
	return b, err
}

// Next returns the next counter value after writing it to disk.
func (c *Counter) Next() (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var last uint64
	switch b, err := readCounter(c.path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return 0, err
	default:
		n, ok := parseDecimal(strings.TrimSpace(string(b)))
		if !ok {
			return 0, errors.New("sync counter file is malformed")
		}
		last = n
	}
	next := max(last+1, uint64(c.now().UnixMilli()))
	// A fresh temp file: whatever sits at its name (a crash's leftover, a
	// symlink) is removed, not followed, and O_EXCL creates a new one.
	tmp := c.path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("sync counter: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, fmt.Errorf("sync counter: %w", err)
	}
	_, err = f.WriteString(strconv.FormatUint(next, 10) + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, c.path)
	}
	if err == nil {
		var d *os.File
		if d, err = os.Open(filepath.Dir(c.path)); err == nil {
			err = d.Sync()
			_ = d.Close() // a directory opened to sync it: nothing left to lose
		}
	}
	if err != nil {
		return 0, fmt.Errorf("sync counter: %w", err)
	}
	return next, nil
}

// Client is anarchy-core's client of the sync API: an untrusted server.
// It dials only the configured address, follows no redirect, uses no proxy
// from the environment and no cookies, has a total deadline per call and a
// cap on every answer, and decodes strictly (design 3.9).
type Client struct {
	key     []byte
	counter *Counter
	hc      *http.Client
	now     func() time.Time
}

// NewClient talks to the sync listener at addr (IP:port).
func NewClient(addr string, key []byte, counter *Counter) (*Client, error) {
	if len(key) != 32 {
		return nil, errors.New("sync key has the wrong size")
	}
	if host, _, err := net.SplitHostPort(addr); err != nil || net.ParseIP(host) == nil {
		return nil, errors.New("sync address: want IP:port")
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr) // never the URL's host
		},
		DisableCompression:     true,
		MaxResponseHeaderBytes: 8 << 10,
		ForceAttemptHTTP2:      false,
	}
	return &Client{key: append([]byte(nil), key...), counter: counter, now: time.Now, hc: &http.Client{
		Transport:     tr,
		Timeout:       Deadline,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// do sends one authenticated call and returns the body of a 200 answer,
// at most maxResp bytes.
func (c *Client) do(ctx context.Context, method, uri string, body []byte, maxResp int64) ([]byte, error) {
	counter, err := c.counter.Next()
	if err != nil {
		return nil, err
	}
	ms := uint64(c.now().UnixMilli())
	req, err := http.NewRequestWithContext(ctx, method, "http://sync"+uri, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderCounter, strconv.FormatUint(counter, 10))
	req.Header.Set(HeaderTime, strconv.FormatUint(ms, 10))
	req.Header.Set(HeaderMAC, Sign(c.key, method, uri, counter, ms, body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sync %s: %w", uri, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxResp+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("sync %s: %w", uri, err)
	case int64(len(out)) > maxResp:
		return nil, fmt.Errorf("sync %s: answer larger than %d bytes", uri, maxResp)
	case resp.StatusCode == http.StatusConflict:
		return nil, ErrCounter
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("sync %s: status %d", uri, resp.StatusCode)
	}
	return out, nil
}

// Pulled is one inbox entry as core received it, with the identity core
// gave it.
type Pulled struct {
	Hash  string
	Bytes []byte
}

// Inbox pulls up to max entries.
func (c *Client) Inbox(ctx context.Context, max int) ([]Pulled, error) {
	if max < 1 || max > MaxEntries {
		return nil, errors.New("max outside 1..100")
	}
	b, err := c.do(ctx, http.MethodGet, "/sync/inbox?max="+strconv.Itoa(max), nil, maxInbox)
	if err != nil {
		return nil, err
	}
	return decodeInbox(b, max)
}

// decodeInbox checks an inbox answer: the format, at most max entries,
// each at most MaxEntry bytes. Entries are hashed here; their content is
// checked by ParseEntry.
func decodeInbox(b []byte, max int) ([]Pulled, error) {
	var r InboxResponse
	if err := decodeStrict(b, &r); err != nil {
		return nil, fmt.Errorf("inbox: %w", err)
	}
	if r.V != Format {
		return nil, errors.New("inbox: unknown format")
	}
	if len(r.Entries) > max {
		return nil, errors.New("inbox: more entries than asked for")
	}
	out := make([]Pulled, 0, len(r.Entries))
	for _, e := range r.Entries {
		if len(e) > MaxEntry {
			return nil, errors.New("inbox: entry too large")
		}
		out = append(out, Pulled{Hash: Hash([]byte(e)), Bytes: []byte(e)})
	}
	return out, nil
}

// Ack acknowledges entries by the hashes core computed.
func (c *Client) Ack(ctx context.Context, hashes []string) error {
	if len(hashes) > maxAckHashes {
		return errors.New("too many hashes")
	}
	b, err := json.Marshal(Ack{V: Format, Hashes: append([]string{}, hashes...)})
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, "/sync/ack", b, maxSmallResp)
	return err
}

// Push sends a summary or one tenant's data; it is checked like the api
// checks it before it is sent.
func (c *Client) Push(ctx context.Context, p *Public) error {
	p.V = Format
	if err := p.check(); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if len(b) > maxBodyTenant {
		return errors.New("push too large")
	}
	_, err = c.do(ctx, http.MethodPut, "/sync/public", b, maxSmallResp)
	return err
}

// PushSummary sends the summary and returns the tenants the api holds no
// data for. A name that was not in the summary, or a malformed answer, is
// an error.
func (c *Client) PushSummary(ctx context.Context, p *Public) ([]string, error) {
	if p.Kind != "summary" {
		return nil, errors.New("not a summary")
	}
	p.V = Format
	if err := p.check(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	out, err := c.do(ctx, http.MethodPut, "/sync/public", b, maxSmallResp)
	if err != nil {
		return nil, err
	}
	return decodeSummaryReply(out, p)
}

func decodeSummaryReply(b []byte, p *Public) ([]string, error) {
	var r SummaryReply
	if err := decodeStrict(b, &r); err != nil || r.V != Format || r.NoData == nil || len(r.NoData) > len(p.Tenants) {
		return nil, errors.New("summary: malformed answer")
	}
	in := make(map[string]bool, len(p.Tenants))
	for _, t := range p.Tenants {
		in[t.Name] = true
	}
	for _, n := range r.NoData {
		if !in[n] {
			return nil, errors.New("summary: answer names an unknown tenant")
		}
		delete(in, n) // each name once
	}
	return r.NoData, nil
}

// GetVersion asks for the api's version and commit.
func (c *Client) GetVersion(ctx context.Context) (*Version, error) {
	b, err := c.do(ctx, http.MethodGet, "/sync/version", nil, maxSmallResp)
	if err != nil {
		return nil, err
	}
	var v Version
	if err := decodeStrict(b, &v); err != nil || v.V != Format {
		return nil, errors.New("version: malformed answer")
	}
	return &v, nil
}

// GetStatus asks for the api's own counters (shown, used for nothing else).
func (c *Client) GetStatus(ctx context.Context) (*Status, error) {
	b, err := c.do(ctx, http.MethodGet, "/sync/status", nil, maxSmallResp)
	if err != nil {
		return nil, err
	}
	var s Status
	if err := decodeStrict(b, &s); err != nil || s.V != Format {
		return nil, errors.New("status: malformed answer")
	}
	for k := range s.Rejections {
		if !slices.Contains(RejectKinds, k) {
			return nil, errors.New("status: malformed answer")
		}
	}
	return &s, nil
}
