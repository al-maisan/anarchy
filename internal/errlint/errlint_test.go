// SPDX-License-Identifier: AGPL-3.0-or-later

package errlint

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestModule: no finding in the whole module, and every non-test Go file
// under cmd/ and internal/ was checked (so a file that is left out, say by
// a build tag, does not pass unseen).
func TestModule(t *testing.T) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(strings.TrimSpace(string(out)))
	found, checked, err := Module(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range found {
		t.Error(f)
	}
	files, err := goFiles(root, "cmd", "internal")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if !slices.Contains(checked, f) {
			t.Errorf("%s: not checked", f)
		}
	}
	if len(files) < 50 {
		t.Errorf("only %d Go files found under cmd/ and internal/", len(files))
	}
}

// goFiles lists the non-test Go files under the top directories of root
// that the go command builds from: none in testdata, none in a directory
// or with a name that starts with "_" or ".".
func goFiles(root string, tops ...string) ([]string, error) {
	var files []string
	for _, top := range tops {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			skip := strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
			if d.IsDir() && (skip || name == "testdata") {
				return filepath.SkipDir
			}
			if d.IsDir() || skip || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			files = append(files, rel)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// A Go file the go command does not build (testdata, _ and . names, tests)
// is not asked for; every other one is.
func TestGoFiles(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"cmd/a/a.go", "cmd/a/a_test.go", "cmd/a/testdata/x.go", "cmd/a/_x.go", "cmd/a/.x.go",
		"cmd/_b/b.go", "cmd/.c/c.go", "cmd/a/sub/testdata/deep/y.go", "cmd/a/sub/s.go", "cmd/a/notes.txt", "other/o.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := goFiles(root, "cmd")
	if want := []string{"cmd/a/a.go", "cmd/a/sub/s.go"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q %v, want %q", got, err, want)
	}
}

const head = `package p

import ("bytes"; "crypto/sha256"; "errors"; "fmt"; "io"; "os"; "strings")

type myErr struct{}

func (*myErr) Error() string { return "" }

var errA = errors.New("a")

var (_ = bytes.NewReader; _ = sha256.New; _ io.Reader; _ = os.Remove; _ = strings.Cut; _ = fmt.Sprint)

func f() error { return nil }

func h() *myErr { return nil }

func g() (int, error) { return 0, nil }

`

// Each rule finds its case, and each allowed form passes: body is the body
// of a function with an error err and an *os.File file in scope; want is
// the finding's text ("" for none).
func TestRules(t *testing.T) {
	_, exports, err := list(".", "bytes", "crypto/sha256", "errors", "fmt", "io", "os", "strings")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, body, want string }{
		{"bare call", `f()`, "error dropped"},
		{"bare call, two results", `g()`, "error dropped"},
		{"bare method", `file.Sync()`, "error dropped"},
		{"bare Close", `file.Close()`, "error dropped"},
		{"bare Remove", `os.Remove("x")`, "error dropped"},
		{"go", `go f()`, "error dropped"},
		{"defer", `defer f()`, "error dropped"},
		{"defer of a call that is not Close", `defer os.Remove("x")`, "error dropped"},
		{"io.WriteString is no print function", `io.WriteString(os.Stderr, "x")`, "error dropped"},
		{"bare call, concrete error type", `h()`, "error dropped"},
		{"defer, concrete error type", `defer h()`, "error dropped"},
		{"blank of a concrete error type, no comment", `_ = h()`, "assigned to _"},
		{"blank, no comment", `_ = f()`, "assigned to _"},
		{"blank in a tuple, no comment", `n, _ := g(); _ = n > 0`, "assigned to _"},
		{"blank in a var pair, no comment", `a, _ := 1, f(); _ = a > 0`, "assigned to _"},
		{"blank in a var declaration, no comment", `var n, _ = g(); _ = n > 0`, "assigned to _"},
		{"blank var, no comment", `var _ = f()`, "assigned to _"},
		{"a comment on another line is no reason", "// why\n_ = f()", "assigned to _"},
		{"== on a sentinel", `_ = err == errA`, "use errors.Is"},
		{"!= on a sentinel", `_ = errA != err`, "use errors.Is"},
		{"== on another io error", `_ = err == io.ErrUnexpectedEOF`, "use errors.Is"},
		{"switch on an error", `switch err { case nil: case errA: }`, "use errors.Is"},
		{"switch on an error, a typed case", `switch err { case io.EOF: case h(): }`, "use errors.Is"},
		{"type assertion", `e, ok := err.(*myErr); _, _ = e != nil, ok`, "use errors.AsType"},
		{"errors.As", `var e *myErr; _ = errors.As(err, &e)`, "use errors.AsType"},
		{"%v of an error", `err = fmt.Errorf("x: %v", err)`, "no %w for it"},
		{"%s of a typed error", `err = fmt.Errorf("x: %s", &myErr{})`, "no %w for it"},
		{"one %w for two errors", `err = fmt.Errorf("%w: %v", errA, err)`, "no %w for it"},
		{"%%w is no verb", `err = fmt.Errorf("x %%w: %v", err)`, "no %w for it"},
		{"Errorf without an argument", `err = fmt.Errorf("x")`, "use errors.New"},
		{"Error() of an error", `_ = strings.Contains(err.Error(), "x")`, "Error() called"},
		{"Error() of a typed error", `_ = (&myErr{}).Error() == ""`, "Error() called"},

		{"handled", `if err := f(); err != nil { return }`, ""},
		{"blank with a reason", `_ = f() // the reason`, ""},
		{"blank in a tuple with a reason", `n, _ := g() // the reason` + "\n_ = n > 0", ""},
		{"blank var with a reason", `var _ = f() // the reason`, ""},
		{"a blank that is no error", `_, ok := any(err).(fmt.Stringer); _ = ok`, ""},
		{"nil checks", `_ = err == nil || nil != err`, ""},
		{"io.EOF", `_ = err == io.EOF || io.EOF != err`, ""},
		{"errors.Is, errors.AsType", `e, ok := errors.AsType[*myErr](err); _, _ = e != nil, ok && errors.Is(err, errA)`, ""},
		{"%w", `err = fmt.Errorf("x %d: %w", 1, err)`, ""},
		{"two %w for two errors", `err = fmt.Errorf("%w: %w", errA, err)`, ""},
		{"%% and %w", `err = fmt.Errorf("100%%: %w", err)`, ""},
		{"switch on an error: nil and io.EOF", `switch err { case nil, io.EOF: default: }`, ""},
		{"switch on something else", `switch 1 { case 2: }; switch { case err == nil: }`, ""},
		{"Errorf with a value", `err = fmt.Errorf("x %d", 1)`, ""},
		{"print functions", `fmt.Fprintln(os.Stderr, err); fmt.Fprintf(os.Stderr, "%v", err); fmt.Println(err)`, ""},
		{"writers that cannot fail", `var b strings.Builder; b.WriteString("x"); var c bytes.Buffer; c.Write(nil); (&c).WriteByte(0); h := sha256.New(); h.Write(nil)`, ""},
		{"deferred Close", `defer file.Close()`, ""},
		{"a call without an error", `strings.Cut("a", "b")`, ""},
	} {
		src := head + "func _(err error, file *os.File) {\n" + c.body + "\n}\n"
		found, err := Check(map[string][]byte{"x.go": []byte(src)}, exports)
		switch {
		case err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want == "" && len(found) != 0:
			t.Errorf("%s: found %q, want nothing", c.name, found)
		case c.want != "" && (len(found) != 1 || !strings.Contains(found[0], c.want)):
			t.Errorf("%s: found %q, want one finding with %q", c.name, found, c.want)
		}
	}
}

// Module reports the findings of every package of a module, with the file
// and the line.
func TestModuleFinds(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":    "module example.org/m\n\ngo 1.27\n",
		"a.go":      "package m\n\nimport \"os\"\n\nfunc A() {\n\tos.Remove(\"x\")\n}\n",
		"b/b.go":    "package b\n\nimport \"os\"\n\nfunc B() { _ = os.Remove(\"x\") }\n",
		"b/c.go":    "package b\n\nimport \"os\"\n\nfunc C() error { return os.Remove(\"x\") }\n",
		"a_test.go": "package m\n\nimport \"os\"\n\nfunc T() { os.Remove(\"x\") }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	found, checked, err := Module(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"a.go:6: error dropped: handle it, or assign it to _ with a comment that says why",
		"b/b.go:5: error assigned to _ without a comment on the line that says why",
	}
	if !slices.Equal(found, want) {
		t.Errorf("found %q, want %q", found, want)
	}
	if slices.Sort(checked); !slices.Equal(checked, []string{"a.go", "b/b.go", "b/c.go"}) {
		t.Errorf("checked %q", checked)
	}
}
