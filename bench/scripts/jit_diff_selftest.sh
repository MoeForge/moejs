#!/bin/sh
# jit_diff_selftest.sh [tree]: checks that the differential test can fail,
# on a Linux test machine. <tree> is a directory or a git revision of this
# repository (default HEAD). A differential test that cannot fail proves
# nothing: "it did not fail" is evidence only once it is shown able to.
#
# The mutants (bench/jitdiff/mutants.go; jitdiff -mutants lists them) are
# deliberate miscompiles of the tree's JIT: each replaces one line of one
# function of engine/jit_*.go so that one opcode gives a wrong result for
# one shape of input when it runs as native code (an arithmetic template,
# a compare-and-branch, a property template, the native call entry, an exit
# helper's Go side), and one control (imul-env) checks that the workers get
# their mode's environment. Each is added through go build -overlay, so
# nothing in the checkout or the tree changes. Then
#
#   - the clean build, interp against jit0 and jit1 over CLEAN_SEEDS seeds,
#     must report no difference;
#   - for each mutant, jitdiff (interp against jit0) must report a
#     difference within SEEDS seeds (it stops at the first) and minimize it
#     to at most MAXLINES lines and at most a fifth of the program's, and
#     the minimized program must still differ when replayed (the generator's
#     8-line dump helper stays in a reproducer whose difference is only in
#     a value it prints, hence 30);
#   - for each mutant, FuzzJITDiff (go test -fuzz, its workers the mutated
#     jitdiff) must fail within FUZZTIME, from an empty corpus, and the
#     program it failed on must minimize as far.
#
# A mutant whose line is no longer in the tree is stale: the self-test fails
# and says which, so that it is updated rather than silently dropped.
#
# Environment: WORK (default a new temporary directory, kept), SEEDS
# (default 2000, as jit_test.sh's jitdiff part), CLEAN_SEEDS (default 300),
# MUTANTS (default every mutant), MAXLINES (default 30),
# FUZZTIME (default 120s; 0 skips the fuzz phase), CPUS (default
# 0-9,11-19). The last line is "jit_diff_selftest: ok" or a FAIL; a line
# "selftest summary: ..." has one entry per check.
set -eu
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jitdiffself.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
SEEDS=${SEEDS:-2000}
CLEAN_SEEDS=${CLEAN_SEEDS:-300}
MAXLINES=${MAXLINES:-30}
FUZZTIME=${FUZZTIME:-120s}
CPUS=${CPUS:-0-9,11-19}
REV=${1:-HEAD}
export GOFLAGS=
unset MOEJS_JIT MOEJS_JIT_THRESHOLD MOEJS_JIT_OPT MOEJS_JIT_STATS 2>/dev/null || true

pin() { taskset -c "$CPUS" "$@"; }

if [ -d "$REV" ]; then
	T=$(cd "$REV" && pwd)
else
	T=$WORK/tree
	rm -rf "$T"
	mkdir -p "$T"
	git -C "$REPO" archive "$REV" | tar -x -C "$T"
fi
# This checkout's jitdiff, against the tree's engine (bench/go.mod there
# replaces moejs with the tree).
rm -rf "$T/bench/jitdiff"
cp -r "$REPO/bench/jitdiff" "$T/bench/jitdiff"
[ -f "$T/engine/jit_lower.go" ] || { echo "jit_diff_selftest: FAIL: no JIT code in $T/engine (nothing to mutate)"; exit 1; }

(cd "$T/bench" && pin go build -tags moejs_jit -o "$WORK/jd" ./jitdiff/cmd/jitdiff)
# The differential mutants only: the barrier mutants (kind "tests") are the
# GC matrix's (jit_gcmatrix.sh MUTANTS).
MUTANTS=${MUTANTS:-$("$WORK/jd" -mutants | awk -F'\t' '$2 == "diff" { print $1 }' | tr '\n' ' ')}

bad=0
sum=
fail() {
	echo "jit_diff_selftest: FAIL: $*"
	bad=1
}

# The clean build.
set +e
pin "$WORK/jd" -n "$CLEAN_SEEDS" -modes interp,jit0,jit1 -j 8 -out "$WORK/clean-fails" >"$WORK/clean.log" 2>&1
rc=$?
set -e
cl=$(grep '^jitdiff: ' "$WORK/clean.log" | sed 's/ (modes.*//; s/^jitdiff: //')
echo "clean: $cl"
if [ $rc != 0 ]; then
	fail "the clean build reports differences or failed (exit $rc, $WORK/clean.log)"
	sum="clean FAIL($cl)"
else
	sum="clean $(echo "$cl" | grep -oE '[0-9]+ programs compared, [0-9]+ skipped, [0-9]+ differ, [0-9]+ slow(, [0-9]+ over the heap guard)?')"
fi

