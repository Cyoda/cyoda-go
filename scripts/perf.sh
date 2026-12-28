#!/usr/bin/env bash
# Run the PostgreSQL plugin's performance harness (plugins/postgres/perf) and
# print its summary. A manual tool: no Makefile target or CI job runs it.
# plugins/postgres/perf/README.md describes the harness and every variable.
#
# Compatible with bash 3.2+ (macOS system bash).
set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/perf.sh [-t S|M|L] [-s scenario] [-o overlay.sql[,overlay.sql...]]
                       [-p true|false] [-r reps] [-k] [-a run|generate|drop] [-n] [-h|--help]

Runs the PostgreSQL perf harness (go test -tags perf -run '^TestPerf$' in
plugins/postgres/perf), showing its progress, then prints the run's summary:
the test metadata and each catalog entry's time per layout, for a connection's
first calls (custom plans) and for its settled ones (the plans the server
chooses).

  -t tier      S, M or L                          CYODA_PERF_TIER
  -s scenario  single, many-small, one-large or new-tenant
                                                  CYODA_PERF_SCENARIO
  -o overlays  comma-separated SQL files, one candidate layout each; a path
               is looked up in the current directory, then in
               plugins/postgres/perf                CYODA_PERF_OVERLAYS
  -p mode      installation mode of the dataset: with the period table (true,
               the default) or without it (false)
                                                  CYODA_PERF_ENTITY_PERIODS
  -r reps      repetitions, at least 1            CYODA_PERF_REPS
  -k           keep the dataset this run creates  CYODA_PERF_KEEP=1
  -a action    run (default), generate (prepare and keep the dataset) or
               drop (remove its container and volume)
                                                  CYODA_PERF_ACTION
  -n           dry run: print the CYODA_PERF_* variables and the command the
               harness would run with, and exit
  -h, --help   this help

A flag overrides the same variable from the environment; every other
CYODA_PERF_* variable in the environment is passed to the harness unchanged
(e.g. CYODA_PERF_CONTAINER, CYODA_PERF_OUT).

The full go test output is kept in a log file; after a run that wrote
results it is moved into the run's directory as go-test.log. Docker must be
running.

Exit status: 0 success, 1 the harness failed (or the script is not in a
checkout of the repository), 2 usage error.
EOF
}

die_usage() {
	echo "perf.sh: $*" >&2
	echo "Run scripts/perf.sh -h for the usage." >&2
	exit 2
}

if ! ROOT="$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --show-toplevel 2>/dev/null)"; then
	echo "perf.sh: not inside the cyoda-go repository: run scripts/perf.sh from a checkout" >&2
	exit 1
fi
PERF_DIR="$ROOT/plugins/postgres/perf"
CALLER_DIR="$(pwd -P)"

# abs_path <file>: the file's absolute path, links in its directory resolved.
abs_path() {
	printf '%s/%s\n' "$(cd "$(dirname "$1")" && pwd -P)" "$(basename "$1")"
}

