// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `anarchy check` against a real Radicale with the shipped rights file
// (#22): it passes and leaves nothing behind. scripts/radicale-test.sh
// (make radicale) starts Radicale and sets the two variables; without them
// the test is skipped. Its own synthetic tenant shares no collection with
// the other packages' tests.
const checkTenant = "dora-h5j7k9"

func radicaleDo(t *testing.T, method, url, user, pw, body string, hdr ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(user, pw)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(b)
}

func TestRadicaleCheck(t *testing.T) {
	base, pw := os.Getenv("ANARCHY_RADICALE_URL"), os.Getenv("ANARCHY_RADICALE_PASSWORD")
	if base == "" || pw == "" {
		t.Skip("no Radicale (run make radicale)")
	}
	svc := "svc_" + checkTenant
	coll := base + "/" + checkTenant + "/bookings/"
	// The tenant makes its calendar (and so its home), the service user its
	// bookings collection (design 3.17, rule 2).
	if code, _ := radicaleDo(t, "MKCALENDAR", base+"/"+checkTenant+"/calendar/", checkTenant, pw, ""); code != http.StatusCreated {
		t.Fatalf("MKCALENDAR calendar as %s: %d", checkTenant, code)
	}
	if code, _ := radicaleDo(t, "MKCALENDAR", coll, svc, pw, ""); code != http.StatusCreated {
		t.Fatalf("MKCALENDAR bookings as %s: %d", svc, code)
	}

	etc, creds, _ := coreEnv(t)
	p := filepath.Join(etc, "anarchy.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := strings.Replace(string(b), `url = "http://127.0.0.1:1"`, `url = "`+base+`"`, 1)
	if err := os.WriteFile(p, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
	const old = "anna-k7q2x9" // coreEnv's tenant
	if err := os.Rename(filepath.Join(etc, "tenants", old+".toml"), filepath.Join(etc, "tenants", checkTenant+".toml")); err != nil {
		t.Fatal(err)
	}
	listTenants(t, etc, checkTenant)
	if err := os.Remove(filepath.Join(creds, "radicale_svc_"+old)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(creds, "radicale_"+svc), []byte(pw+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for i := range 2 { // twice: the second run finds the first one's state
		var out, errb bytes.Buffer
		if code := run([]string{"check"}, &out, &errb); code != exitOK {
			t.Fatalf("run %d: exit %d, stdout %q, stderr %q", i, code, out.String(), errb.String())
		}
	}
	code, body := radicaleDo(t, "PROPFIND", coll, svc, pw, "", "Depth", "1")
	if code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND: %d", code)
	}
	if n := strings.Count(body, "<response>") + strings.Count(body, "<D:response>"); n != 1 {
		t.Errorf("bookings holds %d entries after check, want only the collection: %s", n, body)
	}
}
