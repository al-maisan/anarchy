// SPDX-License-Identifier: AGPL-3.0-or-later

// Package web holds the tests of the static web app (design 3.2, 3.15):
// the vendored files are the recorded ones, the pages load nothing inline
// and nothing from another origin, and the app's own scripts use no HTML
// sink.
package web

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

type vendored struct {
	Packages []struct {
		Name, Version, Licence, Tarball, Integrity, Dir string
		Files                                           map[string]struct{ From, SHA384 string }
	}
	Bundled []struct {
		Name, Version, Licence, BundledIn, Tarball, Integrity, LicenceFile string
	}
}

func readVendored(t *testing.T) *vendored {
	t.Helper()
	b, err := os.ReadFile("vendor.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vendored
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		t.Fatalf("vendor.json: %v", err)
	}
	return &v
}

func sri(b []byte) string {
	h := sha512.Sum384(b)
	return "sha384-" + base64.StdEncoding.EncodeToString(h[:])
}

// hashes returns the recorded SRI hash of every vendored file, by URL path.
func hashes(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, p := range readVendored(t).Packages {
		for f, d := range p.Files {
			m["/_/vendor/"+p.Dir+"/"+f] = d.SHA384
		}
	}
	return m
}

// checkVendored compares the files under dir with the record; it returns
// every difference.
func checkVendored(dir string, v *vendored) []string {
	var bad []string
	seen := map[string]bool{}
	for _, p := range v.Packages {
		if p.Licence != "MIT" {
			bad = append(bad, p.Name+": licence "+p.Licence+" is not on the list")
		}
		if p.Dir != p.Name+"-"+p.Version {
			bad = append(bad, p.Name+": directory "+p.Dir+" does not name the version")
		}
		lic := false
		for f, d := range p.Files {
			rel := p.Dir + "/" + f
			seen[rel] = true
			lic = lic || strings.HasPrefix(f, "LICENSE")
			b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				bad = append(bad, rel+": missing")
			} else if sri(b) != d.SHA384 {
				bad = append(bad, rel+": changed")
			}
		}
		if !lic {
			bad = append(bad, p.Name+": no LICENSE file")
		}
	}
	filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			bad = append(bad, err.Error())
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if !e.IsDir() && !seen[filepath.ToSlash(rel)] {
			bad = append(bad, filepath.ToSlash(rel)+": not recorded")
		}
		return nil
	})
	for _, b := range v.Bundled {
		if b.Licence != "MIT" {
			bad = append(bad, b.Name+": licence "+b.Licence+" is not on the list")
		}
	}
	sort.Strings(bad)
	return bad
}

// The vendored files are exactly the recorded ones: a changed, missing or
// extra file fails.
func TestVendored(t *testing.T) {
	v := readVendored(t)
	if bad := checkVendored("_/vendor", v); len(bad) > 0 {
		t.Fatalf("vendored files differ from vendor.json:\n%s", strings.Join(bad, "\n"))
	}
	// The check itself: a copy with one changed byte, one extra file and
	// one missing file gives exactly those three findings.
	tmp := t.TempDir()
	if err := os.CopyFS(tmp, os.DirFS("_/vendor")); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(tmp, "altcha-3.9.0", "pbkdf2.js")
	b, _ := os.ReadFile(f)
	b[len(b)/2] ^= 1
	os.WriteFile(f, b, 0o644)
	os.WriteFile(filepath.Join(tmp, "altcha-3.9.0", "extra.js"), []byte("x"), 0o644)
	os.Remove(filepath.Join(tmp, "fullcalendar-7.2.0", "skeleton.css"))
	want := []string{"altcha-3.9.0/extra.js: not recorded", "altcha-3.9.0/pbkdf2.js: changed", "fullcalendar-7.2.0/skeleton.css: missing"}
	if got := checkVendored(tmp, v); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("check on a changed copy:\n got %q\nwant %q", got, want)
	}
}

// The notices file holds every licence text, of the vendored packages and
// of the ones bundled inside them.
func TestLicences(t *testing.T) {
	notes, err := os.ReadFile("_/licences.txt")
	if err != nil {
		t.Fatal(err)
	}
	v := readVendored(t)
	for _, p := range v.Packages {
		for f := range p.Files {
			if strings.HasPrefix(f, "LICENSE") {
				b, _ := os.ReadFile(filepath.Join("_/vendor", p.Dir, f))
				if !strings.Contains(string(notes), strings.TrimSpace(string(b))) {
					t.Errorf("licences.txt lacks the licence of %s", p.Name)
				}
			}
		}
		if !strings.Contains(string(notes), p.Name+" "+p.Version+" (") {
			t.Errorf("licences.txt does not name %s %s", p.Name, p.Version)
		}
	}
	for _, b := range v.Bundled {
		if !strings.Contains(string(notes), b.Name+" "+b.Version+" ("+b.Licence+"), bundled in "+b.BundledIn) {
			t.Errorf("licences.txt does not name %s %s", b.Name, b.Version)
		}
	}
}