# resolve_overlay <path>: an overlay file's absolute path; a relative path is
# looked up in the caller's directory, then in the harness's.
resolve_overlay() {
	local p="$1"
	if [[ "$p" == /* ]]; then
		[[ -f "$p" ]] && { abs_path "$p"; return 0; }
	elif [[ -f "$CALLER_DIR/$p" ]]; then
		abs_path "$CALLER_DIR/$p"
		return 0
	elif [[ -f "$PERF_DIR/$p" ]]; then
		abs_path "$PERF_DIR/$p"
		return 0
	fi
	die_usage "overlay $p not found (looked in $CALLER_DIR and $PERF_DIR)"
}

dry_run=0
# "-:" lets getopts read --help: the option "-" with the argument "help".
while getopts ":t:s:o:p:r:ka:nh-:" opt; do
	case "$opt" in
	t)
		tier="$(printf '%s' "$OPTARG" | tr '[:lower:]' '[:upper:]')"
		case "$tier" in
		S | M | L) export CYODA_PERF_TIER="$tier" ;;
		*) die_usage "-t: unknown tier '$OPTARG' (S, M, L)" ;;
		esac
		;;
	s)
		case "$OPTARG" in
		single | many-small | one-large | new-tenant) export CYODA_PERF_SCENARIO="$OPTARG" ;;
		*) die_usage "-s: unknown scenario '$OPTARG' (single, many-small, one-large, new-tenant)" ;;
		esac
		;;
	o)
		resolved=""
		IFS=',' read -r -a parts <<<"$OPTARG"
		for part in ${parts[@]+"${parts[@]}"}; do
			[[ -n "$part" ]] || continue
			abs="$(resolve_overlay "$part")" || exit 2
			resolved="${resolved:+$resolved,}$abs"
		done
		[[ -n "$resolved" ]] || die_usage "-o: no overlay given"
		export CYODA_PERF_OVERLAYS="$resolved"
		;;
	p)
		case "$OPTARG" in
		true | false) export CYODA_PERF_ENTITY_PERIODS="$OPTARG" ;;
		*) die_usage "-p: unknown mode '$OPTARG' (true, false)" ;;
		esac
		;;
	r)
		[[ "$OPTARG" =~ ^[1-9][0-9]*$ ]] || die_usage "-r: '$OPTARG' is not a whole number of at least 1"
		export CYODA_PERF_REPS="$OPTARG"
		;;
	k) export CYODA_PERF_KEEP=1 ;;
	a)
		case "$OPTARG" in
		run | generate | drop) export CYODA_PERF_ACTION="$OPTARG" ;;
		*) die_usage "-a: unknown action '$OPTARG' (run, generate, drop)" ;;
		esac
		;;
	n) dry_run=1 ;;
	h)
		usage
		exit 0
		;;
	-)
		[[ "$OPTARG" == "help" ]] || die_usage "unknown option --$OPTARG"
		usage
		exit 0
		;;
	:) die_usage "-$OPTARG needs a value" ;;
	*) die_usage "unknown option -$OPTARG" ;;
	esac
done
shift $((OPTIND - 1))
[[ $# -eq 0 ]] || die_usage "unexpected argument '$1'"

action="${CYODA_PERF_ACTION:-run}"

if [[ "$dry_run" == 1 ]]; then
	vars="$(env | grep '^CYODA_PERF_' | sort || true)"
	if [[ -n "$vars" ]]; then
		echo "# CYODA_PERF_* variables:"
		printf '%s\n' "$vars"
	else
		echo "# CYODA_PERF_* variables: none set; the harness's defaults apply"
	fi
	echo "# command, in $PERF_DIR:"
	echo "go test -tags perf -run '^TestPerf\$' -count=1 -timeout 0 -v ."
	exit 0
fi

tmp="${TMPDIR:-/tmp}"
log="$(mktemp "${tmp%/}/cyoda-perf.XXXXXX")"
echo "perf.sh: logging the full output to $log"

set +e
(cd "$PERF_DIR" && go test -tags perf -run '^TestPerf$' -count=1 -timeout 0 -v .) 2>&1 | tee "$log"
status="${PIPESTATUS[0]}"
set -e

# The harness logs "summary: <path>" once it has written the summary; a line
# of go test -v output reads "    <file>.go:<line>: <message>".
summary="$(sed -n -E 's/^[[:space:]]*[A-Za-z0-9_]+\.go:[0-9]+: summary: //p' "$log" | tail -n 1)"

if [[ -n "$summary" && -d "$(dirname "$summary")" && ! -e "$(dirname "$summary")/go-test.log" ]]; then
	if mv "$log" "$(dirname "$summary")/go-test.log"; then
		log="$(dirname "$summary")/go-test.log"
	fi
fi

print_summary() {
	if [[ -n "$summary" && -f "$summary" ]]; then
		echo
		cat "$summary"
	fi
}

if [[ "$status" != 0 ]]; then
	print_summary
	echo
	echo "perf.sh: the harness failed (go test exit $status); the last lines of its output:"
	tail -n 20 "$log"
	echo "perf.sh: full log: $log"
	exit 1
fi

case "$action" in
drop | generate)
	echo
	sed -n -E 's/^[[:space:]]*[A-Za-z0-9_]+\.go:[0-9]+: ((dropped container|dataset ready in container) .*)$/perf.sh: \1/p' "$log"
	echo "perf.sh: $action finished; it measures nothing, so there is no summary."
	echo "perf.sh: full log: $log"
	;;
*)
	if [[ -z "$summary" || ! -f "$summary" ]]; then
		echo "perf.sh: the harness passed but logged no summary; full log: $log" >&2
		exit 1
	fi
	print_summary
	echo "perf.sh: full log: $log"
	;;
esac
