#!/usr/bin/env bash
# Test harness for scripts/perf.sh.
# Argument parsing and the environment the harness gets are checked through the
# script's dry run (-n), which prints them and runs nothing. What the script
# does with the harness's output is checked with a stand-in `go` on PATH that
# prints what the harness logs; no Docker, no harness.
#
# Compatible with bash 3.2+ (macOS system bash).

set -euo pipefail

REPO_ROOT="$(git rev-parse --show-toplevel)"
SCRIPT="$REPO_ROOT/scripts/perf.sh"
PERF_DIR="$REPO_ROOT/plugins/postgres/perf"

[[ -x "$SCRIPT" ]] || { echo "FAIL: $SCRIPT is missing or not executable"; exit 1; }

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
scratch="$(cd "$scratch" && pwd -P)"

fail() { echo "FAIL: $*"; exit 1; }
pass() { echo "PASS: $*"; }

# run_perf [VAR=value ...] -- [args ...]: runs the script from the current
# directory with only PATH, HOME, TMPDIR and the given variables set; sets
# $out (stdout and stderr) and $rc.
run_perf() {
	local envs=()
	while [[ $# -gt 0 && "$1" != "--" ]]; do
		envs+=("$1")
		shift
	done
	shift
	set +e
	out="$(env -i PATH="$PATH" HOME="$HOME" TMPDIR="$scratch" ${envs[@]+"${envs[@]}"} "$SCRIPT" "$@" 2>&1)"
	rc=$?
	set -e
}

has_line() { printf '%s\n' "$out" | grep -Fxq -- "$1"; }
has_text() { printf '%s\n' "$out" | grep -Fq -- "$1"; }

expect_line() { # expect_line <case> <line>
	has_line "$2" || fail "$1: no line '$2' in:"$'\n'"$out"
}

expect_rc() { # expect_rc <case> <code>
	[[ "$rc" == "$2" ]] || fail "$1: exit $rc, want $2; output:"$'\n'"$out"
}

cd "$REPO_ROOT"

# -h: usage on stdout, exit 0, and the dry run is documented.
run_perf -- -h
expect_rc "-h" 0
has_text "-n" || fail "-h does not document -n"
pass "-h prints the usage"

# -h and --help work in any position, and --help is documented.
for help in -h --help; do
	run_perf -- -t S -n "$help"
	expect_rc "$help after other flags" 0
	has_text "Usage: scripts/perf.sh" || fail "$help after other flags: no usage:"$'\n'"$out"
done
has_text "--help" || fail "the usage does not document --help"
run_perf -- --helpme
expect_rc "--helpme" 2
pass "-h and --help print the usage in any position"

# Defaults: nothing set, so the harness's own defaults apply; the command is
# the documented one, run in the harness's directory.
run_perf -- -n
expect_rc "defaults" 0
printf '%s\n' "$out" | grep -q '^CYODA_PERF_' && fail "defaults: a variable was set:"$'\n'"$out"
expect_line "defaults" "# CYODA_PERF_* variables: none set; the harness's defaults apply"
expect_line "defaults" "# command, in $PERF_DIR:"
expect_line "defaults" "go test -tags perf -run '^TestPerf\$' -count=1 -timeout 0 -v ."
pass "defaults set no variable and run the documented command"

# Each flag sets its variable.
run_perf -- -n -t m
expect_line "-t" "CYODA_PERF_TIER=M"
run_perf -- -n -s many-small
expect_line "-s" "CYODA_PERF_SCENARIO=many-small"
run_perf -- -n -r 3
expect_line "-r" "CYODA_PERF_REPS=3"
run_perf -- -n -k
expect_line "-k" "CYODA_PERF_KEEP=1"
run_perf -- -n -a drop
expect_line "-a" "CYODA_PERF_ACTION=drop"
run_perf -- -n -a generate
expect_line "-a generate" "CYODA_PERF_ACTION=generate"
run_perf -- -n -o overlays/documented-indexes.sql
expect_line "-o" "CYODA_PERF_OVERLAYS=$PERF_DIR/overlays/documented-indexes.sql"
pass "each flag sets its variable"

# Every other CYODA_PERF_* variable passes through unchanged; other variables
# are not listed.
run_perf CYODA_PERF_SEED=7 CYODA_PERF_CONTAINER=cyoda-perf-task-x OTHER_VAR=x -- -n -t S
expect_rc "passthrough" 0
expect_line "passthrough" "CYODA_PERF_SEED=7"
expect_line "passthrough" "CYODA_PERF_CONTAINER=cyoda-perf-task-x"
expect_line "passthrough" "CYODA_PERF_TIER=S"
has_text "OTHER_VAR" && fail "passthrough: a non-harness variable was listed"
pass "other CYODA_PERF_* variables pass through"

# A flag overrides the same variable from the environment; without the flag
# the environment's value stands.
run_perf CYODA_PERF_TIER=L CYODA_PERF_REPS=9 CYODA_PERF_OVERLAYS=mine.sql -- -n -t s -r 2
expect_line "override" "CYODA_PERF_TIER=S"
expect_line "override" "CYODA_PERF_REPS=2"
expect_line "override" "CYODA_PERF_OVERLAYS=mine.sql"
has_line "CYODA_PERF_TIER=L" && fail "override: the environment's tier survived the flag"
run_perf CYODA_PERF_KEEP=0 -- -n -k
expect_line "-k over env" "CYODA_PERF_KEEP=1"
has_line "CYODA_PERF_KEEP=0" && fail "-k over env: the environment's KEEP=0 survived the flag"
pass "a flag overrides the environment"

# Overlay paths resolve against the caller's directory first, then the
# harness's directory, to absolute paths; a missing one is a usage error.
mkdir -p "$scratch/caller/sub"
: >"$scratch/caller/cand.sql"
: >"$scratch/caller/sub/cand2.sql"
cd "$scratch/caller"
run_perf -- -n -o cand.sql,sub/cand2.sql,overlays/documented-indexes.sql
expect_rc "overlays" 0
expect_line "overlays" "CYODA_PERF_OVERLAYS=$scratch/caller/cand.sql,$scratch/caller/sub/cand2.sql,$PERF_DIR/overlays/documented-indexes.sql"
run_perf -- -n -o "$scratch/caller/cand.sql"
expect_line "absolute overlay" "CYODA_PERF_OVERLAYS=$scratch/caller/cand.sql"
run_perf -- -n -o no-such-overlay.sql
expect_rc "missing overlay" 2
has_text "no-such-overlay.sql" || fail "missing overlay: not named in the error"
pass "overlay paths resolve to absolute paths; a missing one is refused"

# Any working directory inside the repo works.
cd "$REPO_ROOT/internal"
run_perf -- -n -o overlays/documented-indexes.sql
expect_rc "subdirectory" 0
expect_line "subdirectory" "CYODA_PERF_OVERLAYS=$PERF_DIR/overlays/documented-indexes.sql"
pass "runs from a subdirectory"
cd "$REPO_ROOT"

# Usage errors exit 2.
usage_error() { # usage_error <args ...>
	run_perf -- -n "$@"
	expect_rc "usage error '$*'" 2
}
usage_error -x
usage_error -t X
usage_error -t
usage_error -s nope
usage_error -a nope
usage_error -r 0
usage_error -r abc
usage_error extra
pass "usage errors exit 2"

# Outside a git work tree (the script copied out of the repository) it says
# so and exits 1.
mkdir -p "$scratch/outside"
cp "$SCRIPT" "$scratch/outside/perf.sh"
set +e
out="$(cd "$scratch/outside" && env -i PATH="$PATH" HOME="$HOME" TMPDIR="$scratch" ./perf.sh -n 2>&1)"
rc=$?
set -e
expect_rc "outside a work tree" 1
has_text "perf.sh: not inside the cyoda-go repository" || fail "outside a work tree: no clear message:"$'\n'"$out"
pass "outside a git work tree it exits 1 with a message"

# What the script does with the harness's output, with a stand-in go that
# records its arguments and prints what the harness logs.
mkdir -p "$scratch/bin" "$scratch/out/run1"
cat >"$scratch/bin/go" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s\n' "$PWD" "$*" >"$FAKE_OUT/args"
d="$FAKE_OUT/run1"
echo "=== RUN   TestPerf"
echo "    perf_test.go:150: current/single get      0.40 ms  (1 statements)"
case "$FAKE_MODE" in
ok | failed-entry)
	printf 'summary of the run\nreport:  %s/report.md\n' "$d" >"$d/summary.md"
	echo "    perf_test.go:193: results: $d/results.json"
	echo "    perf_test.go:194: report:  $d/report.md"
	echo "    perf_test.go:195: summary: $d/summary.md"
	;;
esac
case "$FAKE_MODE" in
ok)
	echo "--- PASS: TestPerf (1.00s)"
	exit 0
	;;
