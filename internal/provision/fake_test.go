// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// fakeRadicale is the part of Radicale 3.5.3 the helper uses: htpasswd
// auth read from the users file at every login (bcrypt or plain, as
// autodetect does; only plain when plain is set), the six rules of
// examples/radicale/rights, principal collections made at the first
// login, PROPFIND depth 0, MKCALENDAR, PUT/GET/DELETE of items with
// If-None-Match and If-Match.
type fakeRadicale struct {
	t     *testing.T
	users string // the users file
	mu    sync.Mutex
	colls map[string]bool   // "u/calendar"
	items map[string]string // "u/calendar/x.ics" → ETag
	data  map[string]string // "u/calendar/x.ics" → its body
	n     int
	plain bool // htpasswd_encryption = plain
	// noBcrypt: autodetect started without a bcrypt line; a bcrypt line
	// then answers 500 (Radicale 3.5.3).
	noBcrypt bool
	open     bool // any password works (not htpasswd)
	// rights replaces the rule result when it returns ok.
	rights func(user, coll string) (string, bool)
	// fail answers a request with this status when it returns one.
	fail func(method, path, user string) int
	// listFail is the status of every depth-1 PROPFIND (a listing), when set.
	listFail int
	// listDelay delays every listing.
	listDelay time.Duration
	srv       *httptest.Server
	reqs      []string // "user METHOD path depth" of every authenticated request
}

func newFake(t *testing.T, users string) *fakeRadicale {
	f := &fakeRadicale{t: t, users: users, colls: map[string]bool{}, items: map[string]string{}, data: map[string]string{}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

var svcRe = regexp.MustCompile(`^svc_(.+)$`)

// rule gives the rights of the shipped rights file (first match wins).
func (f *fakeRadicale) rule(user, coll string) string {
	if f.rights != nil {
		if r, ok := f.rights(user, coll); ok {
			return r
		}
	}
	if m := svcRe.FindStringSubmatch(user); m != nil {
		switch {
		case coll == m[1]+"/calendar":
			return "r"
		case coll == m[1]+"/bookings" || strings.HasPrefix(coll, m[1]+"/bookings/"):
			return "rw"
		}
		return ""
	}
	switch {
	case coll == "":
		return "R"
	case coll == user:
		return "RW"
	case strings.HasPrefix(coll, user+"/") && !strings.Contains(coll[len(user)+1:], "/"):
		return "rw"
	}
	return ""
}

// auth gives the user, or the status of a failed login.
func (f *fakeRadicale) auth(r *http.Request) (string, int) {
	u, p, ok := r.BasicAuth()
	if !ok {
		return "", http.StatusUnauthorized
	}
	b, err := os.ReadFile(f.users)
	if err != nil {
		return "", http.StatusUnauthorized
	}
	for _, l := range strings.Split(string(b), "\n") {
		login, hash, ok := strings.Cut(l, ":")
		if !ok || login != u || l[0] == '#' {
			continue
		}
		switch {
		case f.open:
			return u, 0
		case strings.HasPrefix(hash, "$2") && f.noBcrypt:
			return "", http.StatusInternalServerError
		case strings.HasPrefix(hash, "$2") && !f.plain:
			if bcrypt.CompareHashAndPassword([]byte(hash), []byte(p)) == nil {
				return u, 0
			}
		case hash == p:
			return u, 0
		}
		return "", http.StatusUnauthorized
	}
	return "", http.StatusUnauthorized
}

func (f *fakeRadicale) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	user, code := f.auth(r)
	if user == "" {
		w.WriteHeader(code)
		return
	}
	path, err := url.PathUnescape(strings.Trim(r.URL.EscapedPath(), "/"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, user+" "+r.Method+" "+path+" "+r.Header.Get("Depth"))
	if !strings.HasPrefix(user, "svc_") && strings.Contains(f.rule(user, user), "W") {
		f.colls[user] = true // the principal, at the first login
	}
	if f.fail != nil {
		if code := f.fail(r.Method, path, user); code != 0 {
			w.WriteHeader(code)
			return
		}
	}
	coll, name := path, ""
	if strings.HasSuffix(path, ".ics") {
		i := strings.LastIndex(path, "/")
		coll, name = path[:i], path[i+1:]
	}
	rights := f.rule(user, coll)
	read, write := strings.ContainsAny(rights, "rR"), strings.Contains(rights, "w")
	switch r.Method {
	case "PROPFIND":
		switch {
		case !read:
			w.WriteHeader(http.StatusForbidden)
		case read && f.listFail != 0 && r.Header.Get("Depth") == "1":
			w.WriteHeader(f.listFail)
		case f.colls[coll] && r.Header.Get("Depth") == "1": // a listing: the collection and its items
			time.Sleep(f.listDelay)
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0"?><multistatus xmlns="DAV:"><response><href>/%s/</href></response>`, coll)
			for p := range f.items {
				if strings.HasPrefix(p, coll+"/") {
					fmt.Fprintf(w, `<response><href>/%s</href></response>`, p)
				}
			}
			fmt.Fprint(w, `</multistatus>`)
		case f.colls[coll]:
			w.WriteHeader(http.StatusMultiStatus)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	case "MKCALENDAR":
		parent := coll[:max(strings.LastIndex(coll, "/"), 0)]
		switch {
		case !write:
			w.WriteHeader(http.StatusForbidden)
		case f.colls[coll] || !f.colls[parent]:
			w.WriteHeader(http.StatusConflict)
		default:
			f.colls[coll] = true
			w.WriteHeader(http.StatusCreated)
		}
	case http.MethodPut:
		switch {
		case !write:
			w.WriteHeader(http.StatusForbidden)
		case !f.colls[coll]:
			w.WriteHeader(http.StatusConflict)
		case r.Header.Get("If-None-Match") == "*" && f.items[path] != "":
			w.Header().Set("ETag", f.items[path]) // a server may name the old item's ETag
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			f.n++
			f.items[path] = fmt.Sprintf(`"e%d"`, f.n)
			f.data[path] = string(body)
			w.Header().Set("ETag", f.items[path])
			w.WriteHeader(http.StatusCreated)
		}
	case http.MethodGet:
		switch {
		case !read:
			w.WriteHeader(http.StatusForbidden)
		case f.items[path] == "":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Header().Set("ETag", f.items[path])
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, f.data[path])
		}
	case http.MethodDelete:
		switch {
		case !write:
			w.WriteHeader(http.StatusForbidden)
		case f.items[path] == "":
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("If-Match") != f.items[path]:
			w.WriteHeader(http.StatusPreconditionFailed)
		default:
			delete(f.items, path)
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
	_ = name
}

func (f *fakeRadicale) has(coll string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.colls[coll]
}

func (f *fakeRadicale) itemCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.items)
}
