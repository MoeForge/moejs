#!/bin/sh
# jit_gcmatrix.sh <tree>: the GC stress matrix of the JIT, on a Linux
# test machine. <tree> is a directory or a git revision of this
# repository. With the JIT on at threshold 0 and OPT=1 (JITENV), it runs
#
#   - the engine's JIT tests: go test -tags moejs_jit -run "$ENGINE_RUN"
#     ./engine (default the tests whose names start with JIT or Jit);
#   - the jitdiff corpus: seeds 1..$SEEDS (default 150) of bench/jitdiff,
#     the interpreter against jit0 and jit1 (JDMODES), in workers that
#     inherit the cell's GOMAXPROCS, GOGC and GODEBUG (and XENV)
#
# in every cell of GOMAXPROCS {1,4,8} x GOGC=1 x GODEBUG {none,
# gccheckmark=1, gcstoptheworld=2, asyncpreemptoff=1}, each with CHURN
# (default 2) goroutines allocating and dropping linked garbage beside it
# (GODEBUG gcstoptheworld=1 under GOMAXPROCS=1 is left out: it hangs a pure
# Go control too). The churn comes from a file added to
# the engine's tests through -overlay, so the checkout is not touched.
#
# Every cell gets a line in $WORK/matrix.txt: its exit status, the time, the
# failing tests and the jitdiff summary. The exit status is nonzero when any
# cell failed. GODEBUG=gcstoptheworld=2 runs every collection twice, stopped,
# with GOGC=1: a program then takes minutes, so the jitdiff part of those
# cells runs DEBUG_SEEDS seeds (default 20) with a 120 s limit per program;
# a JIT run that hits the limit counts as slow, not as a difference.
#
# Each engine test runs in a process of its own, ENGINE_PAR (default 6) at a
# time, or DEBUG_PAR (default 4) in the gcstoptheworld cells, each bounded by
# CELL_TIMEOUT (default 1500 s), or by DEBUG_TIMEOUT (default 1800 s) in the
# gcstoptheworld cells. A process that reaches its limit gets SIGQUIT, so its
# log ends in a goroutine dump, and runs again alone (nothing else of the
# matrix beside it) with the same limit: if it passes alone it is listed as
# slow and the cell stays ok, if not the cell fails with both dumps. Why:
# with gcstoptheworld=2, GOGC=1 and a goroutine calling runtime.GC in a loop
# (the unit tests' collection pass), a process slows down far more than the
# CPUs are oversubscribed: with 18 such processes on 4 CPUs, GetProp (15 s
# alone) timed out at 900 s in 4 of 6 runs, and so did a pure Go control
# with no JIT code running (the same loop beside interpreted calls, 15 s
# alone) in 3 of 6. The tests matching SPLIT (default ^TestJITUnit) run one
# process per subtest instead: under gcstoptheworld=2 TestJITUnitArith's
# 115 cases took 48 min and more under GOMAXPROCS=4 in one process.
# Their subtests are listed by one run of each with the JIT on and no
# GODEBUG before the matrix; a test whose listing run fails stays whole.
#
# Environment: WORK (default a new temporary directory, kept), CPUS (default
# 0-9,11-19), PROCS (default "1 4 8"), DEBUGS (default "none gccheckmark=1
# gcstoptheworld=2 asyncpreemptoff=1"), ENGINE_RUN, ENGINE_SKIP, SPLIT, SUB_SKIP
# (an extended regexp of Test/sub names the split leaves out, default none),
# ENGINE_PAR, DEBUG_PAR, SEEDS, CHURN, CELL_TIMEOUT, DEBUG_TIMEOUT, JITENV,
# JDMODES (the jitdiff modes, default interp,jit0,jit1; interp,jit0 for the
# B1 cells), XENV (more environment, space-separated, for the engine's
# processes and the jitdiff workers alike, which take no MOEJS_JIT* setting
# from their parent: MOEJS_JIT_WBEXIT=1 for the B1 cells with the write
# barrier as an exit), MUTANTS (barrier mutants of bench/jitdiff/mutants.go,
# kind "tests": "all" or names; default none).
#
# MUTANTS: after the matrix, each mutant's engine test binary (the tree with
# the mutant's overlay, and the churn) runs the mutant's own tests (its
# Tests pattern, MUT_SECS seconds of stress, default 30) in every cell of
# PROCS x MUT_DEBUGS (default gccheckmark=1) whose GOMAXPROCS is at least
# MUT_MINPROCS (default 1). Each mutant must fail in at least one of its
# cells and the clean binary must pass the same tests in all of them; the
# lines go to $WORK/mutants.txt, and a mutant no cell caught fails the
# matrix. (wb-M3 is caught at GOMAXPROCS 4 and 8, not at 1.)
set -eu
[ $# -eq 1 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jitgc.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
CPUS=${CPUS:-0-9,11-19}
PROCS=${PROCS:-1 4 8}
DEBUGS=${DEBUGS:-none gccheckmark=1 gcstoptheworld=2 asyncpreemptoff=1}
ENGINE_RUN=${ENGINE_RUN:-^Test(JIT|Jit)}
# Tests too slow for GOGC=1 with gccheckmark on one CPU with no JIT at all
# (TestGeneratorLimits builds a million-deep yield* chain: 0.14 s, 200 s
# under GOMAXPROCS=1 GOGC=1 GODEBUG=gccheckmark=1, with no JIT code):
# -test.skip, so a cell measures the JIT, not them.
ENGINE_SKIP=${ENGINE_SKIP:-^TestGeneratorLimits$}
SPLIT=${SPLIT:-^TestJITUnit}
SEEDS=${SEEDS:-150}
DEBUG_SEEDS=${DEBUG_SEEDS:-20}
CHURN=${CHURN:-2}
CELL_TIMEOUT=${CELL_TIMEOUT:-1500}
DEBUG_TIMEOUT=${DEBUG_TIMEOUT:-1800}
ENGINE_PAR=${ENGINE_PAR:-6}
DEBUG_PAR=${DEBUG_PAR:-4}
JITENV=${JITENV:-MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 MOEJS_JIT_OPT=1}
JDMODES=${JDMODES:-interp,jit0,jit1}
XENV=${XENV:-}
JITENV="$JITENV${XENV:+ $XENV}"
JDENV=
[ -z "$XENV" ] || JDENV=",$(echo $XENV | tr ' ' ',')"
export GOFLAGS=
unset MOEJS_JIT MOEJS_JIT_THRESHOLD MOEJS_JIT_OPT MOEJS_JIT_STATS 2>/dev/null || true

if [ -d "$1" ]; then
	T=$(cd "$1" && pwd)
else
	T=$WORK/tree
	rm -rf "$T"
	mkdir -p "$T"
	git -C "$REPO" archive "$1" | tar -x -C "$T"
fi
# This checkout's jitdiff, whatever the tree's.
rm -rf "$T/bench/jitdiff"
cp -r "$REPO/bench/jitdiff" "$T/bench/jitdiff"

# The churn: CHURN goroutines that build and drop linked lists of pointer
# objects for as long as the test binary runs, so the collector works
# while JIT code runs (mark assists, write barriers on, stacks scanned).
# Each yields and sleeps 200 us between lists: under GOMAXPROCS=1 with
# GODEBUG=gcstoptheworld=2, where every allocation can start a stopped
# collection, churn that never yields took the only P from the test (one
# TestJITOps* family: 18 s without churn, past 3600 s with it; 17 s with
# the pause). Under any gcstoptheworld setting each churner makes 64 nodes a
# turn and sleeps a millisecond, as TestJITBarrierStress's churners do:
# there every collection marks with the world stopped, and the churn's own
# stopped collections, back to back at GOGC=1, starved the tests at
# GOMAXPROCS 4 and 8 too. TestJITUnitElems/SetElem-clamped at
# GOMAXPROCS=4, gcstoptheworld=2: 150 s in B1 and 123 s in D with the
# paced churn; with a 2000-node churn it timed out alone at 1800 s (a
# churner stopping the world, the test's allocation waiting in gcStart).
mkdir -p "$WORK/ov"
cat >"$WORK/ov/churn_test.go" <<'EOF'
package engine

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type zzChurnNode struct {
	next *zzChurnNode
	pad  [3]*int
	v    int
}

var zzChurnSink *zzChurnNode

func init() {
	n, _ := strconv.Atoi(os.Getenv("JIT_GC_CHURN"))
	per, pause := 2000, 200*time.Microsecond
	if strings.Contains(os.Getenv("GODEBUG"), "gcstoptheworld") {
		per, pause = 64, time.Millisecond
	}
	for i := range n {
		go func(seed int) {
			for k := 0; ; k++ {
				var head *zzChurnNode
				for j := 0; j < per; j++ {
					x := j + seed
					head = &zzChurnNode{next: head, v: x}
					head.pad[j%3] = &x
				}
				runtime.Gosched()
				time.Sleep(pause)
				if k%8 == 0 {
					zzChurnSink = head
				}
			}
		}(i)
	}
}
EOF
printf '{"Replace":{"%s":"%s"}}\n' "$T/engine/zz_jit_gc_churn_test.go" "$WORK/ov/churn_test.go" >"$WORK/ov/overlay.json"

echo "building $(date '+%T')"
(cd "$T" && taskset -c "$CPUS" go test -c -tags moejs_jit -overlay "$WORK/ov/overlay.json" -o "$WORK/engine.test" ./engine)
(cd "$T/bench" && taskset -c "$CPUS" go build -tags moejs_jit -o "$WORK/jitdiff" ./jitdiff/cmd/jitdiff)
"$WORK/engine.test" -test.list "$ENGINE_RUN" | grep -E '^Test' | grep -vE "$ENGINE_SKIP" >"$WORK/engine-tests.txt" || true
NT=$(wc -l <"$WORK/engine-tests.txt" | tr -d ' ')
echo "engine tests matching $ENGINE_RUN: $NT"
# The SPLIT tests become their subtests (Test/sub), listed by a run of each.
if [ -n "$SPLIT" ]; then
	: >"$WORK/engine-units.txt"
	while read -r t; do
		if ! echo "$t" | grep -qE "$SPLIT"; then
			echo "$t" >>"$WORK/engine-units.txt"
			continue
		fi
		set +e
		(cd "$T/engine" && env $JITENV taskset -c "$CPUS" "$WORK/engine.test" -test.run "^$t\$" -test.v -test.count=1 -test.timeout 30m) >"$WORK/list-$t.log" 2>&1
		rc=$?
		set -e
		subs=$(sed -nE "s,^=== RUN   $t/([^/ ]+)\$,\1,p" "$WORK/list-$t.log" | sort -u)
		if [ $rc != 0 ] || [ -z "$subs" ]; then
			echo "$t: listing run exit $rc, $(echo "$subs" | grep -c .) subtests: kept whole"
			echo "$t" >>"$WORK/engine-units.txt"
		else
			echo "$subs" | sed "s,^,$t/," >>"$WORK/engine-units.txt"
		fi
	done <"$WORK/engine-tests.txt"
	if [ -n "${SUB_SKIP:-}" ]; then
		echo "subtests left out (SUB_SKIP $SUB_SKIP): $(grep -cE "$SUB_SKIP" "$WORK/engine-units.txt" || true)"
		grep -vE "$SUB_SKIP" "$WORK/engine-units.txt" >"$WORK/engine-units.kept" || true
		mv "$WORK/engine-units.kept" "$WORK/engine-units.txt"
	fi
	mv "$WORK/engine-units.txt" "$WORK/engine-tests.txt"
	echo "processes per cell (the SPLIT tests by subtest): $(wc -l <"$WORK/engine-tests.txt" | tr -d ' ')"
fi

# runone.sh <timeout> <test binary> <log dir> <entry> <suffix> <command
# prefix...>: one entry of engine-tests.txt in a process of its own, log
# $ld/<entry>$suffix.log, exit status in .rc and seconds in .sec. An entry
# Test/sub runs -test.run ^Test$/^sub$ (the subtest name's regexp characters
# quoted); its log is Test__sub.log. At the limit the process gets SIGQUIT
# (Go prints every goroutine and exits) and SIGKILL 60 s later; timeout
# exits 124 either way. Exit 97: the entry did not run (its -test.v log has
# no "=== RUN" line for it).
cat >"$WORK/runone.sh" <<'EOF'
to=$1 bin=$2 ld=$3 t=$4 sfx=$5
shift 5
f=$(echo "$t" | sed "s,/,__,")$sfx
case $t in
*/*) pat="^${t%%/*}\$/^$(echo "${t#*/}" | sed "s/[].[*^\$+?()|\\]/\\\\&/g")\$" ;;
*) pat="^$t\$" ;;
esac
t0=$(date +%s)
"$@" timeout -s QUIT -k 60 "$to" "$bin" -test.run "$pat" -test.v -test.count=1 -test.timeout 90m >"$ld/$f.log" 2>&1
r=$?
echo $(($(date +%s) - t0)) >"$ld/$f.sec"
# A pattern that matched nothing passes vacuously: 97.
if [ $r = 0 ] && ! grep -qxF "=== RUN   $t" "$ld/$f.log"; then r=97; fi
echo $r >"$ld/$f.rc"
EOF