failed-entry)
	echo "    perf_test.go:200: current/single get failed: boom"
	echo "--- FAIL: TestPerf (1.00s)"
	exit 1
	;;
early)
	echo "    perf_test.go:60: perf config: early failure"
	echo "--- FAIL: TestPerf (0.00s)"
	exit 1
	;;
drop)
	echo "    perf_test.go:75: dropped container cyoda-perf-x and volume cyoda-perf-x-data"
	exit 0
	;;
generate)
	echo "    perf_test.go:92: dataset ready in container cyoda-perf-x; it is kept"
	exit 0
	;;
esac
EOF
chmod +x "$scratch/bin/go"
fake() { # fake <mode> [args ...]
	local mode="$1"
	shift
	rm -f "$scratch/out/run1/"*
	set +e
	# TMPDIR ends in a slash, as macOS sets it.
	out="$(env -i PATH="$scratch/bin:$PATH" HOME="$HOME" TMPDIR="$scratch/" FAKE_OUT="$scratch/out" FAKE_MODE="$mode" \
		"$SCRIPT" "$@" 2>&1)"
	rc=$?
	set -e
}

fake ok -t S
expect_rc "run" 0
[[ "$(cat "$scratch/out/args")" == "$PERF_DIR|test -tags perf -run ^TestPerf\$ -count=1 -timeout 0 -v ." ]] ||
	fail "run: go ran as '$(cat "$scratch/out/args")'"
