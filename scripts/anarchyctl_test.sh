#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests examples/scripts/anarchyctl with stubs for id and systemd-run on
# PATH: it refuses non-root callers and unknown subcommands before starting
# anything, and passes the arguments to the transient unit unchanged.
set -eu
src=$(cd "$(dirname "$0")/.." && pwd)
ctl="$src/examples/scripts/anarchyctl"
tmp=$(mktemp -d)
trap 'rm -rf -- "${tmp:?}"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/id" <<'EOF'
#!/bin/sh
echo "$STUB_UID"
EOF
# Each call appends its arguments, one per line, then a line "--end";
# exit code STUB_CODE (default 7).
cat >"$tmp/bin/systemd-run" <<'EOF'
#!/bin/sh
{ for a in "$@"; do printf '%s\n' "$a"; done; echo --end; } >>"$STUB_LOG"
exit "${STUB_CODE:-7}"
EOF
chmod +x "$tmp/bin/id" "$tmp/bin/systemd-run"
log="$tmp/log"
fails=0

# expect <want exit> <want stderr part> <uid> <args…>: and nothing started.
refused() {
	want=$1 part=$2 uid=$3
	shift 3
	rm -f "$log"
	code=0
	err=$(PATH="$tmp/bin:$PATH" STUB_UID=$uid STUB_LOG=$log "$ctl" "$@" 2>&1 >/dev/null) || code=$?
	if [ "$code" != "$want" ] || ! printf '%s' "$err" | grep -qF "$part" || [ -e "$log" ]; then
		echo "anarchyctl_test: FAIL refused($uid $*): exit $code, stderr: $err" >&2
		fails=$((fails + 1))
	fi
}
refused 2 "run as root" 1000 check
refused 2 "usage: anarchyctl" 0
refused 2 "unknown subcommand" 0 core
refused 2 "unknown subcommand" 0 api
refused 2 "unknown subcommand" 0 version
refused 2 "unknown subcommand" 0 --help
refused 2 "unknown subcommand" 0 " check"
refused 2 "unknown subcommand" 0 "check;id"
refused 2 "unknown subcommand" 0 "resume;id"
refused 2 "unknown subcommand" 0 migrates
refused 2 "unknown subcommand" 0 cancels
refused 2 "unknown subcommand" 0 "cancel --request x"
refused 2 "unknown subcommand" 0 Cancel
refused 2 "unknown subcommand" 0 tenants
refused 2 "unknown subcommand" 0 "tenant pause x"
refused 2 "unknown subcommand" 0 Tenant
refused 2 "unknown subcommand" 0 pause
refused 2 "unknown subcommand" 0 status
refused 2 "unknown subcommand" 0 nomails
refused 2 "unknown subcommand" 0 "nomail --remove -"
refused 2 "unknown subcommand" 0 warms
refused 2 "unknown subcommand" 0 "warm --tenant x"
refused 2 "run as root" 1000 warm
refused 2 "run as root" 1000 nomail --remove -
refused 2 "run as root" 1000 cancel --request x
refused 2 "run as root" 1000 tenant pause x

