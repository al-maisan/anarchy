// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const zeroHash = "0000000000000000000000000000000000000000"

// git runs git with core.quotePath off and returns its stdout.
func git(args ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := exec.Command("git", append([]string{"-c", "core.quotePath=false"}, args...)...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.String(), nil
}

// verifyStatus runs git verify-commit/verify-tag --raw and returns gpg's
// status lines (git writes them to stderr). A failed check is reported by
// the missing status lines, so the exit code is not used.
func verifyStatus(kind, id string) string {
	var errb bytes.Buffer
	cmd := exec.Command("git", "verify-"+kind, "--raw", id)
	cmd.Stderr = &errb
	_ = cmd.Run() // the status lines decide, see above
	return errb.String()
}

// PrePush checks one push. refs is git's pre-push input: "<local ref>
// <local sha> <remote ref> <remote sha>" per line. It returns the problems
// found; none means the push may go.
type PrePush struct {
	Cfg    *Config
	Remote string
	URL    string
	Note   io.Writer // for hints that do not block the push
	probs  []string
}

func (p *PrePush) bad(format string, a ...any) {
	p.probs = append(p.probs, fmt.Sprintf(format, a...))
}

func (p *PrePush) scan(label, text string) {
	for _, h := range p.Cfg.Scan(label, text) {
		p.bad("%s holds private words: %s", h.Label, h.Line)
	}
}

// Run checks the push and returns the problems.
func (p *PrePush) Run(refs io.Reader) ([]string, error) {
	if err := p.checkRemote(); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(refs)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 || !hashRe.MatchString(f[1]) {
			return nil, errors.New("unexpected pre-push input")
		}
		lref, lsha, rref := f[0], f[1], f[2]
		if lsha == zeroHash || strings.Trim(lsha, "0") == "" {
			continue // deletion
		}
		p.scan("ref name", lref+"\n"+rref)
		typ, err := git("cat-file", "-t", lsha)
		if err != nil {
			return nil, err
		}
		typ = strings.TrimSpace(typ)
		if strings.HasPrefix(rref, "refs/tags/") {
			if typ != "tag" {
				p.bad("%s: not an annotated, signed tag", rref)
			} else if err := p.checkTag(rref, lsha); err != nil {
				return nil, err
			}
		} else if typ != "commit" {
			// rev-list lists nothing for a tree or blob: it would go out unchecked.
			p.bad("%s: only commits may be pushed to it", rref)
			continue
		}
		// Work commits on branches may be unsigned; what lands on main (the
		// maintainer's signed squash commit) and tags must be signed. For
		// those, every commit not yet on the remote's main is checked: a
		// commit pushed to a branch first must not reach main unchecked. A
		// missing tracking ref means everything is checked (fail closed).
		signed := rref == "refs/heads/main" || strings.HasPrefix(rref, "refs/tags/")
		args := []string{"rev-list", lsha, "--not", "--remotes=" + p.Remote, "--"}
		if signed {
			args = []string{"rev-list", lsha, "--"}
			if m, err := git("rev-parse", "-q", "--verify", "refs/remotes/"+p.Remote+"/main^{commit}"); err == nil {
				args = []string{"rev-list", lsha, "^" + strings.TrimSpace(m), "--"}
			}
		}
		list, err := git(args...)
		if err != nil {
			return nil, err
		}
		for _, c := range strings.Fields(list) {
			if err := p.checkCommit(c, signed); err != nil {
				return nil, err
			}
		}
	}
	return p.probs, sc.Err()
}

// checkRemote: only a named remote whose single push URL is the URL it
// fetches from, so its tracking refs show what the target holds.
func (p *PrePush) checkRemote() error {
	names, err := git("remote")
	if err != nil {
		return err
	}
	found := false
	for _, n := range strings.Fields(names) {
		found = found || n == p.Remote
	}
	if !found {
		return fmt.Errorf("push to a named remote (not %q)", p.Remote)
	}
	fetch, err := git("remote", "get-url", p.Remote)
	if err != nil {
		return err
	}
	push, err := git("remote", "get-url", "--push", "--all", p.Remote)
	if err != nil {
		return err
	}
	if strings.TrimSuffix(fetch, "\n") != p.URL || strings.TrimSuffix(push, "\n") != p.URL {
		return fmt.Errorf("remote %q pushes to another URL than it fetches from", p.Remote)
	}
	return nil
}

func (p *PrePush) checkPerson(what string, who Person) {
	if !p.Cfg.IdentityOK(who.Ident) {
		p.bad("%s is not an allowed identity", what)
	}
	if who.TZ != "+0000" {
		p.bad("%s date is not in UTC (+0000); commit with TZ=UTC", what)
	}
}

// checkSignature: armor, packet and gpg's verdict; the signature must be
// good and made by the configured key.
func (p *PrePush) checkSignature(what, armored, kind, id string) {
	if armored == "" {
		p.bad("%s is not signed", what)
		return
	}
	raw, err := ParseArmor(armored)
	if err == nil {
		err = CheckSignaturePacket(raw)
	}
	if err != nil {
		p.bad("%s: %v", what, err)
		return
	}
	good, byKey := false, false
	for _, l := range strings.Split(verifyStatus(kind, id), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || f[0] != "[GNUPG:]" {
			continue
		}
		switch f[1] {
		case "GOODSIG":
			good = true
		case "VALIDSIG":
			byKey = len(f) > 2 && (strings.EqualFold(f[2], p.Cfg.Key) || strings.EqualFold(f[len(f)-1], p.Cfg.Key))
		case "BADSIG", "ERRSIG", "EXPSIG", "EXPKEYSIG", "REVKEYSIG":
			p.bad("%s: signature %s", what, f[1])
			return
		}
	}
	if !good {
		p.bad("%s: no good signature", what)
	} else if !byKey {
		p.bad("%s: not signed by the configured key", what)
	}
}