expect_line "run" "summary of the run"
has_text "perf_test.go:150: current/single get" || fail "run: the progress lines were not shown"
[[ -f "$scratch/out/run1/go-test.log" ]] || fail "run: the log is not in the run directory"
grep -Fq "current/single get" "$scratch/out/run1/go-test.log" || fail "run: the log lacks the output"
has_text "$scratch/out/run1/go-test.log" || fail "run: the log path is not printed"
pass "a run prints its summary and keeps its log next to it"

fake failed-entry
expect_rc "failed entry" 1
expect_line "failed entry" "summary of the run"
has_text "current/single get failed: boom" || fail "failed entry: the failure is not shown"
has_text "$scratch/out/run1/go-test.log" || fail "failed entry: the log path is not printed"
pass "a failed run exits 1 and prints its summary, the failure and the log"

fake early
expect_rc "early failure" 1
has_text "summary of the run" && fail "early failure: a summary was printed"
has_text "perf config: early failure" || fail "early failure: the failure is not shown"
log="$(printf '%s\n' "$out" | sed -n 's/^perf\.sh: full log: //p' | tail -n 1)"
[[ -n "$log" && -f "$log" ]] || fail "early failure: no log path printed, or no log there: '$log'"
[[ "$log" != *//* ]] || fail "early failure: the log path has a doubled slash: '$log'"
pass "a run that fails before measuring exits 1 and prints the failure and the log"

fake drop -a drop
expect_rc "drop" 0
has_text "dropped container cyoda-perf-x and volume cyoda-perf-x-data" || fail "drop: what happened is not said"
has_text "summary of the run" && fail "drop: a summary was printed"
pass "drop says what it did and prints no summary"

fake generate -a generate
expect_rc "generate" 0
has_text "perf.sh: dataset ready in container cyoda-perf-x; it is kept" || fail "generate: what happened is not said:"$'\n'"$out"
has_text "perf.sh: generate finished" || fail "generate: the end is not said"
has_text "summary of the run" && fail "generate: a summary was printed"
pass "generate says what it did and prints no summary"

echo "OK: scripts/perf.sh exhibits expected behavior"
