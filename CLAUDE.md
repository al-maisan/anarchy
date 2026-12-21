# Working rules for this repo (agents and maintainer)

Two rules above all: **KISS** and **be super paranoid about security**. When they pull apart, ask the maintainer.

## One issue, end to end
1. Worktree under `/var/tmp`, one per issue, branched from `main`. Read the issue and its design sections; list the input surfaces.
2. Implement. Attack it yourself first: every input surface (encodings, escapes, lengths, types, error paths). Every refusal test asserts its rule (not just "an error"); mutation-test the key rules.
3. Commit unsigned (`git -c commit.gpgsign=false commit`, `TZ=UTC`), run `make ci`, push the branch over HTTPS, open the PR through `scripts/gh-checked.sh`. The PR body has a self-attack list and a **Decisions** section.
4. Ask the reviewer (a2), then start the next independent issue.
5. Fix whole classes, not single cases; reply per thread; push; ask a2 to verify.
6. When a2 says "no S1 left" and CI is green: squash onto `main` in the worktree, print one command for the maintainer to sign that commit (one YubiKey touch), with a short summary: every decision taken in the PR, and the follow-ups.
7. After the maintainer signed: check the signed tree equals the reviewed tree, force-push the signed commit to the PR branch, wait for CI on it, then push the same commit to `main` (fast-forward; GitHub marks the PR merged). Remove the worktree.

## Review (a2)
- Round 1 is complete: go through every input surface and report each problem as a class with all its cases, in one batch. Round 2 only checks the fixes and the changed lines.
- Mark each finding **S1** or **S2**. S1 blocks: exploitable under the design's threat model, a permanent format (tokens, hashes, keys), data loss, or a broken acceptance criterion. S2 (defence in depth, false refusals, wording): fixed now if small (about 15 lines), else a follow-up issue.
- At most 2 rounds; a third only for an open S1. Then the maintainer decides.

## Definition of done (per PR)
Acceptance criteria ticked; `make ci` green locally and in CI; self-attack list in the PR; every refusal test asserts its rule; design text matches the code; no open S1.

## Decisions
- Agents decide alone when the design answers it or the choice can be undone: take the stricter option and log it in the PR's Decisions section.
- Before a PR is merged, tell the maintainer every decision the agents took in it (the Decisions section, in plain words), together with the sign command of step 6.
- The maintainer decides: permanent formats, weakening the design, new dependencies, moving scope, accepting a risk. Ask in one batch, with a recommended default, and keep working on the default.

## Never
Approve or merge on GitHub's web UI, push unsigned commits to `main`, put real names, hosts or addresses into the repo or into PR/issue texts.
