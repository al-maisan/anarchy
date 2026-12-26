// SPDX-License-Identifier: AGPL-3.0-or-later

// Command anarchy-gate is the maintainers' private-word gate (design 7), a
// development tool, not part of a release. scripts/setup-hooks.sh builds it
// into the config directory and installs the pre-push hook that runs it.
//
//	anarchy-gate pre-push <remote> <url>   (git's pre-push input on stdin)
//	anarchy-gate gh {pr|issue} {create|edit|comment|close} [gh args...]
//	anarchy-gate gh pr review [gh args...]
//	anarchy-gate gh api [gh args...]
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/al-maisan/anarchy/internal/gate"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stderr))
}

func run(args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "pre-push" && args[0] != "gh") || (args[0] == "gh" && !gate.GhKnown(args[1:])) {
		fmt.Fprintln(stderr, "usage: anarchy-gate pre-push <remote> <url> | gh "+gate.GhUsage+" [gh args...]")
		return 2
	}
	dir, err := gate.DefaultDir()
	if err != nil {
		return refuse(stderr, args[0], err)
	}
	cfg, err := gate.Load(dir)
	if err != nil {
		return refuse(stderr, args[0], err)
	}
	if args[0] == "pre-push" {
		if len(args) != 3 {
			return refuse(stderr, "pre-push", errors.New("want <remote> <url>"))
		}
		if n := gate.SourceNote(dir); n != "" {
			fmt.Fprintln(stderr, "pre-push: "+n)
		}
		p := &gate.PrePush{Cfg: cfg, Remote: args[1], URL: args[2]}
		probs, err := p.Run(stdin)
		if err != nil {
			return refuse(stderr, "pre-push", err)
		}
		for _, pr := range probs {
			fmt.Fprintln(stderr, "pre-push: "+pr)
		}
		if len(probs) > 0 {
			fmt.Fprintln(stderr, "pre-push: refusing the push")
			return 1
		}
		return 0
	}

	tmp, err := os.MkdirTemp("", "anarchy-gate-")
	if err != nil {
		return refuse(stderr, "gh", err)
	}
	defer func() {
		if err := os.RemoveAll(tmp); err != nil {
			fmt.Fprintln(stderr, "gh: temp directory not removed:", err)
		}
	}()
	text, ghArgs, err := gate.GhText(args[1:], stdin, tmp)
	if err != nil {
		return refuse(stderr, "gh", err)
	}
	if hits := cfg.Scan("text", text); len(hits) > 0 {
		for _, h := range hits {
			fmt.Fprintln(stderr, "gh: text holds private words: "+h.Line)
		}
		return refuse(stderr, "gh", errors.New("nothing sent"))
	}
	cmd := exec.Command("gh", ghArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if e, ok := errors.AsType[*exec.ExitError](err); ok {
			return e.ExitCode()
		}
		return refuse(stderr, "gh", err)
	}
	return 0
}

func refuse(w io.Writer, what string, err error) int {
	fmt.Fprintf(w, "%s: %v; refusing\n", what, err)
	return 1
}