var (
	tokenRe = regexp.MustCompile(`^(?:<!--[^>]*-->|<!DOCTYPE html>|<(/?)([a-z][a-z0-9-]*)((?:\s+[a-z-]+(?:="[^"<>]*")?)*)\s*>)`)
	attrRe  = regexp.MustCompile(`([a-z-]+)(?:="([^"<>]*)")?`)
)

type tag struct {
	name  string
	close bool
	attrs map[string]string
	end   int // offset after the tag
}

// tags reads every tag of a page; it refuses anything it does not know, so
// odd markup cannot hide an inline script.
func tags(page string) ([]tag, error) {
	var out []tag
	for i := 0; i < len(page); {
		j := strings.IndexByte(page[i:], '<')
		if j < 0 {
			break
		}
		i += j
		m := tokenRe.FindStringSubmatch(page[i:])
		if m == nil {
			return nil, fmt.Errorf("unknown markup at offset %d", i)
		}
		i += len(m[0])
		if m[2] == "" {
			continue
		}
		t := tag{name: m[2], close: m[1] == "/", attrs: map[string]string{}, end: i}
		for _, a := range attrRe.FindAllStringSubmatch(m[3], -1) {
			if _, dup := t.attrs[a[1]]; dup {
				return nil, fmt.Errorf("<%s>: attribute %s twice", t.name, a[1])
			}
			t.attrs[a[1]] = a[2]
		}
		out = append(out, t)
	}
	return out, nil
}

// checkPage returns what a page breaks of the rules of design 3.15.
func checkPage(page string, sums map[string]string) []string {
	ts, err := tags(page)
	if err != nil {
		return []string{err.Error()}
	}
	var bad []string
	robots := false
	for k, t := range ts {
		if t.close {
			continue
		}
		for a, v := range t.attrs {
			if strings.HasPrefix(a, "on") || a == "style" || a == "srcdoc" || strings.Contains(strings.ToLower(v), "javascript:") {
				bad = append(bad, fmt.Sprintf("<%s %s>: not allowed", t.name, a))
			}
		}
		switch t.name {
		case "style", "iframe", "object", "embed", "base", "img", "frame":
			bad = append(bad, "<"+t.name+">: not allowed")
		case "meta":
			if t.attrs["http-equiv"] != "" {
				bad = append(bad, "<meta http-equiv>: not allowed")
			}
			robots = robots || t.attrs["name"] == "robots" && t.attrs["content"] == "noindex, nofollow"
		case "script":
			if k+1 >= len(ts) || ts[k+1].name != "script" || !ts[k+1].close || strings.TrimSpace(page[t.end:strings.Index(page[t.end:], "<")+t.end]) != "" {
				bad = append(bad, "<script>: inline content")
			}
			if _, ok := t.attrs["defer"]; !ok {
				bad = append(bad, "<script "+t.attrs["src"]+">: not deferred (order of design 3.15)")
			}
			bad = append(bad, checkAsset(t, "src", sums)...)
		case "link":
			if t.attrs["rel"] == "icon" && t.attrs["href"] == "data:," && len(t.attrs) == 2 {
				continue // no icon: the browser asks for none
			}
			if t.attrs["rel"] != "stylesheet" {
				bad = append(bad, "<link rel="+t.attrs["rel"]+">: not allowed")
			}
			bad = append(bad, checkAsset(t, "href", sums)...)
		case "a":
			if h := t.attrs["href"]; !strings.HasPrefix(h, "/_/") && h != "https://github.com/al-maisan/anarchy" {
				bad = append(bad, "<a href="+h+">: not allowed")
			}
		}
	}
	if !robots {
		bad = append(bad, "no robots meta tag")
	}
	return bad
}

// checkAsset: every script and stylesheet is a file of the app; a vendored
// one carries its recorded hash.
func checkAsset(t tag, attr string, sums map[string]string) []string {
	u := t.attrs[attr]
	if !regexp.MustCompile(`^/_/[a-z0-9./-]+\.(js|css)$`).MatchString(u) || strings.Contains(u, "..") {
		return []string{"<" + t.name + " " + attr + "=" + u + ">: not a file of the app"}
	}
	want, vendor := sums[u]
	if got := t.attrs["integrity"]; vendor && got != want {
		return []string{"<" + t.name + " " + u + ">: integrity " + got + ", recorded " + want}
	} else if !vendor && strings.HasPrefix(u, "/_/vendor/") {
		return []string{"<" + t.name + " " + u + ">: vendored file not recorded"}
	}
	if _, err := os.Stat(strings.TrimPrefix(u, "/")); err != nil {
		return []string{"<" + t.name + " " + u + ">: no such file"}
	}
	return nil
}

