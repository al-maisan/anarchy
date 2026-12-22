// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testConfig writes a config dir with test values and returns it loaded.
func testConfig(t *testing.T, override map[string]string) (string, *Config, error) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"private-words": "# test\n\nsecret[- ]?word\nтайна\nschlüssel\nnfd-pa\u0301ttern\n",
		"identity":      "Quill Zephyrson <qz@example.org>\nHelper Bot <bot@example.org>\n",
		"signing-key":   "1111111111111111111111111111111111111111\n",
		"module":        "github.com/example-acct/proj\n",
	}
	for k, v := range override {
		files[k] = v
	}
	for k, v := range files {
		if v == "<missing>" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Load(dir)
	return dir, c, err
}

func mustConfig(t *testing.T) *Config {
	_, c, err := testConfig(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLoad(t *testing.T) {
	c := mustConfig(t)
	if c.Name != "Quill Zephyrson" || c.Key != "1111111111111111111111111111111111111111" || c.Module != "github.com/example-acct/proj" {
		t.Fatalf("got %+v", c)
	}
	if strings.Join(c.Fixed, ",") != "example-acct,quill,zephyrson,qz@example.org" {
		t.Fatalf("fixed: %v", c.Fixed)
	}
	if !c.IdentityOK("Helper Bot <bot@example.org>") || c.IdentityOK("Quill Zephyrson <other@example.org>") {
		t.Fatal("IdentityOK")
	}
	for name, o := range map[string]map[string]string{
		"missing words":  {"private-words": "<missing>"},
		"missing module": {"module": "<missing>"},
		"no pattern":     {"private-words": "# only a comment\n\n"},
		"bad pattern":    {"private-words": "a[\n"},
		"bad identity":   {"identity": "no email\n"},
		"empty identity": {"identity": "\n"},
		"short key":      {"signing-key": "ABCD\n"},
		"bad module":     {"module": "example.org/x\n"},
		"invalid utf-8":  {"private-words": "\xff\n"},
	} {
		if _, _, err := testConfig(t, o); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	dir, _, _ := testConfig(t, nil)
	os.Chmod(filepath.Join(dir, "identity"), 0o644)
	if _, err := Load(dir); err == nil {
		t.Error("mode 644 loaded")
	}
	dir, _, _ = testConfig(t, nil)
	p := filepath.Join(dir, "module")
	os.Rename(p, p+".real")
	os.Symlink(p+".real", p)
	if _, err := Load(dir); err == nil {
		t.Error("symlink loaded")
	}
}

func TestScan(t *testing.T) {
	c := mustConfig(t)
	for in, want := range map[string]bool{
		"hello":              false,
		"one secretword two": true,
		"SECRET-WORD":        true,
		"secret\u200bword":   true,
		"secret\u00adword":   true,
		"secret\u2066word":   true,
		"secret\ufe0fword":   true,
		"secret\u180eword":   true,
		"secret\u034fword":   true,
		"secret\u0301word":   true,
		"secret\x00word":     true,
		"s\x00e\x00c\x00r\x00e\x00t\x00w\x00o\x00r\x00d": true,
		"ｓｅｃｒｅｔword":                                     true,
		"schlu\u0308ssel":                                true,
		"der SCHLÜSSEL":                                  true,
		"\xffsecretword":                                 true,
		"der SCHL\xdcSSEL":                               true,
		"\x00d\x00e\x00r\x00 \x00S\x00C\x00H\x00L\x00\xdc\x00S\x00S\x00E\x00L": true,
		"d\x00e\x00r\x00 \x00S\x00C\x00H\x00L\x00\xdc\x00S\x00S\x00E\x00L\x00": true,
		"nfd-p\u00e1ttern":                           true,
		"\x42\x04\x30\x04\x39\x04\x3d\x04\x30\x04":   true,
		"\x04\x42\x04\x30\x04\x39\x04\x3d\x04\x30":   true,
		"x\x42\x04\x30\x04\x39\x04\x3d\x04\x30\x04":  true,
		"plain text, nothing to see here, 1234 (ok)": false,
		"Zephyrson":                                     true,
		"mail qz@example.org":                           true,
		"github.com/example-acct/other":                 true,
		"github.com/example-acct/proj/internal/x":       false,
		"github.com/example-acct/proj secretword":       true,
		"Copyright (C) 2026 Quill Zephyrson":            false,
		"Copyright (C) 2026-2027 Quill Zephyrson":       false,
		"Copyright (C) 2026 Quill":                      true,
		"Quill: Copyright (C) 2026 Quill Zephyrson":     true,
		"Copyright (C) 2026 Quill Zephyrson secretword": true,
	} {
		if got := len(c.Scan("t", in)) > 0; got != want {
			t.Errorf("Scan(%q) = %v, want %v", in, got, want)
		}
	}
	if h := c.Scan("t", "a\nsecretword\x1b[31m\nb"); len(h) != 1 || h[0].Line != "secretword?[31m" {
		t.Errorf("hits: %+v", h)
	}
}

const (
	h40 = "0123456789abcdef0123456789abcdef01234567"
	who = "Quill Zephyrson <qz@example.org> 1797836052 +0000"
	sig = "-----BEGIN PGP SIGNATURE-----\n\niQ==\n-----END PGP SIGNATURE-----"
)

func commitText(extra string) string {
	return "tree " + h40 + "\nparent " + h40 + "\nauthor " + who + "\ncommitter " + who + "\n" + extra + "\nmessage\n"
}

func TestParseCommit(t *testing.T) {
	gpgsig := "gpgsig " + strings.ReplaceAll(sig, "\n", "\n ") + "\n"
	c, err := ParseCommit(commitText(gpgsig))
	if err != nil || c.Signature != sig+"\n" || c.Message != "message\n" || c.Author.TZ != "+0000" {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, err := ParseCommit(commitText("")); err != nil {
		t.Fatalf("unsigned: %v", err)
	}
	for name, raw := range map[string]string{
		"encoding":      commitText("encoding ISO-8859-1\n"),
		"mergetag":      commitText("mergetag object " + h40 + "\n"),
		"unknown":       commitText("x-note hello\n"),
		"second sig":    commitText(gpgsig + "gpgsig-sha256 x\n"),
		"sha256 sig":    commitText("gpgsig-sha256 " + strings.ReplaceAll(sig, "\n", "\n ") + "\n"),
		"continuation":  commitText(" stray\n"),
		"short parent":  strings.Replace(commitText(""), "parent "+h40, "parent 1234", 1),
		"no author":     strings.Replace(commitText(""), "author "+who+"\n", "", 1),
		"junk in ident": strings.Replace(commitText(""), "author "+who, "author Quill <qz@example.org> x 1 +0000", 1),
		"no blank line": "tree " + h40 + "\n",
		"nul":           commitText("") + "\x00",
	} {
		if _, err := ParseCommit(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseTag(t *testing.T) {
	head := "object " + h40 + "\ntype commit\ntag v1\ntagger " + who + "\n\n"
	tg, err := ParseTag(head + "release\n" + sig + "\n")
	if err != nil || tg.Message != "release\n" || tg.Signature != sig+"\n" || tg.Name != "v1" {
		t.Fatalf("got %+v, %v", tg, err)
	}
	// A fake BEGIN line inside the message stays in the message.
	tg, err = ParseTag(head + "release\n" + "-----BEGIN PGP SIGNATURE-----\nsecretword\n" + sig + "\n")
	if err != nil || !strings.Contains(tg.Message, "secretword") {
		t.Fatalf("fake header: %+v, %v", tg, err)
	}
	for name, raw := range map[string]string{
		"extra header": "object " + h40 + "\ntype commit\ntag v1\ntagger " + who + "\nx y\n\nm\n",
		"bad type":     strings.Replace(head, "type commit", "type note", 1),
		"space name":   strings.Replace(head, "tag v1", "tag v 1", 1),
		"no tagger":    "object " + h40 + "\ntype commit\ntag v1\n\nm\n",
	} {
		if _, err := ParseTag(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func armor(data []byte, withCRC bool) string {
	enc := base64.StdEncoding.EncodeToString(data)
	s := sigBegin + "\n\n"
	for len(enc) > 64 {
		s, enc = s+enc[:64]+"\n", enc[64:]
	}
	s += enc + "\n"
	if withCRC {
		c := crc24(data)
		s += "=" + base64.StdEncoding.EncodeToString([]byte{byte(c >> 16), byte(c >> 8), byte(c)}) + "\n"
	}
	return s + sigEnd + "\n"
}

func TestParseArmor(t *testing.T) {
	data := []byte(strings.Repeat("anarchy", 20))
	for _, crc := range []bool{true, false} {
		b, err := ParseArmor(armor(data, crc))
		if err != nil || string(b) != string(data) {
			t.Fatalf("crc=%v: %v", crc, err)
		}
	}
	good := armor(data, true)
	lines := strings.Split(strings.TrimSuffix(good, "\n"), "\n")
	n := len(lines)
	with := func(i int, l string) string {
		out := append(append(append([]string{}, lines[:i]...), l), lines[i:]...)
		return strings.Join(out, "\n") + "\n"
	}
	for name, block := range map[string]string{
		"armor header":    strings.Replace(good, sigBegin+"\n\n", sigBegin+"\nComment: hi\n\n", 1),
		"after END":       good + "secretword\n",
		"after checksum":  with(n-1, "secretwordAA"),
		"before data":     with(2, "secretword"),
		"bad checksum":    strings.Replace(good, lines[n-2], "=AAAA", 1),
		"padding in data": with(3, "QQ=="),
		"ssh":             strings.Replace(good, sigBegin, "-----BEGIN SSH SIGNATURE-----", 1),
		"no data":         sigBegin + "\n\n" + sigEnd + "\n",
	} {
		if _, err := ParseArmor(block); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// sigPacket builds a new-format v4 signature packet.
func sigPacket(hashed, unhashed []byte, algo byte, mpis int) []byte {
	b := []byte{4, 0x00, algo, 8, byte(len(hashed) >> 8), byte(len(hashed))}
	b = append(b, hashed...)
	b = append(b, byte(len(unhashed)>>8), byte(len(unhashed)))
	b = append(b, unhashed...)
	b = append(b, 0xab, 0xcd)
	for i := 0; i < mpis; i++ {
		b = append(b, 0, 16, 0xff, 0xff)
	}
	return append([]byte{0xc2, byte(len(b))}, b...)
}

func sub(t byte, n int) []byte { return append([]byte{byte(n + 1), t}, make([]byte, n)...) }

func TestCheckSignaturePacket(t *testing.T) {
	fpr := append([]byte{22, 33, 4}, make([]byte, 20)...)
	hashed := append(append([]byte{}, fpr...), sub(2, 4)...)
	if err := CheckSignaturePacket(sigPacket(hashed, sub(16, 8), 22, 2)); err != nil {
		t.Fatalf("good: %v", err)
	}
	if err := CheckSignaturePacket(sigPacket(append(append([]byte{}, hashed...), sub(3, 4)...), nil, 1, 1)); err != nil {
		t.Fatalf("rsa with expiry: %v", err)
	}
	critCreated := append(append([]byte{}, fpr...), 5, 0x80|2, 0, 0, 0, 0)
	if err := CheckSignaturePacket(sigPacket(critCreated, nil, 22, 2)); err != nil {
		t.Fatalf("critical creation time: %v", err)
	}
	critPolicy := append([]byte{6, 0x80 | 26}, "hello"...)
	notation := append([]byte{9, 20}, "\x80\x00\x00\x00\x00\x01\x00\x01"...)
	signerUID := append([]byte{3, 28}, "qz"...)
	for name, p := range map[string][]byte{
		"critical policy": sigPacket(append(append([]byte{}, hashed...), critPolicy...), nil, 22, 2),
		"notation":        sigPacket(append(append([]byte{}, hashed...), notation...), nil, 22, 2),
		"signer uid":      sigPacket(hashed, signerUID, 22, 2),
		"no creation":     sigPacket(fpr, nil, 22, 2),
		"repeated":        sigPacket(append(append([]byte{}, hashed...), sub(2, 4)...), nil, 22, 2),
		"wrong size":      sigPacket(append(append([]byte{}, fpr...), sub(2, 5)...), nil, 22, 2),
		"missing mpi":     sigPacket(hashed, nil, 22, 1),
		"extra mpi":       sigPacket(hashed, nil, 22, 3),
		"unknown algo":    sigPacket(hashed, nil, 99, 2),
		"two packets":     append(sigPacket(hashed, nil, 22, 2), sigPacket(hashed, nil, 22, 2)...),
		"truncated":       sigPacket(hashed, nil, 22, 2)[:20],
		"not a sig":       {0xcb, 1, 0},
		"empty":           {},
	} {
		if err := CheckSignaturePacket(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAddedLines(t *testing.T) {
	diff := "diff --git a/a.txt b/a.txt\nindex 1..2 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1,0 +5,3 @@\n+one\n+++ two\n+-- three\ndiff --git a/b b/b\n+++ b/b\n@@ -0,0 +1 @@\n+x\n"
	got := AddedLines(diff)
	want := []Added{{"a.txt:5", "one"}, {"a.txt:6", "++ two"}, {"a.txt:7", "-- three"}, {"b:1", "x"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestGhText(t *testing.T) {
	dir := t.TempDir()
	body := filepath.Join(dir, "b.md")
	os.WriteFile(body, []byte("from file"), 0o600)
	for name, tc := range map[string]struct {
		args []string
		ok   bool
		has  string
	}{
		"create":        {[]string{"pr", "create", "--title", "T", "--body", "B"}, true, "B"},
		"body file":     {[]string{"pr", "create", "-t", "T", "-F" + body}, true, "from file"},
		"body file eq":  {[]string{"pr", "create", "-t", "T", "--body-file=" + body}, true, "from file"},
		"fill":          {[]string{"pr", "create", "--fill"}, true, ""},
		"edit label":    {[]string{"pr", "edit", "5", "--add-label", "x"}, true, ""},
		"no body":       {[]string{"pr", "create", "--title", "T"}, false, ""},
		"no title":      {[]string{"issue", "create", "--body", "B"}, false, ""},
		"comment bare":  {[]string{"pr", "comment", "5"}, false, ""},
		"edit bare":     {[]string{"pr", "edit", "5"}, false, ""},
		"editor":        {[]string{"pr", "create", "-t", "T", "-b", "B", "--editor"}, false, ""},
		"editor=true":   {[]string{"pr", "create", "-t", "T", "-b", "B", "--editor=true"}, false, ""},
		"web=1":         {[]string{"pr", "create", "-t", "T", "-b", "B", "--web=1"}, false, ""},
		"grouped e":     {[]string{"pr", "create", "-t", "T", "-b", "B", "-de"}, false, ""},
		"recover":       {[]string{"pr", "create", "-t", "T", "-b", "B", "--recover", "f"}, false, ""},
		"missing file":  {[]string{"pr", "create", "-t", "T", "-F", body + ".none"}, false, ""},
		"flag no file":  {[]string{"pr", "create", "-t", "T", "-F"}, false, ""},
		"other command": {[]string{"release", "create", "v1"}, false, ""},
		"grouped dF":    {[]string{"pr", "create", "--fill", "-dF", body}, true, "from file"},
		"grouped dFx":   {[]string{"pr", "create", "--fill", "-dF" + body}, true, "from file"},
		"grouped dF=x":  {[]string{"pr", "create", "--fill", "-dF=" + body}, true, "from file"},
		"grouped db":    {[]string{"pr", "create", "-t", "T", "-db", "B"}, true, "B"},
		"te is a title": {[]string{"pr", "create", "-te", "-b", "B"}, true, ""},
		"grouped dw":    {[]string{"pr", "create", "-t", "T", "-b", "B", "-dw"}, false, ""},
		"dangling -dF":  {[]string{"pr", "create", "-t", "T", "-dF"}, false, ""},
	} {
		text, _, err := GhText(tc.args, strings.NewReader(""), dir)
		if (err == nil) != tc.ok || !strings.Contains(text, tc.has) {
			t.Errorf("%s: err=%v text=%q", name, err, text)
		}
	}
	for in, want := range map[string]string{"-": "", "--body-file=-": "--body-file=", "-dF-": "-dF", "-F=-": "-F="} {
		a := []string{"pr", "create", "-t", "T", in}
		if in == "-" {
			a = []string{"pr", "create", "-t", "T", "--body-file", "-"}
		}
		text, args, err := GhText(a, strings.NewReader("stdin text"), dir)
		if err != nil || !strings.Contains(text, "stdin text") || args[len(args)-1] != want+filepath.Join(dir, "body") {
			t.Errorf("stdin %s: %v %q %v", in, err, text, args)
		}
	}
}

func FuzzParseCommit(f *testing.F) {
	f.Add(commitText("gpgsig " + strings.ReplaceAll(sig, "\n", "\n ") + "\n"))
	f.Add(commitText("encoding x\n"))
	f.Fuzz(func(t *testing.T, raw string) {
		c, err := ParseCommit(raw)
		if err == nil && (c.Author.Ident == "" || c.Committer.Ident == "") {
			t.Fatal("accepted without author or committer")
		}
	})
}

func FuzzParseTag(f *testing.F) {
	f.Add("object " + h40 + "\ntype commit\ntag v1\ntagger " + who + "\n\nrelease\n" + sig + "\n")
	f.Fuzz(func(t *testing.T, raw string) {
		if tg, err := ParseTag(raw); err == nil && tg.Message+tg.Signature != raw[strings.Index(raw, "\n\n")+2:] {
			t.Fatal("message and signature do not add up to the body")
		}
	})
}

func FuzzParseArmor(f *testing.F) {
	f.Add(armor([]byte("anarchy"), true))
	f.Add(armor([]byte("anarchy"), false) + "x\n")
	f.Fuzz(func(t *testing.T, block string) {
		if _, err := ParseArmor(block); err == nil {
			lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
			if lines[1] != "" || lines[len(lines)-1] != sigEnd {
				t.Fatal("accepted a block with headers or text after END")
			}
		}
	})
}

func FuzzCheckSignaturePacket(f *testing.F) {
	fpr := append([]byte{22, 33, 4}, make([]byte, 20)...)
	f.Add(sigPacket(append(fpr, sub(2, 4)...), sub(16, 8), 22, 2))
	f.Fuzz(func(t *testing.T, b []byte) { _ = CheckSignaturePacket(b) })
}

func FuzzScan(f *testing.F) {
	_, c, err := testConfig(&testing.T{}, nil)
	if err != nil {
		f.Fatal(err)
	}
	f.Add("secret\u200bword")
	f.Fuzz(func(t *testing.T, s string) {
		if strings.Contains(strings.ToLower(s), "secretword") && len(c.Scan("t", s)) == 0 {
			t.Fatal("missed a plain word")
		}
	})
}

// Every flag value is in the text on its own line, so a word-start pattern
// sees it (#77): joined short flags, grouped flags, long flags with "=".
func TestGhTextValuesAlone(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"pr", "comment", "5", "-bzork"}, {"issue", "create", "-tzork", "-b", "x"}, {"pr", "create", "-t", "x", "-dbzork"},
		{"pr", "comment", "5", "-b=zork"}, {"pr", "comment", "5", "--body=zork"}, {"pr", "review", "5", "-c", "-bzork"},
		{"pr", "close", "5", "-czork"}, {"issue", "close", "5", "-rzork"}, {"api", "x", "-fzork"}, {"api", "x", "-Hzork"},
	} {
		text, _, err := GhText(args, strings.NewReader(""), dir)
		if err != nil || !strings.Contains("\n"+text, "\nzork\n") {
			t.Errorf("%v: err=%v text=%q", args, err, text)
		}
	}
}

// pr review, close and api: what they send is checked, prompts refused.
func TestGhTextMoreCommands(t *testing.T) {
	dir := t.TempDir()
	body := filepath.Join(dir, "b.md")
	os.WriteFile(body, []byte("from file"), 0o600)
	for name, tc := range map[string]struct {
		args []string
		err  string // "" = accepted
		has  string
	}{
		"review body":         {[]string{"pr", "review", "5", "-c", "-b", "B"}, "", "B"},
		"review file":         {[]string{"pr", "review", "5", "-r", "--body-file", body}, "", "from file"},
		"review short file":   {[]string{"pr", "review", "5", "-cF" + body}, "", "from file"},
		"review approve":      {[]string{"pr", "review", "5", "-a"}, "", ""},
		"review prompt":       {[]string{"pr", "review", "5"}, "review needs --approve or a body", ""},
		"review c no body":    {[]string{"pr", "review", "5", "--comment"}, "review needs --approve or a body", ""},
		"review missing":      {[]string{"pr", "review", "5", "-F", body + ".none"}, "cannot read", ""},
		"close comment":       {[]string{"pr", "close", "5", "--comment", "C"}, "", "C"},
		"api field":           {[]string{"api", "x", "-f", "body=B"}, "", "body=B"},
		"api at file":         {[]string{"api", "x", "-F", "body=@" + body}, "", "from file"},
		"api at long":         {[]string{"api", "x", "--field=body=@" + body}, "", "from file"},
		"api joined at":       {[]string{"api", "x", "-Fbody=@" + body}, "", "from file"},
		"api input":           {[]string{"api", "x", "--input", body}, "", "from file"},
		"api typed field":     {[]string{"api", "x", "-F", "line=3"}, "", "line=3"},
		"api at missing":      {[]string{"api", "x", "-F", "body=@" + body + ".none"}, "cannot read", ""},
		"api at empty":        {[]string{"api", "x", "-F", "body=@"}, "cannot read", ""},
		"api input dangle":    {[]string{"api", "x", "--input"}, "--input needs a value", ""},
		"api endpoint create": {[]string{"api", "create"}, "", "create"},
		"editor anywhere":     {[]string{"pr", "close", "5", "--editor"}, "is not allowed", ""},
		"unknown":             {[]string{"pr", "merge", "5", "--body", "x"}, "usage", ""},
		"bare api":            {[]string{"api"}, "", ""},
	} {
		text, _, err := GhText(tc.args, strings.NewReader(""), dir)
		switch {
		case tc.err == "" && err != nil, tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: err=%v, want %q", name, err, tc.err)
		case !strings.Contains(text, tc.has):
			t.Errorf("%s: text=%q", name, text)
		}
	}
	// Stdin is copied and the argument points at the copy, so gh sends the
	// checked text; stdin may be named only once.
	for in, want := range map[string]string{"body=@-": "body=@", "--input=-": "--input="} {
		a := []string{"api", "x", "-F", in}
		if in[0] == '-' {
			a = []string{"api", "x", in}
		}
		text, args, err := GhText(a, strings.NewReader("stdin text"), dir)
		if err != nil || !strings.Contains(text, "stdin text") || args[len(args)-1] != want+filepath.Join(dir, "body") {
			t.Errorf("stdin %s: %v %q %v", in, err, text, args)
		}
	}
	if _, _, err := GhText([]string{"api", "x", "-F", "a=@-", "--input", "-"}, strings.NewReader("s"), dir); err == nil || err.Error() != "stdin named twice" {
		t.Errorf("stdin twice: %v", err)
	}
	if !GhKnown([]string{"pr", "review"}) || !GhKnown([]string{"api"}) || GhKnown([]string{"pr", "merge"}) || GhKnown(nil) {
		t.Error("GhKnown")
	}
}
