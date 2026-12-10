#!/bin/sh
# jit_test262.sh <tree>: the pinned test262 suite at compile threshold 0
# against the interpreter, on a Linux test machine. <tree> is a directory or a
# git revision of this repository. It runs bench/test262 (TestTest262 with
# -test262.results) in these modes, each in $WORK/<mode>.{txt,log}:
#
#   notag   the default build (no tag), the reference (REF)
#   interp  -tags moejs_jit with MOEJS_JIT=0 (the interpreter)
#   jit0    -tags moejs_jit, MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 MOEJS_JIT_OPT=0
#   jit1    the same with MOEJS_JIT_OPT=1
#
# and diffs every other mode's result set against REF's, test by test: the
# tests that pass in REF and do not pass in the mode (the target is none),
# the tests the mode passes and REF does not, every test whose status
# (pass, fail, skip) differs ($WORK/<mode>.diff: path, REF's status, the
# mode's), and the baseline.txt tests each mode lost.
# Every test a mode lost is run again alone in that mode (RECHECK, default
# 60 of them): a test that also fails alone under the JIT is a JIT failure,
# one that passes alone was the machine's load (test262's 10 s limit; the
# decodeURI A2.5 tests take ~10 s on any build). A test that fails alone
# only by timing out is run once more alone with a longer limit
# (SLOW_LIMIT, default 60s): passing then, it is slow under the JIT, not
# wrong, and listed apart ("slow"). The exit status is nonzero when a jit
# mode has a failure that held alone (slow ones included: the target is no
# test lost at all, so they stay visible).
#
# Environment: WORK (default a new temporary directory, kept), MODES
# (default "notag interp jit0 jit1"), REF (default notag, or interp when
# MODES has no notag), PREFIX (-test262.prefix, default the whole
# suite), CPUS (taskset list, default 0-9,11-19), MOEJS_TEST262_WORKERS
# (default 8), MOEJS_TEST262_DIR (the checkout), RECHECK, LIMIT (the
# per-test limit of the full runs and the rechecks, every mode alike;
# default the suite's 10 s). At threshold 0 every function compiles at its
# first call, so the tests that eval a script per code point (S7.4_A5,
# S7.8.5_A2.1_T2, the annexB RegExp escapes: 131,072 compiles each) take
# 6-10 s alone at idle under jit0 and jit1, against
# 0.7-2.1 s interpreted: under any load they pass the 10 s limit. GOFLAGS is
# cleared.
set -eu
[ $# -eq 1 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jit262.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
MODES=${MODES:-notag interp jit0 jit1}
case " $MODES " in *" notag "*) REF=${REF:-notag} ;; *) REF=${REF:-interp} ;; esac
PREFIX=${PREFIX:-}
CPUS=${CPUS:-0-9,11-19}
RECHECK=${RECHECK:-60}
SLOW_LIMIT=${SLOW_LIMIT:-60s}
export MOEJS_TEST262_WORKERS=${MOEJS_TEST262_WORKERS:-8}
export GOFLAGS= LC_ALL=C
unset MOEJS_JIT MOEJS_JIT_THRESHOLD MOEJS_JIT_OPT MOEJS_JIT_STATS 2>/dev/null || true

if [ -d "$1" ]; then
	T=$(cd "$1" && pwd)
else
	T=$WORK/tree
	rm -rf "$T"
	mkdir -p "$T"
	git -C "$REPO" archive "$1" | tar -x -C "$T"
fi
# The runner and its baseline come from this checkout, so a tree older than
# -test262.results runs too.
rm -rf "$T/bench/test262"
cp -r "$REPO/bench/test262" "$T/bench/test262"

envof() {
	case $1 in
	notag) echo "" ;;
	interp) echo "MOEJS_JIT=0" ;;
	jit0) echo "MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 MOEJS_JIT_OPT=0" ;;
	jit1) echo "MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 MOEJS_JIT_OPT=1" ;;
	*) echo "jit_test262.sh: unknown mode $1" >&2; exit 2 ;;
	esac
}

(cd "$T/bench" && taskset -c "$CPUS" go test -c -tags moejs_jit -o "$WORK/test262.test" ./test262/)
case " $MODES " in *" notag "*)
	(cd "$T/bench" && taskset -c "$CPUS" go test -c -o "$WORK/test262-notag.test" ./test262/) ;;
esac
binof() {
	if [ "$1" = notag ]; then echo "$WORK/test262-notag.test"; else echo "$WORK/test262.test"; fi
}

# one <mode> <out> [prefix [per-test limit]]: runs the suite (or one test)
# in a mode.
one() {
	pf= tl=
	[ -z "${3:-}" ] || pf="-test262.prefix=$3"
	[ -z "${4:-}" ] || tl="-test262.timeout=$4"
	(cd "$T/bench/test262" && taskset -c "$CPUS" env $(envof "$1") "$(binof "$1")" \
		-test.run '^TestTest262$' -test.timeout 120m -test.v $pf $tl -test262.results "$2") >"$2.log" 2>&1 || true
}

for m in $MODES; do
	echo "== $m $(date '+%T')"
	one "$m" "$WORK/$m.txt" "$PREFIX" "${LIMIT:-}"
	grep -E 'tests in .* workers' "$WORK/$m.txt.log" | sed 's/^ *//' || echo "$m: no summary line, see $WORK/$m.txt.log"
	[ -s "$WORK/$m.txt" ] || { echo "$m: no results written" >&2; tail -20 "$WORK/$m.txt.log" >&2; exit 1; }
done

