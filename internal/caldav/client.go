// SPDX-License-Identifier: AGPL-3.0-or-later

// Package caldav is anarchy-core's client of the local Radicale: one
// REPORT (calendar-query with a time range and server-side expand) per
// collection, and a small parser for the parts of the answer that busy
// times need (design 3.5 step 1, 3.12, 4). The server is not trusted:
// every answer is capped in size, depth and count.
package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Caps of one answer (design 3.12, 3.16).
const (
	Deadline    = 4 * time.Second
	maxAnswer   = 2 << 20
	maxXMLDepth = 16
	maxEvents   = 50000
	maxObjects  = 20000
)

// Errors a run tells apart (design 3.16). ErrCut: a call was cut at its
// cap (Deadline) while the caller's context was still live: a cold cache
// or a busy Radicale, not the tenant's fault by itself. ErrData: an answer
// broke a parse rule or a cap: the tenant's calendar data is at fault.
// Every other error (no connection, a status, the caller's deadline) is
// neither.
var (
	ErrCut  = errors.New("caldav: call cut at its cap")
	ErrData = errors.New("caldav: the calendar data breaks a rule")
)

func dataErr(err error) error { return fmt.Errorf("%w: %w", ErrData, err) }

// Client talks to one Radicale as one service user.
type Client struct {
	base       *url.URL
	user, pass string
	hc         *http.Client
	limit      time.Duration // the call cap
}

// NewClient checks the URL (https, or http to a loopback address).
func NewClient(rawURL, user, pass string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("caldav: bad URL")
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("caldav: want https, or http to a loopback address")
	}
	if user == "" || pass == "" {
		return nil, errors.New("caldav: no credentials")
	}
	return &Client{base: u, user: user, pass: pass, limit: Deadline, hc: &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 16 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

var segmentRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,63}$`)

// collectionURL builds <base>/<a>/<b>/ from a collection path such as
// "anna-k7q2x9/calendar"; every segment is checked, so no path trick works.
func (c *Client) collectionURL(collection string) (string, error) {
	parts := strings.Split(collection, "/")
	if len(parts) < 2 || len(parts) > 4 {
		return "", errors.New("caldav: bad collection path")
	}
	for _, p := range parts {
		if !segmentRe.MatchString(p) {
			return "", errors.New("caldav: bad collection path")
		}
	}
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + collection + "/"
	return u.String(), nil
}

const queryTmpl = `<?xml version="1.0" encoding="utf-8"?>
<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
<D:prop><C:calendar-data><C:expand start="%[1]s" end="%[2]s"/></C:calendar-data></D:prop>
<C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range start="%[1]s" end="%[2]s"/></C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`

// Query returns the event instances of a collection that touch [from, to),
// expanded by the server.
func (c *Client) Query(ctx context.Context, collection string, from, to time.Time) ([]Event, error) {
	target, err := c.collectionURL(collection)
	if err != nil {
		return nil, err
	}
	const f = "20060102T150405Z"
	body := fmt.Sprintf(queryTmpl, from.UTC().Format(f), to.UTC().Format(f))
	req, err := http.NewRequestWithContext(ctx, "REPORT", target, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	code, _, b, err := c.call(ctx, req, maxAnswer)
	switch {
	case err != nil:
		return nil, err
	case code != http.StatusMultiStatus:
		return nil, fmt.Errorf("caldav: status %d", code)
	}
	evs, err := ParseMultistatus(b)
	if err != nil {
		return nil, dataErr(err)
	}
	return evs, nil
}

// call sends one request as the service user under the call cap (limit) and reads
// at most max bytes of the answer; the cap covers the body too. It returns
// status, ETag (empty when odd) and body.
func (c *Client) call(ctx context.Context, req *http.Request, max int) (int, string, []byte, error) {
	cctx, cancel := context.WithTimeout(ctx, c.limit)
	defer cancel()
	req = req.WithContext(cctx)
	req.SetBasicAuth(c.user, c.pass)
	cut := func(err error) error {
		if ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrCut, err)
		}
		return fmt.Errorf("caldav: %w", err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, "", nil, cut(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	switch {
	case err != nil:
		return 0, "", nil, cut(err)
	case len(b) > max:
		return 0, "", nil, dataErr(errors.New("caldav: answer too large"))
	}
	etag := resp.Header.Get("ETag")
	if etag != "" && !etagRe.MatchString(etag) {
		etag = "" // an odd ETag is never sent back in If-Match
	}
	return resp.StatusCode, etag, b, nil
}

// ParseMultistatus reads every calendar-data of a multistatus answer and
// parses its events. The XML is read token by token with a depth cap;
// Go's decoder expands no entities but the five predefined ones. It fails
// closed: every response must carry exactly one non-empty calendar-data,
// so an item the server could not read (a 404 propstat, an empty answer)
// is an error, not a free slot.
func ParseMultistatus(b []byte) ([]Event, error) {
	if len(b) > maxAnswer {
		return nil, errors.New("caldav: answer too large")
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	const caldavNS = "urn:ietf:params:xml:ns:caldav"
	depth, objects := 0, 0
	inResponse, dataInResponse := false, 0
	var events []Event
	var data *strings.Builder
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("caldav: malformed XML")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxXMLDepth {
				return nil, errors.New("caldav: XML too deep")
			}
			if t.Name.Space == "DAV:" && t.Name.Local == "response" {
				if inResponse {
					return nil, errors.New("caldav: nested response")
				}
				inResponse, dataInResponse = true, 0
			}
			if t.Name.Space == caldavNS && t.Name.Local == "calendar-data" {
				if data != nil || !inResponse {
					return nil, errors.New("caldav: calendar-data out of place")
				}
				data = &strings.Builder{}
			}
		case xml.EndElement:
			depth--
			if t.Name.Space == "DAV:" && t.Name.Local == "response" {
				if dataInResponse != 1 {
					return nil, errors.New("caldav: a response without exactly one calendar-data")
				}
				inResponse = false
			}
			if data != nil && t.Name.Space == caldavNS && t.Name.Local == "calendar-data" {
				if strings.TrimSpace(data.String()) == "" {
					return nil, errors.New("caldav: empty calendar-data")
				}
				dataInResponse++
				if objects++; objects > maxObjects {
					return nil, errors.New("caldav: too many objects")
				}
				evs, err := ParseCalendar(data.String())
				if err != nil {
					return nil, err
				}
				events = append(events, evs...)
				if len(events) > maxEvents {
					return nil, errors.New("caldav: too many events")
				}
				data = nil
			}
		case xml.CharData:
			if data != nil {
				if data.Len()+len(t) > maxObject {
					return nil, errors.New("ical: object too large")
				}
				data.Write(t)
			}
		}
	}
	if depth != 0 || data != nil {
		return nil, errors.New("caldav: malformed XML")
	}
	return events, nil
}
