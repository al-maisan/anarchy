// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Answers that the booking state machine tells apart (design 3.5 steps 1,
// 3 and 5): only a clean 404 is ErrNotFound, only a 412 is ErrPrecondition;
// anything else is an error that changes nothing.
var (
	ErrNotFound     = errors.New("caldav: not found")
	ErrPrecondition = errors.New("caldav: precondition failed")
)

// Object is one calendar object resource and its ETag.
type Object struct {
	Data string
	ETag string
}

var (
	objectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}\.ics$`)
	etagRe   = regexp.MustCompile(`^(W/)?"[\x21\x23-\x7e]{1,128}"$`)
)

func (c *Client) objectURL(collection, name string) (string, error) {
	if !objectRe.MatchString(name) {
		return "", errors.New("caldav: bad object name")
	}
	u, err := c.collectionURL(collection)
	if err != nil {
		return "", err
	}
	return u + name, nil
}

// do sends one request with the client's caps and returns status, ETag and
// at most maxObject bytes of body.
func (c *Client) do(ctx context.Context, method, target string, body string, hdr map[string]string) (int, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return 0, "", "", err
	}
	req.SetBasicAuth(c.user, c.pass)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, "", "", fmt.Errorf("caldav: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxObject+1))
	if err != nil {
		return 0, "", "", fmt.Errorf("caldav: %w", err)
	}
	if len(b) > maxObject {
		return 0, "", "", errors.New("caldav: answer too large")
	}
	etag := resp.Header.Get("ETag")
	if etag != "" && !etagRe.MatchString(etag) {
		etag = "" // an odd ETag is never sent back in If-Match
	}
	return resp.StatusCode, etag, string(b), nil
}

// Get reads one object. A 404 is ErrNotFound; any other status but 200,
// and an answer without a valid ETag, is an error.
func (c *Client) Get(ctx context.Context, collection, name string) (*Object, error) {
	target, err := c.objectURL(collection, name)
	if err != nil {
		return nil, err
	}
	code, etag, body, err := c.do(ctx, http.MethodGet, target, "", nil)
	switch {
	case err != nil:
		return nil, err
	case code == http.StatusNotFound:
		return nil, ErrNotFound
	case code != http.StatusOK:
		return nil, fmt.Errorf("caldav: GET status %d", code)
	}
	if etag == "" { // without an ETag the object could never be updated or deleted
		return nil, errors.New("caldav: GET without a usable ETag")
	}
	return &Object{Data: body, ETag: etag}, nil
}

// Put writes one object: with ifMatch "" only if none exists yet
// (If-None-Match: *), else only if its ETag is still ifMatch (If-Match).
// A 412 is ErrPrecondition. It returns the new ETag if the server sent one.
func (c *Client) Put(ctx context.Context, collection, name, data, ifMatch string) (string, error) {
	target, err := c.objectURL(collection, name)
	if err != nil {
		return "", err
	}
	if len(data) > maxObject {
		return "", errors.New("caldav: object too large")
	}
	h := map[string]string{"Content-Type": "text/calendar; charset=utf-8"}
	if ifMatch == "" {
		h["If-None-Match"] = "*"
	} else if etagRe.MatchString(ifMatch) {
		h["If-Match"] = ifMatch
	} else {
		return "", errors.New("caldav: bad ETag")
	}
	code, etag, _, err := c.do(ctx, http.MethodPut, target, data, h)
	switch {
	case err != nil:
		return "", err
	case code == http.StatusPreconditionFailed:
		return "", ErrPrecondition
	case code != http.StatusCreated && code != http.StatusNoContent && code != http.StatusOK:
		return "", fmt.Errorf("caldav: PUT status %d", code)
	}
	return etag, nil
}

// Delete removes one object if its ETag is still ifMatch. A 404 is
// ErrNotFound, a 412 ErrPrecondition.
func (c *Client) Delete(ctx context.Context, collection, name, ifMatch string) error {
	target, err := c.objectURL(collection, name)
	if err != nil {
		return err
	}
	if !etagRe.MatchString(ifMatch) {
		return errors.New("caldav: bad ETag")
	}
	code, _, _, err := c.do(ctx, http.MethodDelete, target, "", map[string]string{"If-Match": ifMatch})
	switch {
	case err != nil:
		return err
	case code == http.StatusNotFound:
		return ErrNotFound
	case code == http.StatusPreconditionFailed:
		return ErrPrecondition
	case code != http.StatusNoContent && code != http.StatusOK:
		return fmt.Errorf("caldav: DELETE status %d", code)
	}
	return nil
}
