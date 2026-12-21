// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// GhText collects the text a "gh {pr|issue} {create|edit|comment}" call
// would send: every argument and the content of --body-file / -F files
// ("-" reads stdin; the argument is then pointed at a copy in tmpDir, so
// gh sends exactly the checked text). It returns the (possibly rewritten)
// arguments. Paths that would skip the check are refused: the editor, the
// browser, --recover, and prompts (create needs a title and a body,
// comment a body, edit at least one flag).
func GhText(args []string, stdin io.Reader, tmpDir string) (string, []string, error) {
	if len(args) < 2 || (args[0] != "pr" && args[0] != "issue") ||
		(args[1] != "create" && args[1] != "edit" && args[1] != "comment") {
		return "", nil, fmt.Errorf("usage: {pr|issue} {create|edit|comment} [gh args...]")
	}
	args = append([]string(nil), args...)
	var text strings.Builder
	hasTitle, hasBody, hasFlag := false, false, false
	const valueFlags = "aBbFHlmprTt" // short flags that take a value
	for i := 2; i < len(args); i++ {
		a := args[i]
		file, fileArg := "", -1
		name := strings.SplitN(a, "=", 2)[0]
		switch {
		case name == "--editor" || name == "--web" || name == "--recover":
			return "", nil, fmt.Errorf("%s is not allowed: its text would skip the check", name)
		case a == "--body-file" || a == "-F":
			if i+1 == len(args) {
				return "", nil, fmt.Errorf("%s needs a file", a)
			}
			i++
			file, fileArg = args[i], i
		case strings.HasPrefix(a, "--body-file="):
			file, fileArg = a[len("--body-file="):], i
		case len(a) > 1 && a[0] == '-' && a[1] != '-':
			// A group of short flags, read like pflag does: booleans until
			// the first flag that takes a value; the rest of the argument
			// (after an optional "=") or the next argument is that value.
			for j := 1; j < len(a); j++ {
				f := a[j]
				if f == 'e' || f == 'w' {
					return "", nil, fmt.Errorf("%s is not allowed: the editor or the browser would skip the check", a)
				}
				if !strings.ContainsRune(valueFlags, rune(f)) {
					continue
				}
				val, valArg := strings.TrimPrefix(a[j+1:], "="), i
				if j+1 == len(a) {
					if i+1 == len(args) {
						return "", nil, fmt.Errorf("-%c needs a value", f)
					}
					i++
					val, valArg = args[i], i
					if f != 'F' {
						text.WriteString(val + "\n")
					}
				}
				switch f {
				case 'F':
					file, fileArg = val, valArg
					hasBody = true
				case 'b':
					hasBody = true
				case 't':
					hasTitle = true
				}
				break
			}
		}
		if file == "" {
			text.WriteString(a + "\n")
		}
		if name == "--title" || strings.HasPrefix(name, "--fill") {
			hasTitle = true
		}
		if name == "--body" || fileArg >= 0 || strings.HasPrefix(name, "--fill") {
			hasBody = true
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			hasFlag = true
		}
		if file == "" {
			continue
		}
		if file == "-" {
			b, err := io.ReadAll(stdin)
			if err != nil {
				return "", nil, err
			}
			file = filepath.Join(tmpDir, "body")
			if err := os.WriteFile(file, b, 0o600); err != nil {
				return "", nil, err
			}
			// "-", "--body-file=-", "-F-", "-dF-": only the "-" is replaced.
			args[fileArg] = strings.TrimSuffix(args[fileArg], "-") + file
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return "", nil, fmt.Errorf("cannot read %s", file)
		}
		text.Write(b)
		text.WriteString("\n")
	}
	switch args[1] {
	case "create":
		if !hasTitle || !hasBody {
			return "", nil, fmt.Errorf("create needs a title and a body as flags (no prompts)")
		}
	case "comment":
		if !hasBody {
			return "", nil, fmt.Errorf("comment needs a body as a flag (no editor)")
		}
	case "edit":
		if !hasFlag {
			return "", nil, fmt.Errorf("edit needs at least one flag (no prompts)")
		}
	}
	return text.String(), args, nil
}
