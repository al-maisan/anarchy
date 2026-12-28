// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// maxListing caps the answer of Count: about 100,000 items.
const maxListing = 32 << 20

// SizeGuideline is the size of a busy calendar (items) above which a read
// can pass its cap while a phone syncs (design 3.17). Not enforced: warm,
// anarchy check and tenant add --existing-user print the calendars above
// it.
const SizeGuideline = 2000

// WithLimit is a copy of the client with another call cap (warm reads a
// cold collection for up to 15 minutes, design 3.17).
func (c *Client) WithLimit(d time.Duration) *Client {
	n := *c
	n.limit = d
	return &n
}

const propfindEtag = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`

// Count lists a collection (PROPFIND, depth 1) and returns how many items
// it holds. To answer, Radicale reads every item, which fills its cache
// (design 3.17: warm). The answer is capped in size, depth and count.
func (c *Client) Count(ctx context.Context, segs []string) (int, error) {
	target, err := c.segURL(segs, true)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", target, strings.NewReader(propfindEtag))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	code, _, b, err := c.call(ctx, req, maxListing)
	switch {
	case err != nil:
		return 0, err
	case code != http.StatusMultiStatus:
		return 0, fmt.Errorf("caldav: PROPFIND status %d", code)
	}
	n, err := countItems(b)
	if err != nil {
		return 0, dataErr(err)
	}
	return n, nil
}

// countItems counts the responses of a multistatus whose href does not
// end in "/": the items, not the collection itself.
func countItems(b []byte) (int, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	depth, n := 0, 0
	var href *strings.Builder
	inResponse, inHref := false, false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, errors.New("caldav: malformed XML")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMLDepth {
				return 0, errors.New("caldav: XML too deep")
			}
			switch {
			case t.Name.Space == "DAV:" && t.Name.Local == "response":
				if inResponse {
					return 0, errors.New("caldav: nested response")
				}
				inResponse, href = true, nil
			case t.Name.Space == "DAV:" && t.Name.Local == "href" && inResponse:
				if href != nil {
					return 0, errors.New("caldav: a response with two hrefs")
				}
				href, inHref = &strings.Builder{}, true
			}
		case xml.EndElement:
			depth--
			if t.Name.Space == "DAV:" && t.Name.Local == "href" {
				inHref = false
			}
			if t.Name.Space == "DAV:" && t.Name.Local == "response" {
				if href == nil || href.Len() == 0 {
					return 0, errors.New("caldav: a response without an href")
				}
				if !strings.HasSuffix(strings.TrimSpace(href.String()), "/") {
					n++
					if n > maxObjects*5 {
						return 0, errors.New("caldav: too many items")
					}
				}
				inResponse, href = false, nil
			}
		case xml.CharData:
			if inHref {
				if href.Len()+len(t) > 4096 {
					return 0, errors.New("caldav: href too long")
				}
				href.Write(t)
			}
		}
	}
	return n, nil // the decoder refuses an unclosed element
}