# minimized <dir>: the line count of the first minimized program in dir,
# or nothing.
minimized() {
	m=$(ls "$1"/*.min.js 2>/dev/null | head -1)
	[ -n "$m" ] && wc -l <"$m" | tr -d ' '
	true
}

# small <lines> <original program>: whether a minimized program of that
# many lines is small: at most MAXLINES, and at most a fifth of the
# original's.
small() {
	[ -n "$1" ] && [ "$1" -le "$MAXLINES" ] && [ $(($1 * 5)) -le "$(wc -l <"$2")" ]
}

# The fuzz phase's build cache, of its own: each mutant's fuzzing starts
# from the target's generated seed corpus only, with nothing another
# mutant's run (or another fuzzing session on the machine) cached in
# $GOCACHE/fuzz (go clean -fuzzcache would empty everybody's). The first
# fuzz build fills it (the instrumented standard library, once).
FC=$WORK/gocache
mkdir -p "$FC"

for name in $MUTANTS; do
	D=$WORK/mut-$name
	rm -rf "$D"
	mkdir -p "$D"
	if ! "$WORK/jd" -mutate "$name" -tree "$T" -out "$D/ov" >"$D/mutate.log" 2>&1; then
		fail "mutant $name does not apply: $(cat "$D/mutate.log")"
		sum="$sum; $name STALE"
		continue
	fi
	if ! (cd "$T/bench" && pin go build -tags moejs_jit -overlay "$D/ov/overlay.json" -o "$D/jd" ./jitdiff/cmd/jitdiff) >"$D/build.log" 2>&1; then
		fail "mutant $name does not build ($D/build.log)"
		sum="$sum; $name BUILD"
		continue
	fi
	ent="$name"

	# jitdiff over the seeds.
	set +e
	pin "$D/jd" -n "$SEEDS" -modes interp,jit0 -j 8 -maxfails 1 -out "$D/fails" >"$D/jitdiff.log" 2>&1
	rc=$?
	set -e
	js=$(grep '^jitdiff: ' "$D/jitdiff.log" | sed 's/ (modes.*//; s/^jitdiff: //')
	if [ $rc = 0 ]; then
		fail "mutant $name: jitdiff reports no difference in $SEEDS seeds ($js)"
		ent="$ent jitdiff MISSED"
	elif [ $rc != 1 ]; then
		fail "mutant $name: jitdiff failed (exit $rc, $D/jitdiff.log)"
		ent="$ent jitdiff ERROR"
	else
		seed=$(ls "$D/fails"/*.min.js 2>/dev/null | head -1 | sed 's,.*/,,; s,\.min\.js,,')
		n=$(minimized "$D/fails")
		# The minimized program must still tell the modes apart.
		set +e
		pin "$D/jd" -replay "$D/fails/$seed.min.js" -modes interp,jit0 -j 1 -minimize=false >"$D/replay.log" 2>&1
		rrc=$?
		set -e
		o=$(wc -l <"$D/fails/$seed.js" | tr -d ' ')
		echo "mutant $name: jitdiff found it: $js; $seed minimized from $o to $n lines (replay exit $rrc)"
		ent="$ent jitdiff $seed:${o}->${n}l"
		if ! small "$n" "$D/fails/$seed.js"; then
			fail "mutant $name: the minimized program has ${n:-no} lines of $o: more than $MAXLINES, or more than a fifth"
		fi
		if [ $rrc != 1 ]; then
			fail "mutant $name: the minimized program no longer differs (replay exit $rrc, $D/replay.log)"
			ent="$ent(replay-ok?)"
		fi
	fi

	# FuzzJITDiff, its workers the mutated build.
	if [ "$FUZZTIME" != 0 ]; then
		rm -rf "$FC/fuzz" "$T/bench/jitdiff/testdata/fuzz"
		t0=$(date +%s)
		set +e
		(cd "$T/bench" && pin env GOCACHE="$FC" JITDIFF_WORKER="$D/jd" JITDIFF_MODES=jit0 JITDIFF_LIMIT=2s \
			JITDIFF_FAILDIR="$D/fuzzfails" go test -tags moejs_jit -run '^$' -fuzz '^FuzzJITDiff$' \
			-fuzztime "$FUZZTIME" -fuzzminimizetime 0 -parallel 4 ./jitdiff/) >"$D/fuzz.log" 2>&1
		rc=$?
		set -e
		t1=$(date +%s)
		f=$(ls "$D/fuzzfails"/*.js 2>/dev/null | head -1)
		if [ $rc = 0 ]; then
			fail "mutant $name: FuzzJITDiff found nothing in $FUZZTIME"
			ent="$ent; fuzz MISSED"
		elif [ -z "$f" ]; then
			fail "mutant $name: FuzzJITDiff failed but wrote no program (exit $rc, $D/fuzz.log)"
			ent="$ent; fuzz ERROR"
		else
			set +e
			pin "$D/jd" -replay "$f" -modes interp,jit0 -j 1 -maxfails 1 -out "$D/fuzzmin" >"$D/fuzzmin.log" 2>&1
			mrc=$?
			set -e
			n=$(minimized "$D/fuzzmin")
			o=$(wc -l <"$f" | tr -d ' ')
			echo "mutant $name: FuzzJITDiff found it in $((t1 - t0)) s (go test included); minimized from $o to ${n:-?} lines (replay exit $mrc)"
			ent="$ent; fuzz $((t1 - t0))s:${o}->${n:-?}l"
			if [ $mrc != 1 ] || ! small "$n" "$f"; then
				fail "mutant $name: the fuzzer's program does not minimize to at most $MAXLINES lines and a fifth (replay exit $mrc, ${n:-no} of $o lines, $D/fuzzmin.log)"
			fi
		fi
	fi
	sum="$sum; $ent"
done
rm -rf "$T/bench/jitdiff/testdata/fuzz"

echo "selftest summary: $sum"
echo "outputs in $WORK"
if [ $bad = 0 ]; then
	echo "jit_diff_selftest: ok"
else
	echo "jit_diff_selftest: FAIL"
fi
exit $bad