// checkCommit checks one commit. A signature is required when mustSign;
// a signature that is there is always checked in full.
func (p *PrePush) checkCommit(id string, mustSign bool) error {
	short := id[:7]
	raw, err := git("cat-file", "commit", id)
	if err != nil {
		return err
	}
	c, err := ParseCommit(raw)
	if err != nil {
		p.bad("commit %s: %v", short, err)
		return nil
	}
	what := "commit " + short
	p.checkPerson(what+" author", c.Author)
	p.checkPerson(what+" committer", c.Committer)
	if mustSign || c.Signature != "" {
		p.checkSignature(what, c.Signature, "commit", id)
	}
	p.scan(what+" message", c.Message)

	parent := id + "^1"
	if _, err := git("rev-parse", "-q", "--verify", parent); err != nil {
		parent = "" // root commit
	}
	// Plumbing (diff-tree) with every option explicit, so no diff.* setting
	// of the user (ignoreSubmodules, noprefix, external, ...) changes what
	// is seen; submodule (gitlink) entries are included.
	trees := []string{parent, id}
	if parent == "" {
		trees = []string{"--root", id}
	}
	opts := []string{"diff-tree", "-r", "--no-commit-id", "-M", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv"}
	names, err := git(append(append(opts, "-z", "--name-only", "--diff-filter=d"), trees...)...)
	var diff string
	if err == nil {
		diff, err = git(append(append(opts, "-p", "-a", "--no-color", "--unified=0", "--src-prefix=a/", "--dst-prefix=b/"), trees...)...)
	}
	if err != nil {
		return err
	}
	p.scan(what+" file name", strings.ReplaceAll(names, "\x00", "\n"))
	// One scan per file of its added lines joined again: in UTF-16 text a
	// 0x0A byte can be half of a letter, so cutting the diff into lines
	// alone could split a word.
	var files []string
	added := map[string][]string{}
	for _, a := range AddedLines(diff) {
		f := a.Where[:strings.LastIndexByte(a.Where, ':')]
		if _, ok := added[f]; !ok {
			files = append(files, f)
		}
		added[f] = append(added[f], a.Text)
	}
	for _, f := range files {
		p.scan(what+" "+f, strings.Join(added[f], "\n"))
	}
	return nil
}

// checkTag checks every tag object down a chain (a tag of a tag); the chain
// must end at a commit.
func (p *PrePush) checkTag(ref, id string) error {
	for depth := 0; ; depth++ {
		if depth == 10 {
			p.bad("%s: tag chain too long", ref)
			return nil
		}
		raw, err := git("cat-file", "tag", id)
		if err != nil {
			return err
		}
		t, err := ParseTag(raw)
		if err != nil {
			p.bad("%s: %v", ref, err)
			return nil
		}
		p.checkPerson(ref+" tagger", t.Tagger)
		p.checkSignature(ref, t.Signature, "tag", id)
		p.scan(ref+" tag name", t.Name)
		p.scan(ref+" message", t.Message)
		switch t.Type {
		case "commit":
			return nil
		case "tag":
			id = t.Object
		default:
			p.bad("%s: tag does not point to a commit", ref)
			return nil
		}
	}
}

// Added is one line a diff adds.
type Added struct{ Where, Text string }

// AddedLines returns the added lines of a unified diff. "+++ " is a file
// header only before the first hunk of a file; in a hunk it is an added
// line that starts with "++ ".
func AddedLines(diff string) []Added {
	var out []Added
	head, file, n := false, "", 0
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff "):
			head, file = true, ""
		case head && strings.HasPrefix(l, "+++ "):
			file = strings.TrimPrefix(l[4:], "b/")
		case strings.HasPrefix(l, "@@ "):
			head = false
			n = 0
			if f := strings.Fields(l); len(f) > 2 {
				_, _ = fmt.Sscanf(strings.SplitN(strings.TrimPrefix(f[2], "+"), ",", 2)[0], "%d", &n) // git wrote the header; on a miss the line numbers start at 0
			}
		case !head && strings.HasPrefix(l, "+"):
			out = append(out, Added{fmt.Sprintf("%s:%d", file, n), l[1:]})
			n++
		}
	}
	return out
}

// SourceNote returns a hint when the installed gate was built from other
// sources than the checked-out ones (the stamp is written by setup).
func SourceNote(dir string) string {
	stamp, err := os.ReadFile(filepath.Join(dir, "hook", "source"))
	if err != nil {
		return ""
	}
	now, err := git("rev-parse", "HEAD:internal/gate", "HEAD:cmd/anarchy-gate")
	if err != nil || now == string(stamp) {
		return ""
	}
	return "note: the installed gate differs from the checked-out sources; run 'make hooks' if they are newer"
}