func TestPages(t *testing.T) {
	sums := hashes(t)
	pages, _ := filepath.Glob("*.html")
	if len(pages) != 2 {
		t.Fatalf("pages: %v", pages)
	}
	for _, p := range pages {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if bad := checkPage(string(b), sums); len(bad) > 0 {
			t.Errorf("%s:\n%s", p, strings.Join(bad, "\n"))
		}
		// tt.js (the Trusted Types policy) comes first, then ALTCHA.
		s := string(b)
		if i, j := strings.Index(s, `<script src="/_/tt.js"`), strings.Index(s, `<script src="/_/vendor/altcha-3.9.0/altcha.js"`); i < 0 || j < 0 || i > j || strings.Index(s, "<script") != i {
			t.Errorf("%s: tt.js is not the first script before altcha.js", p)
		}
	}
	// Each rule, with the page it refuses.
	ok := `<!DOCTYPE html><meta name="robots" content="noindex, nofollow">`
	alt := `<script src="/_/vendor/altcha-3.9.0/altcha.js" integrity="` + sums["/_/vendor/altcha-3.9.0/altcha.js"] + `" defer></script>`
	for _, c := range []struct{ page, want string }{
		{ok + alt, ""},
		{ok + `<script defer>alert(1)</script>`, "<script>: inline content"},
		{ok + `<script src="/_/app.js" defer>x</script>`, "<script>: inline content"},
		{ok + `<script src="/_/app.js"></script>`, "not deferred"},
		{ok + `<script src="https://cdn.example.org/x.js" defer></script>`, "not a file of the app"},
		{ok + `<script src="//cdn.example.org/x.js" defer></script>`, "not a file of the app"},
		{ok + `<script src="/_/../x.js" defer></script>`, "not a file of the app"},
		{ok + `<script src="/_/vendor/altcha-3.9.0/altcha.js" defer></script>`, "integrity"},
		{ok + `<script src="/_/vendor/altcha-3.9.0/altcha.js" integrity="sha384-x" defer></script>`, "integrity"},
		{ok + `<script src="/_/vendor/x/y.js" defer></script>`, "vendored file not recorded"},
		{ok + `<style>p{}</style>`, "<style>: not allowed"},
		{ok + `<p style="color:red">`, "<p style>: not allowed"},
		{ok + `<p onclick="x()">`, "<p onclick>: not allowed"},
		{ok + `<a href="javascript:x()">`, "not allowed"},
		{ok + `<a href="https://evil.example.org/">`, "not allowed"},
		{ok + `<link rel="preload" href="/_/app.css">`, "<link rel=preload>: not allowed"},
		{ok + `<link rel="icon" href="data:,">`, ""},
		{ok + `<link rel="icon" href="https://evil.example.org/i.png">`, "<link rel=icon>: not allowed"},
		{ok + `<link rel="stylesheet" href="https://cdn.example.org/x.css">`, "not a file of the app"},
		{ok + `<img src="x.png">`, "<img>: not allowed"},
		{ok + `<iframe src="/">`, "<iframe>: not allowed"},
		{ok + `<meta http-equiv="refresh" content="0">`, "<meta http-equiv>: not allowed"},
		{ok + `<p ONCLICK="x()">`, "unknown markup"},
		{ok + `<p onclick='x()'>`, "unknown markup"},
		{ok + `<p a="1" a="2">`, "attribute a twice"},
		{`<!DOCTYPE html>`, "no robots meta tag"},
	} {
		bad := checkPage(c.page, sums)
		got := strings.Join(bad, "; ")
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("page %q: got %q, want %q", c.page, got, c.want)
		}
	}
}

// The app's own scripts use no HTML or code sink, and every text key they
// name is in the strings file.
func TestScripts(t *testing.T) {
	sinks := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(|Function\(|setTimeout\(\s*["'\x60]|setInterval\(|import\(|createHTML|\.src\s*=|srcdoc|localStorage|sessionStorage|document\.cookie|postMessage|window\.open|location\.(?:href|assign|replace)\s*[=(]`)
	strs, err := os.ReadFile("_/strings.js")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\t([a-zA-Z]+): "`).FindAllStringSubmatch(string(strs), -1) {
		keys[m[1]] = true
	}
	files, _ := filepath.Glob("_/*.js")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if m := sinks.FindString(string(b)); m != "" {
			t.Errorf("%s: uses %s", f, m)
		}
		for _, m := range regexp.MustCompile(`say\([^,]+, "([a-zA-Z]+)"|STRINGS\.([a-zA-Z]+)`).FindAllStringSubmatch(string(b), -1) {
			if k := m[1] + m[2]; !keys[k] {
				t.Errorf("%s: text %q is not in strings.js", f, k)
			}
		}
	}
	for _, r := range []string{"confirm", "cancel", "nomail", "reschedule"} { // keys made from the route
		for _, s := range []string{"Title", "Button"} {
			if !keys[r+s] {
				t.Errorf("strings.js lacks %s%s", r, s)
			}
		}
	}
}
