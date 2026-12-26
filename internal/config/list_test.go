// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sampleList() *TenantList {
	l := listOf("anna-k7q2x9", "ben-p3m8w2")
	l.Tenants = append(l.Tenants, ListEntry{Name: "op-x1y2z3", Status: StatusAdding, RadicaleUser: "operator_1", BusyCollection: "operator_1/Work.cal"})
	l.Deleted = []string{"old-a1b2c3"}
	return l
}

func TestTenantListRoundTrip(t *testing.T) {
	b, err := sampleList().Marshal()
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseTenantList(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if e := l.Entry("op-x1y2z3"); e == nil || e.RadicaleUser != "operator_1" || e.AccountManaged || l.Entry("nobody-a1b2c3") != nil {
		t.Errorf("entry %+v", e)
	}
	again, _ := l.Marshal()
	if string(again) != string(b) {
		t.Errorf("not stable:\n%s\n%s", b, again)
	}
	// Order of the input does not matter to Marshal: it sorts.
	r := sampleList()
	r.Tenants[0], r.Tenants[2] = r.Tenants[2], r.Tenants[0]
	if b2, _ := r.Marshal(); string(b2) != string(b) {
		t.Error("Marshal does not sort")
	}
	empty, _ := (&TenantList{V: 1}).Marshal()
	if string(empty) != "{\n  \"v\": 1,\n  \"tenants\": [],\n  \"deleted\": []\n}\n" {
		t.Errorf("empty list: %q", empty)
	}
}

// Every rule of the list, each with the error it must give.
func TestTenantListRules(t *testing.T) {
	cases := map[string]struct {
		edit func(l *TenantList)
		want string
	}{
		"version 0": {func(l *TenantList) { l.V = 0 }, "want 1"},
		"version 2": {func(l *TenantList) { l.V = 2 }, "want 1"},
		"bad name":  {func(l *TenantList) { l.Tenants[0].Name = "Anna-k7q2x9" }, "not a tenant name"},
		"reserved name": {func(l *TenantList) {
			l.Tenants[0].Name, l.Tenants[0].RadicaleUser, l.Tenants[0].BusyCollection = "api", "api", "api/calendar"
		}, "not a tenant name"},
		"name twice":     {func(l *TenantList) { l.Tenants[1].Name = l.Tenants[0].Name }, "twice"},
		"name deleted":   {func(l *TenantList) { l.Deleted = append(l.Deleted, "anna-k7q2x9") }, "also a deleted name"},
		"bad deleted":    {func(l *TenantList) { l.Deleted = append(l.Deleted, "x") }, "deleted name \"x\": not a tenant name"},
		"deleted twice":  {func(l *TenantList) { l.Deleted = append(l.Deleted, "old-a1b2c3") }, "deleted name old-a1b2c3: twice"},
		"status empty":   {func(l *TenantList) { l.Tenants[0].Status = "" }, "unknown status"},
		"status case":    {func(l *TenantList) { l.Tenants[0].Status = "Active" }, "unknown status"},
		"status deleted": {func(l *TenantList) { l.Tenants[0].Status = "deleted" }, "unknown status"},
		"user empty":     {func(l *TenantList) { l.Tenants[2].RadicaleUser = "" }, "radicale_user"},
		"user upper":     {func(l *TenantList) { l.Tenants[2].RadicaleUser, l.Tenants[2].BusyCollection = "Op_1", "Op_1/calendar" }, "radicale_user"},
		"user colon":     {func(l *TenantList) { l.Tenants[2].RadicaleUser, l.Tenants[2].BusyCollection = "op:1", "op:1/calendar" }, "radicale_user"},
		"user svc_": {func(l *TenantList) {
			l.Tenants[2].RadicaleUser, l.Tenants[2].BusyCollection = "svc_bob", "svc_bob/calendar"
		}, "not starting with svc_"},
		"user too long": {func(l *TenantList) {
			u := strings.Repeat("a", 65)
			l.Tenants[2].RadicaleUser, l.Tenants[2].BusyCollection = u, u+"/calendar"
		}, "radicale_user"},
		"managed other user": {func(l *TenantList) { l.Tenants[2].AccountManaged = true }, "managed account"},
		"user twice": {func(l *TenantList) {
			l.Tenants[2].RadicaleUser, l.Tenants[2].BusyCollection = "anna-k7q2x9", "anna-k7q2x9/calendar"
		}, "belongs to another tenant"},
		"busy other user":  {func(l *TenantList) { l.Tenants[2].BusyCollection = "anna-k7q2x9/calendar" }, "want <radicale user>/<collection>"},
		"busy prefix only": {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_12/calendar" }, "want <radicale user>/<collection>"},
		"busy empty seg":   {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/" }, "the collection is"},
		"busy nested":      {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/a/b" }, "the collection is"},
		"busy dot":         {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/.." }, "the collection is"},
		"busy hidden":      {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/.Radicale.cache" }, "the collection is"},
		"busy space":       {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/my cal" }, "the collection is"},
		"busy too long":    {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/" + strings.Repeat("a", 65) }, "the collection is"},
		"busy bookings":    {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/bookings" }, "bookings collection"},
		"busy Bookings":    {func(l *TenantList) { l.Tenants[2].BusyCollection = "operator_1/BOOKINGS" }, "bookings collection"},
		"busy empty":       {func(l *TenantList) { l.Tenants[0].BusyCollection = "" }, "want <radicale user>/<collection>"},
	}
	for name, c := range cases {
		l := sampleList()
		c.edit(l)
		_, err := l.Marshal()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The bytes must be the one form Marshal writes.
func TestTenantListForm(t *testing.T) {
	good, _ := sampleList().Marshal()
	s := string(good)
	cases := map[string]struct{ in, want string }{
		"unknown key":    {strings.Replace(s, `"v": 1,`, `"v": 1, "x": 1,`, 1), "unknown field"},
		"key case":       {strings.Replace(s, `"status"`, `"Status"`, 1), "not in the form"},
		"key twice":      {strings.Replace(s, `"status": "adding"`, `"status": "active", "status": "adding"`, 1), "not in the form"},
		"unsorted":       {strings.ReplaceAll(s, "anna-k7q2x9", "zzz-k7q2x9"), "not in the form"},
		"trailing data":  {s + "{}", "not in the form"},
		"no newline":     {strings.TrimSuffix(s, "\n"), "not in the form"},
		"compact":        {strings.ReplaceAll(strings.ReplaceAll(s, "\n", ""), "  ", ""), "not in the form"},
		"null tenants":   {`{"v":1,"tenants":null,"deleted":[]}`, "not in the form"},
		"not json":       {"v = 1\n", "invalid character"},
		"rule after all": {strings.Replace(s, `"status": "adding"`, `"status": "gone"`, 1), "unknown status"},
		"bom":            {"\ufeff" + s, "invalid character"},
	}
	for name, c := range cases {
		if _, err := ParseTenantList([]byte(c.in)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestLoadTenantList(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tenants.list")
	l, err := LoadTenantList(p)
	if err != nil || l.V != 1 || len(l.Tenants) != 0 {
		t.Fatalf("missing list: %+v, %v", l, err)
	}
	b, _ := sampleList().Marshal()
	os.WriteFile(p, b, 0o600)
	if l, err := LoadTenantList(p); err != nil || len(l.Tenants) != 3 {
		t.Fatalf("%+v, %v", l, err)
	}
	os.Symlink(p, filepath.Join(dir, "link"))
	if _, err := LoadTenantList(filepath.Join(dir, "link")); err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Errorf("symlink: %v", err)
	}
	os.Mkdir(filepath.Join(dir, "d"), 0o700)
	if _, err := LoadTenantList(filepath.Join(dir, "d")); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
	os.WriteFile(p, []byte("{"), 0o600)
	if _, err := LoadTenantList(p); err == nil {
		t.Error("broken list loaded")
	}
}