# runengine <log dir> <timeout> <parallel> <command prefix...>: each test of
# engine-tests.txt in a process of its own, <parallel> at a time, then each
# that reached the limit again alone; prints the failing and the slow tests
# and returns nonzero when any failed.
runengine() {
	ld=$1 to=$2 par=$3
	shift 3
	mkdir -p "$ld"
	rm -f "$ld"/*.rc
	# The placeholder is @ENTRY@, not {}: xargs -I replaces it inside
	# arguments too.
	(cd "$T/engine" && xargs -P "$par" -I@ENTRY@ sh "$WORK/runone.sh" "$to" "$WORK/engine.test" "$ld" @ENTRY@ "" "$@" <"$WORK/engine-tests.txt")
	rc=0 slow=0
	while read -r t; do
		f=$(echo "$t" | sed "s,/,__,")
		r=$(cat "$ld/$f.rc" 2>/dev/null || echo missing)
		if [ "$r" = 124 ]; then
			(cd "$T/engine" && sh "$WORK/runone.sh" "$to" "$WORK/engine.test" "$ld" "$t" .alone "$@" </dev/null)
			ra=$(cat "$ld/$f.alone.rc" 2>/dev/null || echo missing)
			if [ "$ra" = 0 ]; then
				echo "engine test $t slow: hit the ${to}s limit beside the others, passed alone in $(cat "$ld/$f.alone.sec")s"
				slow=$((slow + 1))
				continue
			fi
			r="124, alone $ra"
		fi
		if [ "$r" != 0 ]; then
			echo "engine test $t exit=$r"
			grep -E '^(--- FAIL|panic:|fatal error:|unexpected fault|SIGSEGV|SIGQUIT)' "$ld/$f.log" "$ld/$f.alone.log" 2>/dev/null | head -5
			rc=1
		fi
	done <"$WORK/engine-tests.txt"
	echo "engine slow=$slow"
	return $rc
}

M=$WORK/matrix.txt
: >"$M"
echo "jit_gcmatrix.sh $1, $(date '+%F %T'), $JITENV, churn $CHURN, $NT engine tests, $SEEDS jitdiff seeds ($JDMODES${JDENV:+; workers +${JDENV#,}})" >>"$M"
bad=0
for p in $PROCS; do
	for d in $DEBUGS; do
		dbg=$d
		[ "$d" != none ] || dbg=
		cell="GOMAXPROCS=$p GOGC=1 GODEBUG=$d"
		log=$WORK/cell-p$p-$(echo "$d" | tr '=,' '__').log
		t0=$(date +%s)
		set +e
		{
			echo "== engine"
			to=$CELL_TIMEOUT par=$ENGINE_PAR
			case $d in gcstoptheworld=*) to=$DEBUG_TIMEOUT par=$DEBUG_PAR ;; esac
			if [ "$NT" -gt 0 ]; then
				runengine "$WORK/engine-p$p-$(echo "$d" | tr '=,' '__')" "$to" "$par" \
					env $JITENV GOMAXPROCS=$p GOGC=1 GODEBUG=$dbg JIT_GC_CHURN=$CHURN taskset -c "$CPUS"
				echo "engine exit=$?"
			else
				echo "engine exit=skip (no tests match)"
			fi
			echo "== jitdiff"
			# The workers inherit the cell's settings; the driver's own
			# GOMAXPROCS stays the cell's too.
			n=$SEEDS lim=30s
			case $d in gcstoptheworld=*) n=$DEBUG_SEEDS lim=120s ;; esac
			GOMAXPROCS=$p GOGC=1 GODEBUG=$dbg taskset -c "$CPUS" timeout "$CELL_TIMEOUT" "$WORK/jitdiff" \
				-seed 1 -n "$n" -modes "$JDMODES" -j 4 -limit "$lim" -hang 300s -maxfails 5 -minimize=false \
				-env "GOMAXPROCS=$p,GOGC=1,GODEBUG=$dbg$JDENV"
			echo "jitdiff exit=$?"
		} >"$log" 2>&1
		set -e
		t1=$(date +%s)
		ee=$(grep '^engine exit=' "$log" | cut -d= -f2)
		es=$(grep '^engine slow=' "$log" | cut -d= -f2)
		[ "${es:-0}" = 0 ] || ee="$ee (slow $es)"
		je=$(grep '^jitdiff exit=' "$log" | cut -d= -f2)
		js=$(grep '^jitdiff: ' "$log" | sed 's/ (modes.*//; s/^jitdiff: //' || true)
		fl=$(grep -E '^(engine test |--- FAIL|panic:|fatal error:|unexpected fault|SIGSEGV)' "$log" | sort -u | head -5 | tr '\n' ';' || true)
		st=ok
		if { [ "${ee%% *}" != 0 ] && [ "${ee%% *}" != skip ]; } || [ "$je" != 0 ]; then
			st=FAIL
			bad=1
		fi
		printf '%-4s %-48s %4ss engine=%s jitdiff=%s [%s] %s\n' "$st" "$cell" $((t1 - t0)) "$ee" "$je" "$js" "$fl" | tee -a "$M"
	done
done

# The barrier mutants (MUTANTS): each must make its tests fail.
MUTANTS=${MUTANTS:-}
if [ -n "$MUTANTS" ]; then
	MT=$WORK/mutants.txt
	: >"$MT"
	(cd "$T/bench" && taskset -c "$CPUS" go build -tags moejs_jit -o "$WORK/jd-list" ./jitdiff/cmd/jitdiff)
	"$WORK/jd-list" -mutants | awk -F'\t' '$2 == "tests"' >"$WORK/mutants.list"
	[ "$MUTANTS" != all ] || MUTANTS=$(cut -f1 "$WORK/mutants.list" | tr '\n' ' ')
	MUT_SECS=${MUT_SECS:-30}
	MUT_DEBUGS=${MUT_DEBUGS:-gccheckmark=1}
	MUT_MINPROCS=${MUT_MINPROCS:-1}
	for mu in $MUTANTS; do
		pat=$(awk -F'\t' -v n="$mu" '$1 == n { print $3 }' "$WORK/mutants.list")
		if [ -z "$pat" ]; then
			echo "FAIL $mu: not a barrier mutant (kind tests) of this jitdiff" | tee -a "$MT"
			bad=1
			continue
		fi
		md=$WORK/mut-$mu
		rm -rf "$md"
		mkdir -p "$md"
		# The mutant's files and the churn, in one overlay.
		if ! "$WORK/jd-list" -mutate "$mu" -tree "$T" -out "$md/ov" >"$md/mutate.log" 2>&1; then
			echo "FAIL $mu: does not apply (stale): $(tail -1 "$md/mutate.log")" | tee -a "$MT"
			bad=1
			continue
		fi
		python3 -c 'import json,sys; a=json.load(open(sys.argv[1])); b=json.load(open(sys.argv[2])); a["Replace"].update(b["Replace"]); json.dump(a, open(sys.argv[3], "w"))' \
			"$md/ov/overlay.json" "$WORK/ov/overlay.json" "$md/overlay.json"
		if ! (cd "$T" && taskset -c "$CPUS" go test -c -tags moejs_jit -overlay "$md/overlay.json" -o "$md/engine.test" ./engine) >"$md/build.log" 2>&1; then
			echo "FAIL $mu: the mutated engine does not build: $(tail -1 "$md/build.log")" | tee -a "$MT"
			bad=1
			continue
		fi
		if [ -z "$("$WORK/engine.test" -test.list "$pat")" ]; then
			echo "FAIL $mu: no test of this tree matches $pat" | tee -a "$MT"
			bad=1
			continue
		fi
		caught= clean_bad= cells=
		for p in $PROCS; do
			[ "$p" -ge "$MUT_MINPROCS" ] || continue
			for d in $MUT_DEBUGS; do
				dbg=$d
				[ "$d" != none ] || dbg=
				c=p$p-$(echo "$d" | tr '=,' '__')
				cells="$cells $c"
				for b in mut clean; do
					bin=$md/engine.test
					[ $b = mut ] || bin=$WORK/engine.test
					set +e
					(cd "$T/engine" && env $JITENV GOMAXPROCS=$p GOGC=1 GODEBUG=$dbg JIT_GC_CHURN=$CHURN MOEJS_WBSTRESS_SECS=$MUT_SECS \
						taskset -c "$CPUS" timeout -s QUIT -k 60 "$DEBUG_TIMEOUT" "$bin" -test.run "$pat" -test.v -test.count=1 -test.timeout 90m) \
						>"$md/$b-$c.log" 2>&1
					rc=$?
					set -e
					if [ $b = mut ]; then
						[ $rc = 0 ] || caught="$caught $c($(grep -m1 -E '^(fatal error|--- FAIL|panic:)' "$md/$b-$c.log" | cut -c1-60))"
					else
						[ $rc = 0 ] || clean_bad="$clean_bad $c(rc $rc)"
					fi
				done
			done
		done
		if [ -n "$clean_bad" ]; then
			echo "FAIL $mu ($pat): the clean binary fails too:$clean_bad" | tee -a "$MT"
			bad=1
		elif [ -z "$caught" ]; then
			echo "FAIL $mu ($pat): no cell caught it (cells:$cells)" | tee -a "$MT"
			bad=1
		else
			echo "ok   $mu ($pat): caught in$caught; the clean binary passes in$cells" | tee -a "$MT"
		fi
	done
	cat "$MT" >>"$M"
fi
echo "matrix in $M"
exit $bad
