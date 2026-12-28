// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// Request sends one request to a path made of segments, for the root
// helper's calls (design 3.17): the first login, the creation of
// collections and the live probe. Segments may be logins of the users
// file, so each is escaped, after a check that rules out every path trick:
// 1 to 128 printable ASCII characters, no / % or \, not starting with a
// dot. dir adds the trailing slash of a collection. It returns the status,
// the ETag (empty when the server sent none or an odd one) and the body.
func (c *Client) Request(ctx context.Context, method string, segs []string, dir bool, body string, hdr map[string]string) (int, string, string, error) {
	if len(body) > maxObject {
		return 0, "", "", errors.New("caldav: body too large")
	}
	target, err := c.segURL(segs, dir)
	if err != nil {
		return 0, "", "", err
	}
	return c.do(ctx, method, target, body, hdr)
}

// segURL is the URL of a path made of checked, escaped segments.
func (c *Client) segURL(segs []string, dir bool) (string, error) {
	if len(segs) == 0 || len(segs) > 4 {
		return "", errors.New("caldav: bad path")
	}
	path := strings.TrimSuffix(c.base.Path, "/")
	for _, s := range segs {
		if !safeSegment(s) {
			return "", errors.New("caldav: bad path")
		}
		path += "/" + url.PathEscape(s)
	}
	if dir {
		path += "/"
	}
	u := *c.base
	u.Path, u.RawPath = "", "" // RawPath carries the escaped form
	return u.String() + path, nil
}

func safeSegment(s string) bool {
	if s == "" || len(s) > 128 || s[0] == '.' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x21 || c > 0x7e || c == '/' || c == '%' || c == '\\' {
			return false
		}
	}
	return true
}
