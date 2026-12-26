// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ghCmd describes the flags of one checked gh command.
type ghCmd struct {
	value     string // short flags that take a value
	fileShort byte   // short flag of a file gh reads (0: none)
	fileLong  string // its long form ("": none)
	fileAt    bool   // the file is named "key=@path" in the flag's value (gh api -F)
	inputLong string // a long flag whose whole value is a file (gh api --input)
	editorEW  bool   // -e and -w are the editor and the browser
}

var (
	textCmd = ghCmd{value: "aBbFHlmprTt", fileShort: 'F', fileLong: "--body-file", editorEW: true}
	ghCmds  = map[string]ghCmd{
		"pr create": textCmd, "pr edit": textCmd, "pr comment": textCmd,
		"issue create": textCmd, "issue edit": textCmd, "issue comment": textCmd,
		"pr review":   {value: "bF", fileShort: 'F', fileLong: "--body-file"},
		"pr close":    {value: "c"},
		"issue close": {value: "cr"},
		"api":         {value: "fFHXpqt", fileShort: 'F', fileLong: "--field", fileAt: true, inputLong: "--input"},
	}
)

// GhUsage lists the gh commands the gate checks.
const GhUsage = "{pr|issue} {create|edit|comment|close} | pr review | api"

func ghKey(args []string) (string, int) {
	switch {
	case len(args) >= 1 && args[0] == "api":
		return "api", 1
	case len(args) >= 2:
		return args[0] + " " + args[1], 2
	}
	return "", 0
}

// GhKnown reports whether args name a gh command the gate checks.
func GhKnown(args []string) bool {
	k, _ := ghKey(args)
	_, ok := ghCmds[k]
	return ok
}

// GhText collects the text a checked gh call (GhUsage) would send: every
// argument, every flag value on its own (so a pattern anchored at the start
// of a word also sees "-bWORD"), and the content of every file gh would
// read (--body-file / -F; for gh api "-F key=@file" and --input). A file
// "-" (stdin) is copied to tmpDir and the argument is pointed at the copy,
// so gh sends exactly the checked text. It returns the (possibly
// rewritten) arguments. Paths that would skip the check are refused: the
// editor, the browser, --recover, and prompts (create needs a title and a
// body, comment a body, edit at least one flag, review --approve or a
// body).
func GhText(args []string, stdin io.Reader, tmpDir string) (string, []string, error) {
	key, first := ghKey(args)
	c, ok := ghCmds[key]
	if !ok {
		return "", nil, fmt.Errorf("usage: %s [gh args...]", GhUsage)
	}
	args = append([]string(nil), args...)
	var text strings.Builder
	hasTitle, hasBody, hasFlag, approve, usedStdin := false, false, false, false, false
	// file adds a file that gh reads for args[i] (val is the flag's value)
	// to the text; for "-" it copies stdin and points args[i] at the copy.
	file := func(i int, val string, whole bool) error {
		path := val
		if c.fileAt && !whole {
			_, v, ok := strings.Cut(val, "=")
			if !ok || !strings.HasPrefix(v, "@") {
				return nil // a typed field, scanned as text
			}
			path = v[1:]
		}
		if path == "-" {
			if usedStdin {
				return errors.New("stdin named twice")
			}
			usedStdin = true
			b, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			path = filepath.Join(tmpDir, "body")
			if err := os.WriteFile(path, b, 0o600); err != nil {
				return err
			}
			// "-", "--body-file=-", "-F-", "-dF-", "body=@-": only the "-" is replaced.
			args[i] = strings.TrimSuffix(args[i], "-") + path
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("cannot read %s", path)
		}
		text.Write(b)
		text.WriteString("\n")
		return nil
	}
	for i := first; i < len(args); i++ {
		a := args[i]
		text.WriteString(a + "\n")
		name, eqVal, hasEq := strings.Cut(a, "=")
		if hasEq && strings.HasPrefix(a, "--") {
			text.WriteString(eqVal + "\n") // a long flag's value on its own
		}
		switch {
		case name == "--editor" || name == "--web" || name == "--recover":
			return "", nil, fmt.Errorf("%s is not allowed: its text would skip the check", name)
		case c.fileLong != "" && name == c.fileLong, c.inputLong != "" && name == c.inputLong:
			vi, val := i, eqVal
			if !hasEq {
				if i+1 == len(args) {
					return "", nil, fmt.Errorf("%s needs a value", a)
				}
				i++
				vi, val = i, args[i]
				text.WriteString(val + "\n")
			}
			if err := file(vi, val, name == c.inputLong); err != nil {
				return "", nil, err
			}
			if name == "--body-file" {
				hasBody = true
			}
		case len(a) > 1 && a[0] == '-' && a[1] != '-':
			// A group of short flags, read like pflag does: booleans until
			// the first flag that takes a value; the rest of the argument
			// (after an optional "=") or the next argument is that value.
			for j := 1; j < len(a); j++ {
				f := a[j]
				if c.editorEW && (f == 'e' || f == 'w') {
					return "", nil, fmt.Errorf("%s is not allowed: the editor or the browser would skip the check", a)
				}
				if key == "pr review" && f == 'a' {
					approve = true
				}
				if !strings.ContainsRune(c.value, rune(f)) {
					continue
				}
				val, vi := strings.TrimPrefix(a[j+1:], "="), i
				if j+1 == len(a) {
					if i+1 == len(args) {
						return "", nil, fmt.Errorf("-%c needs a value", f)
					}
					i++
					val, vi = args[i], i
				}
				text.WriteString(val + "\n") // the value on its own
				switch {
				case f == c.fileShort:
					if err := file(vi, val, false); err != nil {
						return "", nil, err
					}
					if key != "api" {
						hasBody = true
					}
				case f == 'b':
					hasBody = true
				case f == 't':
					hasTitle = true
				}
				break
			}
		}
		if name == "--title" || strings.HasPrefix(name, "--fill") {
			hasTitle = true
		}
		if name == "--body" || strings.HasPrefix(name, "--fill") {
			hasBody = true
		}
		if name == "--approve" {
			approve = true
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			hasFlag = true
		}
	}
	switch key {
	case "pr create", "issue create":
		if !hasTitle || !hasBody {
			return "", nil, errors.New("create needs a title and a body as flags (no prompts)")
		}
	case "pr comment", "issue comment":
		if !hasBody {
			return "", nil, errors.New("comment needs a body as a flag (no editor)")
		}
	case "pr edit", "issue edit":
		if !hasFlag {
			return "", nil, errors.New("edit needs at least one flag (no prompts)")
		}
	case "pr review":
		if !approve && !hasBody {
			return "", nil, errors.New("review needs --approve or a body as a flag (no prompts)")
		}
	}
	return text.String(), args, nil
}