status() { # status <file> <state>: the paths in that state
	awk -F '\t' -v s="$2" '$1 == s { print $2 }' "$1" | sort
}
bad=0
[ -f "$WORK/$REF.txt" ] || exit 0
status "$WORK/$REF.txt" pass >"$WORK/$REF.pass"
# path<TAB>status of a result set, sorted by path.
pathstat() { awk -F '\t' '{ print $2 "\t" $1 }' "$1" | sort -t "$(printf '\t')" -k1,1; }
pathstat "$WORK/$REF.txt" >"$WORK/$REF.ps"
for m in $MODES; do
	[ "$m" != "$REF" ] || continue
	status "$WORK/$m.txt" pass >"$WORK/$m.pass"
	comm -23 "$WORK/$REF.pass" "$WORK/$m.pass" >"$WORK/$m.lost"
	comm -13 "$WORK/$REF.pass" "$WORK/$m.pass" >"$WORK/$m.gained"
	pathstat "$WORK/$m.txt" >"$WORK/$m.ps"
	join -t "$(printf '\t')" -a1 -a2 -e missing -o 0,1.2,2.2 "$WORK/$REF.ps" "$WORK/$m.ps" |
		awk -F '\t' '$2 != $3' >"$WORK/$m.diff"
	echo "== $m vs $REF: $(wc -l <"$WORK/$REF.ps") and $(wc -l <"$WORK/$m.ps") results, $(wc -l <"$WORK/$m.diff") differ in status ($m.diff); $(wc -l <"$WORK/$m.lost") pass in $REF and not in $m, $(wc -l <"$WORK/$m.gained") the other way"
	: >"$WORK/$m.real"
	: >"$WORK/$m.load"
	: >"$WORK/$m.slow"
	k=0
	while IFS= read -r p; do
		k=$((k + 1))
		msg=$(awk -F '\t' -v p="$p" '$2 == p { print $3 }' "$WORK/$m.txt")
		if [ $k -gt "$RECHECK" ]; then
			printf '%s\t(not rechecked)\t%s\n' "$p" "$msg" >>"$WORK/$m.real"
			continue
		fi
		f=${p% \[sloppy\]}
		one "$m" "$WORK/re.txt" "$f" "${LIMIT:-}"
		if awk -F '\t' -v p="$p" '$2 == p && $1 == "pass" { ok = 1 } END { exit !ok }' "$WORK/re.txt"; then
			printf '%s\t%s\n' "$p" "$msg" >>"$WORK/$m.load"
		else
			msg=$(awk -F '\t' -v p="$p" '$2 == p { print $3 }' "$WORK/re.txt")
			case $msg in
			timeout*)
				# Alone and still past the limit: once more with a longer
				# one, and the interpreter's time beside it.
				t0=$(date +%s%N)
				one "$m" "$WORK/re-slow.txt" "$f" "$SLOW_LIMIT"
				t1=$(date +%s%N)
				one "$REF" "$WORK/re-ref.txt" "$f" "$SLOW_LIMIT"
				t2=$(date +%s%N)
				if awk -F '\t' -v p="$p" '$2 == p && $1 == "pass" { ok = 1 } END { exit !ok }' "$WORK/re-slow.txt"; then
					printf '%s\tpasses with a %s limit: %s s under %s, %s s in %s (both runs of the file)\n' "$p" "$SLOW_LIMIT" \
						"$(echo "($t1 - $t0) / 1000000000" | bc -l | xargs printf '%.1f')" "$m" \
						"$(echo "($t2 - $t1) / 1000000000" | bc -l | xargs printf '%.1f')" >>"$WORK/$m.slow"
					continue
				fi
				;;
			esac
			printf '%s\t%s\n' "$p" "$msg" >>"$WORK/$m.real"
		fi
	done <"$WORK/$m.lost"
	if [ -s "$WORK/$m.real" ]; then
		bad=1
		echo "$m: $(wc -l <"$WORK/$m.real") lost against $REF (they fail alone too):"
		sed 's/^/  /' "$WORK/$m.real" | head -60
	fi
	if [ -s "$WORK/$m.slow" ]; then
		bad=1
		echo "$m: $(wc -l <"$WORK/$m.slow") slow in $m (time out alone at the 10 s limit, pass with $SLOW_LIMIT):"
		sed 's/^/  /' "$WORK/$m.slow" | head -30
	fi
	[ ! -s "$WORK/$m.load" ] || echo "$m: $(wc -l <"$WORK/$m.load") passed alone (load): $(cut -f1 "$WORK/$m.load" | head -10 | tr '\n' ';')"
	[ ! -s "$WORK/$m.gained" ] || echo "$m: pass in $m only: $(head -10 "$WORK/$m.gained" | tr '\n' ';')"
	# Status changes that are neither a lost nor a gained pass (fail and
	# skip trading places, a test missing from one set).
	awk -F '\t' '$2 != "pass" && $3 != "pass"' "$WORK/$m.diff" >"$WORK/$m.other"
	if [ -s "$WORK/$m.other" ]; then
		bad=1
		echo "$m: $(wc -l <"$WORK/$m.other") other status changes against $REF (path, $REF, $m):"
		sed 's/^/  /' "$WORK/$m.other" | head -20
	fi
done
for m in $MODES; do
	l=$(grep -oE '[0-9]+ baseline tests no longer pass' "$WORK/$m.txt.log" || echo "0 baseline tests no longer pass")
	echo "$m vs baseline.txt: $l"
done
echo "outputs in $WORK"
exit $bad