# check first runs the live probe in the helper's unit; when it fails,
# check stops with its exit code and the CLI unit is not started.
rm -f "$log"
code=0
PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log "$ctl" check || code=$?
if [ "$code" != 7 ] || [ "$(grep -c -- '^--end$' "$log")" != 1 ] || ! grep -q '^--unit=anarchy-provision-[0-9][0-9]*$' "$log" ||
	[ "$(sed -n '/^--$/,$p' "$log" | sed -n '2,3p')" != "/usr/local/lib/anarchy/anarchy-provision
probe" ] || grep -q anarchy-cli "$log"; then
	echo "anarchyctl_test: FAIL check with a failing probe: exit $code:" >&2
	cat "$log" >&2
	fails=$((fails + 1))
fi

# A known subcommand starts the unit with its fixed options and the
# arguments unchanged (no shell), and its exit code comes back.
rm -f "$log"
code=0
# shellcheck disable=SC2016 # the literal $(...) must reach the unit unexpanded
PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log STUB_CODE=0 "$ctl" check 'a b' '$(touch x)' '--unit=evil' || code=$?
sed -i '1,/^--end$/d' "$log" # the probe's call, checked above
# shellcheck disable=SC2016 # literal
want='--unit=anarchy-cli
--service-type=exec
--quiet
--wait
--pipe
--collect
--description=anarchy CLI
-p
RuntimeMaxSec=30min
--
/usr/local/bin/anarchy
check
a b
$(touch x)
--unit=evil
--end'
if [ "$code" != 0 ] || [ "$(cat "$log")" != "$want" ] || [ -e x ] || [ -e "$tmp/x" ]; then
	echo "anarchyctl_test: FAIL check: exit $code, argv:" >&2
	cat "$log" >&2
	fails=$((fails + 1))
fi

# The other allowed subcommands reach the unit the same way.
for sub in resume migrate cancel tenant nomail warm; do
	: >"$log"
	code=0
	PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log "$ctl" "$sub" --x || code=$?
	if [ "$code" != 7 ] || [ "$(tail -n 4 "$log")" != "/usr/local/bin/anarchy
$sub
--x
--end" ]; then
		echo "anarchyctl_test: FAIL $sub: exit $code" >&2
		fails=$((fails + 1))
	fi
	# Only migrate may write, and only to the copy place (design 3.5).
	rw=$(grep -c '^ReadWritePaths=' "$log" || true)
	if [ "$sub" = migrate ]; then
		ok=$([ "$rw" = 1 ] && [ "$(tail -n 7 "$log" | head -n 3)" = "-p
ReadWritePaths=/var/lib/anarchy-migrate
--" ] && echo y || true)
	else
		ok=$([ "$rw" = 0 ] && echo y || true)
	fi
	# Only warm gets the longer limit.
	max=30min
	[ "$sub" != warm ] || max=3h
	if [ "$(grep -c '^RuntimeMaxSec=' "$log")" != 1 ] || ! grep -qx "RuntimeMaxSec=$max" "$log"; then
		echo "anarchyctl_test: FAIL $sub: limit, want $max:" >&2
		cat "$log" >&2
		fails=$((fails + 1))
	fi
	if [ "$ok" != y ]; then
		echo "anarchyctl_test: FAIL $sub: write paths:" >&2
		cat "$log" >&2
		fails=$((fails + 1))
	fi
done

# tenant add, show and set go to the root helper's unit, arguments
# unchanged; tenant pause and resume (and anything else) to the CLI's.
for verb in add show set; do
	: >"$log"
	code=0
	# shellcheck disable=SC2016 # the literal $(...) must reach the unit unexpanded
	PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log "$ctl" tenant "$verb" 'a b' '$(touch x)' || code=$?
	# shellcheck disable=SC2016 # literal
	want="--service-type=exec
--quiet
--wait
--pipe
--collect
--description=anarchy provision
-p
RuntimeMaxSec=10min
--
/usr/local/lib/anarchy/anarchy-provision
tenant
$verb
a b
\$(touch x)
--end"
	if [ "$code" != 7 ] || ! grep -qx -- '--unit=anarchy-provision-[0-9][0-9]*' "$log" || [ "$(sed 1d "$log")" != "$want" ] || [ -e x ] || [ -e "$tmp/x" ]; then
		echo "anarchyctl_test: FAIL tenant $verb: exit $code, argv:" >&2
		cat "$log" >&2
		fails=$((fails + 1))
	fi
done
for verb in pause resume Add "add " add2 ""; do
	: >"$log"
	PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log "$ctl" tenant "$verb" x || true
	if ! grep -qx -- '--unit=anarchy-cli' "$log" || grep -q 'anarchy-provision' "$log"; then
		echo "anarchyctl_test: FAIL tenant '$verb' did not go to anarchy-cli" >&2
		fails=$((fails + 1))
	fi
done
: >"$log"
PATH="$tmp/bin:$PATH" STUB_UID=0 STUB_LOG=$log "$ctl" tenant || true
if ! grep -qx -- '--unit=anarchy-cli' "$log"; then
	echo "anarchyctl_test: FAIL tenant without a verb did not go to anarchy-cli" >&2
	fails=$((fails + 1))
fi
refused 2 "run as root" 1000 tenant add x
refused 2 "run as root" 1000 tenant set x

[ "$fails" -eq 0 ] || exit 1
echo "anarchyctl_test: ok"
