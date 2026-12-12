#!/bin/sh
# jit_test.sh <tree>: the JIT's test matrix on a moejs tree (a directory or a
# git revision of this repository), on a Linux test machine. Each part writes
# $WORK/<part>.log and one line to $WORK/summary.txt:
#
#   default  go test . ./engine ./tests ./internal/..., the default build
#            (no tag); ./internal/... (PKGS_OFF) has the generators' checks
#            of the engine's sources (regcheck's TestWindowOnlyInRun: only
#            run takes a register window)
#   tagoff   the same with -tags moejs_jit and MOEJS_JIT=0
#   jit0     -tags moejs_jit, MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 (every
#            eligible function compiled at its first call), MOEJS_JIT_OPT=0
#   jit1     the same with MOEJS_JIT_OPT=1 (the D regions)
#   jitdef   -tags moejs_jit, MOEJS_JIT=1 at the engine's own threshold
#            (no MOEJS_JIT_THRESHOLD) with MOEJS_JIT_OPT=1, the engine's
#            default (D on): what a user who turns the JIT on gets;
#            functions tier up while the tests run (a test can fail only
#            at this threshold: TestJobsLongChainsDoNotRecurse once did, as
#            the Go stack depth changed while its callback compiled)
#   jitdef0  the same with MOEJS_JIT_OPT=0 (B1 only)
#   regcheck the checked build (-tags moejsregcheck): run's generated copy,
#            and the JIT's step and profiling interpreters' copies, check every
#            register access against the instruction's row. Three lines:
#            regcheck-gen, go test ./internal/gen/regcheck/ (the copies are
#            current and only they take windows); regcheck-off, the
#            engine's TestRegCheck* with -tags moejsregcheck,moejs_jit and MOEJS_JIT=0 (they break a row and expect run to notice: with the JIT
#            on at threshold 0 native code runs their programs, so they fail
#            by design); regcheck-jit, the engine's TestJIT* set with the same
#            tags and the JIT parts' environment (MOEJS_JIT=1, THRESHOLD,
#            OPT default), where every exit to the interpreter goes through
#            a checked copy
#   race     -race -tags moejs_jit, -timeout RACE_TIMEOUT (default 40m), over ./engine and
#            ./internal/jit/... (RACE_PKGS) and bench/jitbugs, jitdiff and
#            jitkernels (RACE_BENCH), for tagoff, jit0 and jit1
#            (RACE_MODES), one package at a time; each failing test is
#            rerun alone in its mode
#   vet      go vet -tags moejs_jit . ./engine ./internal/... on linux/amd64,
#            linux/arm64, darwin/arm64, windows/amd64 and freebsd/amd64, and
#            the engine's test binary compiled for linux/arm64 with the tag
#   link     the tree's test binaries (. ./engine ./tests ./internal/jit/...)
#            and its cgo-free bench mains, linked with the tag for
#            linux/amd64 and linux/arm64 (LINK_ARCHES): an assembly function
#            missing on one architecture fails only at link time
#   cross32  go build ./... and go vet ./internal/jit/... ./engine for
#            linux/386 and linux/arm (GOARM=7), without and with the tag:
#            the 32-bit check of every merge
#   cross    go build . ./engine ./node ./webapi with CGO_ENABLED=0 for every
#            target of go tool dist list (47 with Go 1.26), without and with
#            the tag
#   jitdiff  bench/jitdiff's seeds 1..JITDIFF_SEEDS (default 2000), the
#            interpreter against jit0, jit1 and tier (threshold 2), with
#            this checkout's jitdiff built against the tree
#   internal go test ./internal/jit/... (the encoders, execmem, opt), and on
#            linux/arm64 under QEMU
#   selftest jit_diff_selftest.sh on the tree: jitdiff must report no
#            difference on the clean build, and find and minimize each
#            planted miscompile (bench/jitdiff/mutants.go), as must
#            FuzzJITDiff (SELFTEST_FUZZTIME per mutant, default 120s)
#   bugs     this checkout's bench/jitbugs (the reproducers of the bugs the
#            differential tests found) against the tree: lists each one's PASS, FAIL
#            (still open) or SKIP
#   arm64    the jit0 and jit1 runs of the engine's tests (ARM64_RUN, default
#            the JIT tests and a sample of the interpreter's) and of the
#            jitdiff seeds 1..ARM64_SEEDS (default 60), as linux/arm64
#            binaries under qemu-aarch64 (QEMU, default
#            ~/opt/qemu/usr/bin/qemu-aarch64). Slow: about 10x native. The
#            summary gives the most D regions a run reported; ARM64_D=1 fails
#            the part when D made none (a tree whose D runs on arm64).
#
# The jit parts run with MOEJS_JIT_STATS=1 and the summary counts the
# lines the JIT prints, so a part that passed with no JIT in the tree (the
# tag a no-op) or with the JIT never compiling anything says so. A failing
# part lists its failing tests; the logs have the rest.
#
# KNOWN lists the failures that are expected, each as part:TestName (the
# top-level test; arm64's engine runs are arm64-jit0 and arm64-jit1).
# Default: the engine's two threshold-0 artifacts in jit0 and jit1
# (TestReleaseCallDataExtent, TestParseJSONStringReleased), the code-allocation and nested-join regressions in bugs, and the same four in race. A part whose failures are all
# in KNOWN, with nothing else wrong in its log (a panic, a fatal error, a
# timeout, a build failure, a package that failed with no failing test),
# gets the status "known" and lists them; any other failure is FAIL. The
# exit status is 1 when any part's line says FAIL: a failure outside
# KNOWN, which is what a reader of the summary needs to know.
#
# Environment: WORK (default a new temporary directory, kept), PARTS
# (default "default tagoff jit0 jit1 jitdef jitdef0 regcheck jitdiff
# selftest bugs race vet link cross32 cross internal arm64"), CPUS
# (taskset list,
# default 0-9,11-19), PKGS (default ". ./engine ./tests"; the jit0 and jit1
# parts), PKGS_OFF (the default and tagoff parts, default PKGS and
# ./internal/...), TIMEOUT (go test
# -timeout of the non-race parts, default 30m), COUNT (default 1), RUNPAT
# (a -run pattern for all test parts, default all), STATS (default 1),
# THRESHOLD (the JIT parts' compile threshold, default 0; "default" for the
# engine's), XENV (more environment, space-separated, for the jit0, jit1
# and race parts and for the jitdiff part's workers, which take no MOEJS_JIT*
# setting from their parent: MOEJS_JIT_DFUNC=1 for the D tier's function
# regions, off by default), RACE_MODES (default "tagoff jit0 jit1"),
# RACE_PKGS (default "./engine ./internal/jit/...") and RACE_BENCH (the
# tree's bench module, default "./jitbugs/ ./jitdiff/ ./jitkernels/"),
# RACE_BENCH_MODES (the modes that run RACE_BENCH, default RACE_MODES),
# RACE_ENGINE_RUN and RACE_BENCH_RUN (-run patterns for ./engine and for
# RACE_BENCH, default RUNPAT): a quick check runs a short race part, a full
# check the default, all of it; RACE_TIMEOUT (go test -timeout of each race
# package run, default 40m: the whole engine package at threshold 0 took
# 31 min on a loaded machine).
# KNOWN (see above; RACE_KNOWN, plain test names, overrides KNOWN's race
# entries). GOFLAGS is cleared.
set -eu
[ $# -eq 1 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jittest.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
PARTS=${PARTS:-default tagoff jit0 jit1 jitdef jitdef0 regcheck jitdiff selftest bugs race vet link cross32 cross internal arm64}
JITDIFF_SEEDS=${JITDIFF_SEEDS:-2000}
QEMU=${QEMU:-$HOME/opt/qemu/usr/bin/qemu-aarch64}
ARM64_RUN=${ARM64_RUN:-^Test(JIT|Jit|ErrorIsError|Closure|Call|Loop|Array|Object|Try|Throw|Recurs|Proto|Getter|Setter)}
ARM64_SEEDS=${ARM64_SEEDS:-60}
# The aarch64 assembler for the arm64 encoder's oracle: the binutils
# unpacked in ~/opt need their libraries' directory, so
# a wrapper script sets it.
ARM64_AS=${ARM64_AS:-}
if [ -z "$ARM64_AS" ] && [ -x "$HOME/opt/binutils-aarch64/usr/bin/aarch64-linux-gnu-as" ]; then
	ARM64_AS=$WORK/aarch64-as
	printf '#!/bin/sh\nLD_LIBRARY_PATH=%s exec %s "$@"\n' "$HOME/opt/binutils-aarch64/usr/lib/x86_64-linux-gnu" \
		"$HOME/opt/binutils-aarch64/usr/bin/aarch64-linux-gnu-as" >"$ARM64_AS"
	chmod +x "$ARM64_AS"
fi
ARM64_AS=${ARM64_AS:-aarch64-linux-gnu-as}
CPUS=${CPUS:-0-9,11-19}
PKGS=${PKGS:-. ./engine ./tests}
PKGS_OFF=${PKGS_OFF:-$PKGS ./internal/...}
TIMEOUT=${TIMEOUT:-30m}
COUNT=${COUNT:-1}
RUNPAT=${RUNPAT:-}
KNOWN=${KNOWN-jit0:TestReleaseCallDataExtent jit0:TestParseJSONStringReleased jit1:TestReleaseCallDataExtent jit1:TestParseJSONStringReleased bugs:TestBug5CodePagePerFunction bugs:TestBug9JoinIgnoresInterrupt race:TestReleaseCallDataExtent race:TestParseJSONStringReleased race:TestBug5CodePagePerFunction race:TestBug9JoinIgnoresInterrupt}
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

pin() {
	if command -v taskset >/dev/null 2>&1; then
		taskset -c "$CPUS" "$@"
	else
		"$@"
	fi
}

SUM=$WORK/summary.txt
: >"$SUM"
{
	echo "jit_test.sh $1 ($T), $(date '+%F %T'), JIT parts: MOEJS_JIT_THRESHOLD=${THRESHOLD:-0} MOEJS_JIT_STATS=${STATS:-1}${XENV:+ $XENV}"
	echo "go: $(go version)"
	if [ -d "$REPO/.git" ] || git -C "$REPO" rev-parse >/dev/null 2>&1; then
		[ -d "$1" ] || echo "tree: $(git -C "$REPO" rev-parse "$1")"
	fi
	n=$(grep -l 'go:build.*moejs_jit' "$T"/engine/*.go 2>/dev/null | wc -l)
	echo "engine files with a moejs_jit build line: $n"
	[ -d "$T/internal/jit" ] && echo "internal/jit: $(cd "$T/internal/jit" && ls | tr '\n' ' ')"
} >>"$SUM"
JITFILES=$(grep -l 'go:build.*moejs_jit' "$T"/engine/*.go 2>/dev/null | wc -l)

# note <part> <status> <seconds> <details>
note() {
	printf '%-8s %-5s %5ss  %s\n' "$1" "$2" "$3" "$4" >>"$SUM"
	printf '%-8s %-5s %5ss  %s\n' "$1" "$2" "$3" "$4"
}

# knownonly <part> <log>: the failing top-level tests of a go test log (or
# of a test binary's own -test.v output), when every one is in KNOWN as
# <part>:<test> and the log shows nothing else wrong: no panic, fatal
# error, fault or timeout, no build or setup failure, no package that
# failed with no failing test. Prints nothing otherwise, and for a log with
# no failing test.
knownonly() {
	awk -v part="$1" -v known=" $KNOWN " '
		/^--- FAIL: / {
			t = $3
			if (index(known, " " part ":" t " ") == 0) bad = 1
			else if (!(t in seen)) { seen[t] = 1; list = list " " t }
			nf++
			next
		}
		/^(panic:|fatal error:|unexpected fault|SIGSEGV|SIGQUIT)/ { bad = 1 }
		/^FAIL\t.*\[(build|setup) failed\]/ { bad = 1 }
		/^FAIL\t/ { if (nf == 0) bad = 1; nf = 0; next }
		/^ok  \t/ { nf = 0 }
		END { if (!bad && list != "") print substr(list, 2) }' "$2"
}

# failures <log>: the failing tests and packages of a go test log.
failures() {
	f=$(grep -E '^ *(--- FAIL|FAIL|panic:|fatal error:|SIGSEGV|unexpected fault)' "$1" | sed 's/^ *//' | sed 's/ (.*//' | sort -u | head -30 | tr '\n' ';' || true)
	echo "$f"
}

# jdmod writes $WORK/jd/go.mod: this checkout's bench module with moejs
# replaced by the tree, for the jitdiff builds (the jitdiff and arm64 parts).
jdmod() {
	[ -f "$WORK/jd/go.mod" ] && return 0
	mkdir -p "$WORK/jd"
	cp "$REPO/bench/go.mod" "$REPO/bench/go.sum" "$WORK/jd/" &&
		(cd "$REPO/bench" && go mod edit -replace "github.com/MoeForge/moejs=$T" "$WORK/jd/go.mod")
}

# jitlines <log>: what MOEJS_JIT_STATS printed, counted.
jitlines() {
	grep -ciE '^(moejs[ _-]?jit|jit[ :])' "$1" || true
}

# gotest <part> <env...> -- <go test flags...>
gotest() {
	part=$1
	shift
	envs=
	while [ "$1" != -- ]; do
		envs="$envs $1"
		shift
	done
	shift
	log=$WORK/$part.log
	t0=$(date +%s)
	run=
	[ -z "$RUNPAT" ] || run="-run $RUNPAT"
	set +e
	(cd "$T" && pin env $envs go test -count="$COUNT" $run "$@" $PKGS) >"$log" 2>&1
	rc=$?
	set -e
	t1=$(date +%s)
	d="exit $rc"
	case $part in
	default | tagoff | regcheck-gen | regcheck-off) ;;
	*)
		if [ "$JITFILES" = 0 ]; then
			d="$d; no moejs_jit files in engine: the tag is a no-op, the JIT never ran"
		else
			nl=$(jitlines "$log")
			if [ "$nl" = 0 ]; then
				d="$d; MOEJS_JIT_STATS printed nothing: the JIT did not run (not wired into the engine yet?)"
			else
				d="$d; $nl JIT stats lines"
			fi
		fi
		;;
	esac
	if [ $rc = 0 ]; then
		note "$part" pass $((t1 - t0)) "$d"
	elif k=$(knownonly "$part" "$log") && [ -n "$k" ]; then
		note "$part" known $((t1 - t0)) "$d; known: $k"
	else
		note "$part" FAIL $((t1 - t0)) "$d; $(failures "$log")"
	fi
}

# MOEJS_JIT_STATS=1 makes the JIT count exits, and a Call's exit reason is
# a map entry keyed by a string it builds: the engine's allocation-counting
# tests see that. STATS (default 1) turns it off to tell the two apart.
# THRESHOLD (default 0) is the JIT parts' MOEJS_JIT_THRESHOLD; "default"
# leaves it unset (the engine's default), for the tests that only fail
# when a function compiles in the middle of their measurement.
THRESHOLD=${THRESHOLD:-0}
JITENV="MOEJS_JIT=1 MOEJS_JIT_STATS=${STATS:-1}"
[ "$THRESHOLD" = default ] || JITENV="$JITENV MOEJS_JIT_THRESHOLD=$THRESHOLD"
XENV=${XENV:-}
JITENV="$JITENV${XENV:+ $XENV}"
JDENV=
[ -z "$XENV" ] || JDENV="-env $(echo $XENV | tr ' ' ',')"
for part in $PARTS; do
	case $part in
	# (An assignment before a function call may outlast the call in sh.)
	default) pk=$PKGS PKGS=$PKGS_OFF; gotest default -- -timeout "$TIMEOUT"; PKGS=$pk ;;
	tagoff) pk=$PKGS PKGS=$PKGS_OFF; gotest tagoff MOEJS_JIT=0 -- -tags moejs_jit -timeout "$TIMEOUT"; PKGS=$pk ;;
	# -v in the JIT parts: go test with package arguments prints a
	# passing package's output only under -v, and the stats lines
	# MOEJS_JIT_STATS writes are that output.
	jit0) gotest jit0 $JITENV MOEJS_JIT_OPT=0 -- -v -tags moejs_jit -timeout "$TIMEOUT" ;;
	jit1) gotest jit1 $JITENV MOEJS_JIT_OPT=1 -- -v -tags moejs_jit -timeout "$TIMEOUT" ;;
	jitdef) gotest jitdef MOEJS_JIT=1 MOEJS_JIT_OPT=1 MOEJS_JIT_STATS=${STATS:-1}${XENV:+ $XENV} -- -v -tags moejs_jit -timeout "$TIMEOUT" ;;
	jitdef0) gotest jitdef0 MOEJS_JIT=1 MOEJS_JIT_OPT=0 MOEJS_JIT_STATS=${STATS:-1}${XENV:+ $XENV} -- -v -tags moejs_jit -timeout "$TIMEOUT" ;;
	regcheck)
		pk=$PKGS rp=$RUNPAT
		PKGS=./internal/gen/regcheck/ RUNPAT=
		gotest regcheck-gen -- -timeout "$TIMEOUT"
		PKGS=./engine RUNPAT='^TestRegCheck'
		gotest regcheck-off MOEJS_JIT=0 -- -v -tags moejsregcheck,moejs_jit -timeout "$TIMEOUT"
		PKGS=./engine RUNPAT='^Test(JIT|Jit)'
		gotest regcheck-jit $JITENV -- -v -tags moejsregcheck,moejs_jit -timeout "$TIMEOUT"
		PKGS=$pk RUNPAT=$rp
		;;
	race)
		# One go test per package and mode, in sequence: go test runs the
		# packages of one command side by side, and the three modes of ten
		# packages each, run that way, reached a 16 GiB memory cap.
		# -race turns checkptr on, so a conversion of a misaligned
		# pointer throws here and nowhere else (CalleePoly once did, see
		# internal/jit/opt's TestPolySentinels). Some tests fail only
		# under load, so each failing test, and the test running when a crash stopped the
		# binary, is rerun alone in its mode. The part fails on a data race
		# (alone or not) and on a test that fails alone, except the tests
		# of KNOWN's race entries (or RACE_KNOWN), which it lists apart, as
		# "known" when nothing else failed: by default the engine's two
		# threshold-0 artifacts and the code-allocation and nested-join regressions, which the bugs
		# part reports.
		log=$WORK/race.log
		: >"$log"
		t0=$(date +%s)
		rk=$(for k in $KNOWN; do case $k in race:*) printf '%s ' "${k#race:}" ;; esac; done)
		known=" ${RACE_KNOWN-$rk} "
		# This checkout's reproducers, as in the bugs part.
		rm -rf "$T/bench/jitbugs"
		cp -r "$REPO/bench/jitbugs" "$T/bench/jitbugs"
		bad= load= kn= n=0 nl=0 nr=0
		for m in ${RACE_MODES:-tagoff jit0 jit1}; do
			case $m in
			tagoff) me=MOEJS_JIT=0 ;;
			jit0) me="$JITENV MOEJS_JIT_OPT=0" ;;
			jit1) me="$JITENV MOEJS_JIT_OPT=1" ;;
			*) echo "jit_test.sh: unknown race mode $m" >&2; exit 2 ;;
			esac
			for d in . bench; do
				pp=${RACE_PKGS:-./engine ./internal/jit/...}
				if [ $d = bench ]; then
					case " ${RACE_BENCH_MODES:-${RACE_MODES:-tagoff jit0 jit1}} " in
					*" $m "*) ;;
					*) continue ;;
					esac
					pp=${RACE_BENCH:-./jitbugs/ ./jitdiff/ ./jitkernels/}
				fi
				ps=$(cd "$T/$d" && go list -tags moejs_jit $pp 2>>"$log") || { bad="$bad $m:$d(go list failed)"; continue; }
				for p in $ps; do
					n=$((n + 1))
					s=$(echo "$p" | sed 's|^github.com/MoeForge/moejs/||; s|/|-|g')
					pl=$WORK/race-$m-$s.log
					run=
					[ -z "$RUNPAT" ] || run="-run $RUNPAT"
					case $d:$p in
					bench:*) [ -z "${RACE_BENCH_RUN:-}" ] || run="-run $RACE_BENCH_RUN" ;;
					*/engine) [ -z "${RACE_ENGINE_RUN:-}" ] || run="-run $RACE_ENGINE_RUN" ;;
					esac
					echo "== $m $p${run:+ $run}: $pl" >>"$log"
					set +e
					(cd "$T/$d" && pin env $me go test -count="$COUNT" $run -v -race -tags moejs_jit -timeout "${RACE_TIMEOUT:-40m}" "$p") >"$pl" 2>&1
					rc=$?
					set -e
					[ "$m" = tagoff ] || nl=$((nl + $(jitlines "$pl")))
					r=$(grep -c '^WARNING: DATA RACE' "$pl" || true)
					[ "$r" = 0 ] || { nr=$((nr + r)); bad="$bad $m:$s($r data races)"; }
					[ $rc != 0 ] || continue
					# The failing top-level tests, and the one running when
					# the binary died (a fatal error kills it before its
					# --- FAIL line, and the package's later tests never ran).
					cr=$(grep -m1 -E '^(fatal error|panic):' "$pl" | cut -c1-70 || true)
					ct=$(awk '/^=== RUN   Test[^\/]*$/ { last = $3 } /^(fatal error|panic):/ { print last; exit }' "$pl")
					ft=$( (grep -E '^--- FAIL: ' "$pl" | cut -d' ' -f3; echo "$ct") | grep -v '^$' | sort -u)
					[ -n "$ft" ] || { bad="$bad $m:$s(exit $rc, no failing test: $(tail -1 "$pl" | cut -c1-60))"; continue; }
					for t in $ft; do
						set +e
						(cd "$T/$d" && pin env $me go test -count=1 -run "^$t\$" -v -race -tags moejs_jit -timeout "${RACE_TIMEOUT:-40m}" "$p") >"$WORK/race-$m-$s-$t.alone.log" 2>&1
						a=$?
						set -e
						w=
						[ "$t" != "$ct" ] || w="$cr; stopped the package; "
						if [ $a = 0 ]; then
							load="$load $m:$s.$t(${w}passes alone)"
						elif [ -z "$w" ] && [ "${known#* $t }" != "$known" ] && ! grep -q -E '^(WARNING: DATA RACE|fatal error|panic):?' "$WORK/race-$m-$s-$t.alone.log"; then
							kn="$kn $m:$t"
						else
							bad="$bad $m:$s.$t(${w}fails alone)"
						fi
					done
				done
			done
		done
		t1=$(date +%s)
		d="$n package runs ($(echo ${RACE_MODES:-tagoff jit0 jit1})), $nl JIT stats lines, $nr data races"
		[ -z "$kn" ] || d="$d; known:$kn"
		[ -z "$load" ] || d="$d; under load only:$load"
		if [ -n "$bad" ]; then
			note race FAIL $((t1 - t0)) "$d; failed:$bad"
		elif [ -n "$kn" ]; then
			note race known $((t1 - t0)) "$d"
		else
			note race pass $((t1 - t0)) "$d"
		fi
		;;
	vet)
		log=$WORK/vet.log
		: >"$log"
		t0=$(date +%s)
		bad=
		for tg in linux/amd64 linux/arm64 darwin/arm64 windows/amd64 freebsd/amd64; do
			vp=". ./engine"
			[ ! -d "$T/internal/jit" ] || vp="$vp ./internal/jit/..."
			echo "== vet $tg" >>"$log"
			(cd "$T" && pin env GOOS=${tg%/*} GOARCH=${tg#*/} CGO_ENABLED=0 go vet -tags moejs_jit $vp) >>"$log" 2>&1 || bad="$bad $tg"
		done
		echo "== test binary linux/arm64" >>"$log"
		(cd "$T" && pin env GOARCH=arm64 CGO_ENABLED=0 go test -c -tags moejs_jit -o /dev/null ./engine) >>"$log" 2>&1 || bad="$bad test-c-arm64"
		t1=$(date +%s)
		if [ -z "$bad" ]; then note vet pass $((t1 - t0)) "5 targets + arm64 test binary"; else note vet FAIL $((t1 - t0)) "failed:$bad"; fi
		;;
	link)
		# Links, not only compiles: go build of a library package and go
		# vet never link, so an assembly function that one architecture's
		# .s file lacks (say a helper written for amd64 only) passes
		# them and breaks only a binary. Per GOARCH (LINK_ARCHES, default
		# amd64 arm64), with the tag: the test binaries of the tree's
		# packages, and the tree's bench mains that need no cgo
		# (bench/cmd/v8bench and jitdiff among them).
		log=$WORK/link.log
		: >"$log"
		t0=$(date +%s)
		bad= n=0
		lp=". ./engine ./tests"
		[ ! -d "$T/internal/jit" ] || lp="$lp ./internal/jit/..."
		for a in ${LINK_ARCHES:-amd64 arm64}; do
			o=$WORK/link-$a
			rm -rf "$o" && mkdir -p "$o"
			echo "== linux/$a test binaries: $lp" >>"$log"
			n=$((n + 1))
			(cd "$T" && pin env GOARCH=$a CGO_ENABLED=0 go test -c -tags moejs_jit -o "$o/" $lp) >>"$log" 2>&1 ||
				bad="$bad tests-$a"
			echo "== linux/$a bench mains" >>"$log"
			n=$((n + 1))
			# Mains whose dependencies need cgo (pluginbench's
			# quickjs-go) are left out.
			(cd "$T/bench" && bm=$(CGO_ENABLED=0 go list -tags moejs_jit -f '{{if eq .Name "main"}}{{.ImportPath}}{{range .Deps}} {{.}}{{end}}{{end}}' ./cmd/... ./jitdiff/cmd/... |
				grep -v -e '^$' -e quickjs-go -e v8go | cut -d' ' -f1) &&
				echo "$bm" >>"$log" && pin env GOARCH=$a CGO_ENABLED=0 go build -tags moejs_jit -o "$o/" $bm) >>"$log" 2>&1 ||
				bad="$bad bench-$a"
			rm -rf "$o"
		done
		t1=$(date +%s)
		if [ -z "$bad" ]; then
			note link pass $((t1 - t0)) "$n links (${LINK_ARCHES:-amd64 arm64} x {test binaries, bench mains}), all ok"
		else
			note link FAIL $((t1 - t0)) "failed:$bad; $(grep -m3 -E 'relocation target|undefined:|missing function body' "$log" | tr '\n' ';')"
		fi
		;;
	cross32)
		# 32-bit, for every merge: go build ./... (every package of the
		# module, the JIT's test helpers among them) and go vet
		# ./internal/jit/... ./engine for linux/386 and linux/arm
		# (GOARM=7), without and with the tag. The vet part checks 64-bit
		# targets only and the cross part builds . ./engine ./node ./webapi
		# only: a layout check with 64-bit offsets in
		# internal/jit/opt/exectest once broke the 386 build past both.
		log=$WORK/cross32.log
		: >"$log"
		t0=$(date +%s)
		bad= n=0
		vp="./engine"
		[ ! -d "$T/internal/jit" ] || vp="./internal/jit/... $vp"
		for a in 386 arm; do
			for tags in none moejs_jit; do
				tf=
				[ $tags = none ] || tf="-tags $tags"
				echo "== linux/$a tags=$tags: go build ./..." >>"$log"
				n=$((n + 1))
				(cd "$T" && pin env GOOS=linux GOARCH=$a GOARM=7 CGO_ENABLED=0 go build $tf ./...) >>"$log" 2>&1 ||
					bad="$bad build-$a[$tags]"
				echo "== linux/$a tags=$tags: go vet $vp" >>"$log"
				n=$((n + 1))
				(cd "$T" && pin env GOOS=linux GOARCH=$a GOARM=7 CGO_ENABLED=0 go vet $tf $vp) >>"$log" 2>&1 ||
					bad="$bad vet-$a[$tags]"
			done
		done
		t1=$(date +%s)
		if [ -z "$bad" ]; then
			note cross32 pass $((t1 - t0)) "$n checks (linux/386, linux/arm GOARM=7 x {no tag, moejs_jit} x {build ./..., vet}), all ok"
		else
			note cross32 FAIL $((t1 - t0)) "failed:$bad; $(grep -m3 -E '\.go:[0-9]+:[0-9]+: ' "$log" | sed 's/^ *//' | cut -c1-160 | tr '\n' ';')"
		fi
		;;
	cross)
		log=$WORK/cross.log
		: >"$log"
		t0=$(date +%s)
		targets=$(go tool dist list)
		total=0 bad=
		for tags in none moejs_jit; do
			for tg in $targets; do
				total=$((total + 1))
				echo "== $tg tags=$tags" >>"$log"
				tf=
				[ $tags = none ] || tf="-tags $tags"
				(cd "$T" && pin env GOOS=${tg%/*} GOARCH=${tg#*/} CGO_ENABLED=0 go build $tf . ./engine ./node ./webapi) >>"$log" 2>&1 ||
					bad="$bad $tg[$tags]"
			done
		done
		t1=$(date +%s)
		nb=$(echo $bad | wc -w)
		if [ -z "$bad" ]; then
			note cross pass $((t1 - t0)) "$total builds ($(echo "$targets" | wc -l) targets x {no tag, moejs_jit}), all ok"
		else
			note cross FAIL $((t1 - t0)) "$nb of $total builds failed:$bad"
		fi
		;;
	jitdiff)
		log=$WORK/jitdiff.log
		t0=$(date +%s)
		# This checkout's jitdiff against the tree's moejs.
		set +e
		(jdmod && cd "$REPO/bench" &&
			pin go build -mod=mod -modfile="$WORK/jd/go.mod" -tags moejs_jit -o "$WORK/jitdiff" ./jitdiff/cmd/jitdiff) >"$log" 2>&1
		rc=$?
		if [ $rc = 0 ]; then
			pin env MOEJS_JIT_STATS=1 "$WORK/jitdiff" -seed 1 -n "$JITDIFF_SEEDS" -modes interp,jit0,jit1,tier -j 8 $JDENV -out "$WORK/jitdiff-fails" >>"$log" 2>&1
			rc=$?
		fi
		set -e
		t1=$(date +%s)
		js=$(grep '^jitdiff: ' "$log" | sed 's/ (modes.*//; s/^jitdiff: //' || true)
		d="exit $rc [$js]"
		if [ "$JITFILES" = 0 ]; then
			d="$d; no moejs_jit files in engine: the JIT never ran"
		else
			# The workers' MOEJS_JIT_STATS lines, as the driver prints them
			# (indented, the first worker of each mode).
			nl=$(grep -c '^  moejs-jit: ' "$log" || true)
			[ "$nl" != 0 ] || d="$d; the workers printed no JIT stats: the JIT did not run"
			[ "$nl" = 0 ] || d="$d; a worker compiled at least $(grep '^  moejs-jit: compiled [0-9]* functions' "$log" | sed 's/^  moejs-jit: compiled //; s/ functions.*//' | sort -n | tail -1) functions"
		fi
		if [ $rc = 0 ]; then note jitdiff pass $((t1 - t0)) "$d"; else note jitdiff FAIL $((t1 - t0)) "$d; failing programs in $WORK/jitdiff-fails"; fi
		;;
	internal)
		log=$WORK/internal.log
		t0=$(date +%s)
		if [ ! -d "$T/internal/jit" ]; then
			note internal skip 0 "no internal/jit in the tree"
			continue
		fi
		set +e
		(cd "$T" && pin go test -count=1 -tags moejs_jit ./internal/jit/...) >"$log" 2>&1
		rc=$?
		rca=skip
		if [ -x "$QEMU" ]; then
			echo "== linux/arm64 under QEMU" >>"$log"
			# Under the emulator a plain "as" is the host's x86 assembler,
			# whose --version the oracle checks; it finds the cross one
			# through MOEJS_JIT_AS_ARM64 (ARM64_AS, default the aarch64
			# binutils in ~/opt).
			(cd "$T" && pin env GOARCH=arm64 CGO_ENABLED=0 MOEJS_JIT_AS_ARM64="$ARM64_AS" \
				go test -count=1 -tags moejs_jit -exec "$QEMU" ./internal/jit/...) >>"$log" 2>&1
			rca=$?
		fi
		set -e
		t1=$(date +%s)
		if [ $rc = 0 ] && { [ $rca = 0 ] || [ $rca = skip ]; }; then
			note internal pass $((t1 - t0)) "amd64 exit $rc, arm64 (qemu) exit $rca"
		else
			note internal FAIL $((t1 - t0)) "amd64 exit $rc, arm64 (qemu) exit $rca; $(failures "$log")"
		fi
		;;
	arm64)
		log=$WORK/arm64.log
		: >"$log"
		t0=$(date +%s)
		if [ ! -x "$QEMU" ]; then
			note arm64 skip 0 "no $QEMU"
			continue
		fi
		set +e
		(cd "$T" && pin env GOARCH=arm64 CGO_ENABLED=0 go test -c -tags moejs_jit -o "$WORK/engine-arm64.test" ./engine) >>"$log" 2>&1
		rcb=$?
		# Tests that run themselves again in a child process (TestJITOps*)
		# exec os.Args[0], and this machine runs no arm64 binary by itself
		# (no binfmt_misc entry): with QEMU's -0, argv[0] is a wrapper that
		# starts the binary under QEMU again.
		printf '#!/bin/sh\nexec "%s" -0 "%s" "%s" "$@"\n' "$QEMU" "$WORK/engine-arm64.sh" "$WORK/engine-arm64.test" >"$WORK/engine-arm64.sh"
		chmod +x "$WORK/engine-arm64.sh"
		# This checkout's jitdiff against the tree's moejs (jdmod), as the
		# jitdiff part builds it: bench/go.mod's replace points at this
		# checkout's root, and workers built with it would run this
		# checkout's engine, not the tree's.
		rd=$REPO/bench
		(jdmod && cd "$rd" && pin env GOARCH=arm64 CGO_ENABLED=0 go build -mod=mod -modfile="$WORK/jd/go.mod" -tags moejs_jit -o "$WORK/jitdiff-arm64" ./jitdiff/cmd/jitdiff) >>"$log" 2>&1
		rcj=$?
		res=
		bad=0 kn=
		[ $rcb = 0 ] && [ $rcj = 0 ] || bad=1
		for o in 0 1; do
			[ $rcb = 0 ] || break
			echo "== engine jit$o" >>"$log"
			(cd "$T/engine" && pin env MOEJS_JIT=1 MOEJS_JIT_THRESHOLD=0 MOEJS_JIT_OPT=$o MOEJS_JIT_STATS=1 \
				"$WORK/engine-arm64.sh" -test.run "$ARM64_RUN" -test.count=1 -test.timeout 60m) >"$WORK/arm64-jit$o.log" 2>&1
			rc=$?
			cat "$WORK/arm64-jit$o.log" >>"$log"
			res="$res engine-jit$o=$rc"
			if [ $rc != 0 ]; then
				if k=$(knownonly arm64-jit$o "$WORK/arm64-jit$o.log") && [ -n "$k" ]; then
					kn="$kn jit$o: $k;"
				else
					bad=1
				fi
			fi
		done
		if [ $rcj = 0 ]; then
			echo "== jitdiff" >>"$log"
			# The workers run under QEMU; the driver, which only compares,
			# is this machine's build.
			(cd "$rd" && pin go build -mod=mod -modfile="$WORK/jd/go.mod" -o "$WORK/jitdiff-host" ./jitdiff/cmd/jitdiff) >>"$log" 2>&1
			pin env MOEJS_JIT_STATS=1 "$WORK/jitdiff-host" -worker "$QEMU $WORK/jitdiff-arm64" -seed 1 -n "$ARM64_SEEDS" -modes interp,jit0,jit1 -j 4 -limit 60s -hang 300s -maxfails 5 >>"$log" 2>&1
			rc=$?
			res="$res jitdiff=$rc"
			[ $rc = 0 ] || bad=1
			# The workers' JIT counters, as the jitdiff part reads them: none
			# means the workers ran no JIT (an engine without it).
			nl=$(grep -c '^  moejs-jit: ' "$log" || true)
			if [ "$nl" = 0 ] && [ "$JITFILES" != 0 ]; then
				res="$res (the arm64 workers printed no JIT stats: the JIT did not run)"
				bad=1
			fi
		fi
		# D on arm64: the most regions a jit1 engine run or jitdiff worker
		# reported. ARM64_D=1 (a tree whose D runs on arm64) fails the part
		# when none did.
		dmax=$(grep -E '^ *moejs-jit: D regions [0-9]+' "$log" | sed -E 's/.*D regions ([0-9]+).*/\1/' | sort -n | tail -1)
		if [ -n "$dmax" ]; then
			res="$res; D regions up to $dmax"
		else
			res="$res; no D counters"
		fi
		if [ "${ARM64_D:-0}" = 1 ] && [ "${dmax:-0}" = 0 ]; then
			res="$res (ARM64_D=1: D made no region on arm64)"
			bad=1
		fi
		set -e
		t1=$(date +%s)
		js=$(grep '^jitdiff: ' "$log" | sed 's/ (modes.*//; s/^jitdiff: //' || true)
		d="build engine=$rcb jitdiff=$rcj;$res [$js]"
		if [ "$JITFILES" = 0 ]; then
			d="$d; no moejs_jit files in engine: the JIT never ran"
		fi
		if [ $bad != 0 ]; then
			note arm64 FAIL $((t1 - t0)) "$d; $(failures "$log")"
		elif [ -n "$kn" ]; then
			note arm64 known $((t1 - t0)) "$d; known:$kn"
		else
			note arm64 pass $((t1 - t0)) "$d"
		fi
		;;
	bugs)
		# This checkout's bench/jitbugs, against the tree's engine: each
		# reproducer passes once its bug is fixed (or skips where it does
		# not apply), so the part lists the bugs still open in the tree.
		log=$WORK/bugs.log
		t0=$(date +%s)
		rm -rf "$T/bench/jitbugs"
		cp -r "$REPO/bench/jitbugs" "$T/bench/jitbugs"
		qe=
		[ ! -x "$QEMU" ] || qe="JITBUGS_QEMU=$QEMU"
		set +e
		(cd "$T/bench" && pin env $qe go test -count=1 -tags moejs_jit -timeout 60m -v ./jitbugs/) >"$log" 2>&1
		rc=$?
		set -e
		t1=$(date +%s)
		# A reproducer whose subtests all skipped (the D ones on a tree
		# without D) passes as a test; the summary says SKIP for it.
		d=$(awk '
			function flush() { if (n != "") { if (st == "PASS" && ns > 0 && sk == ns) st = "SKIP"; print n, st } }
			/^--- (PASS|FAIL|SKIP): TestBug[0-9]/ { flush(); st = $2; sub(/:/, "", st); n = $3; sub(/^TestBug/, "", n); sub(/[^0-9].*/, "", n); ns = 0; sk = 0; next }
			/^    --- (PASS|FAIL|SKIP): TestBug/ { ns++; if ($2 == "SKIP:") sk++ }
			END { flush() }' "$log" | sort -n | tr '\n' ';' | sed 's/;/; /g')
		if [ $rc = 0 ]; then
			note bugs pass $((t1 - t0)) "every reproducer passes or skips: $d"
		elif k=$(knownonly bugs "$log") && [ -n "$k" ]; then
			note bugs known $((t1 - t0)) "open as known ($k): $d"
		else
			note bugs FAIL $((t1 - t0)) "open (FAIL): $d"
		fi
		;;
	selftest)
		log=$WORK/selftest.log
		t0=$(date +%s)
		set +e
		WORK=$WORK/selftest CPUS=$CPUS FUZZTIME=${SELFTEST_FUZZTIME:-120s} sh "$SD/jit_diff_selftest.sh" "$T" >"$log" 2>&1
		rc=$?
		set -e
		t1=$(date +%s)
		d=$(grep -E '^selftest summary: ' "$log" | sed 's/^selftest summary: //')
		if [ $rc = 0 ]; then note selftest pass $((t1 - t0)) "$d"; else note selftest FAIL $((t1 - t0)) "$d $(tail -1 "$log")"; fi
		;;
	*) echo "jit_test.sh: unknown part $part" >&2; exit 2 ;;
	esac
done
echo "summary in $SUM"
cat "$SUM"
if grep -qE '^[^ ]+ +FAIL ' "$SUM"; then
	exit 1
fi
