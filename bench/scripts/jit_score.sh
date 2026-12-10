#!/bin/sh
# jit_score.sh <base tree> <jit tree>: the V8 v7 suite and the kernels of
# bench/jitkernels in four modes, on a Linux benchmark machine:
#
#   base    <base tree>, the default build (no tag)
#   tagoff  <jit tree> with -tags moejs_jit and MOEJS_JIT=0
#   b1      <jit tree>, MOEJS_JIT=1 MOEJS_JIT_OPT=0 (the baseline JIT)
#   b1d     <jit tree>, MOEJS_JIT=1 MOEJS_JIT_OPT=1 (baseline + D)
#
# Each tree is a directory or a git revision. The binaries are this
# checkout's bench/cmd/v8bench and bench/jitkernels, built once per tree
# against its moejs with -ldflags=-funcalign=64 (gatebuild.sh says why).
# ROUNDS rounds (default 3), the order of the modes rotated each round so
# that no mode always runs first; every run on CPU $CPU (default 10) with
# GOMAXPROCS=1, under flock $LOCK (default ~/moejs-bench/lock). The timed
# runs do not set MOEJS_JIT_STATS (counting costs); after them each
# benchmark runs once more per JIT mode with MOEJS_JIT_STATS=1, untimed,
# and its counters are printed per mode and benchmark.
#
# It prints the median score of each benchmark and mode with its min-max,
# the ratios against base, the total (the suite's geometric mean), the
# kernels' ns per step, and the JIT counters. PLUGIN=1 also runs
# jit_plugin.sh, the plugin scenarios with base against the jit tree.
#
# The D check, from those counters (the D tier's "moejs-jit: D regions N
# ..." line and its "D exit" lines): b1d must have made D regions and run
# them (entries from Go or exits from a region), and b1 must have made none.
# A b1d score says nothing about D until this passes; the exit status is
# nonzero when it fails.
#
# Environment: WORK (default a new temporary directory, kept), ROUNDS,
# MODES (default "base tagoff b1 b1d"), CPU, LOCK, CPUS (taskset list of the
# builds, default 0-9,11-19), THRESHOLD (MOEJS_JIT_THRESHOLD of b1 and b1d,
# default unset: the JIT's own), FILES (v8bench -only, default all),
# KERNELS=0 skips the kernels, PLUGIN.
set -eu
[ $# -eq 2 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jitscore.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
ROUNDS=${ROUNDS:-3}
MODES=${MODES:-base tagoff b1 b1d}
CPU=${CPU:-10}
LOCK=${LOCK:-$HOME/moejs-bench/lock}
CPUS=${CPUS:-0-9,11-19}
FILES=${FILES:-richards,deltablue,crypto,raytrace,earley-boyer,regexp,splay,navier-stokes}
KERNELS=${KERNELS:-1}
export GOFLAGS=
unset MOEJS_JIT MOEJS_JIT_THRESHOLD MOEJS_JIT_OPT MOEJS_JIT_STATS 2>/dev/null || true

tree() { # tree <side> <rev or dir>
	if [ -d "$2" ]; then
		(cd "$2" && pwd)
		return
	fi
	rm -rf "$WORK/$1-tree"
	mkdir -p "$WORK/$1-tree"
	git -C "$REPO" archive "$2" | tar -x -C "$WORK/$1-tree"
	echo "$WORK/$1-tree"
}
BASE=$(tree base "$1")
JIT=$(tree jit "$2")

# build <name> <tree> <tags>: v8bench-<name> and jitkernels-<name>.
build() {
	cp "$REPO/bench/go.mod" "$WORK/$1.mod"
	cp "$REPO/bench/go.sum" "$WORK/$1.sum"
	go mod edit -replace "github.com/MoeForge/moejs=$2" "$WORK/$1.mod"
	(cd "$REPO/bench" && taskset -c "$CPUS" go build -mod=mod -modfile="$WORK/$1.mod" -tags "$3" -ldflags=-funcalign=64 \
		-o "$WORK/v8bench-$1" ./cmd/v8bench)
	(cd "$REPO/bench" && taskset -c "$CPUS" go build -mod=mod -modfile="$WORK/$1.mod" -tags "$3" -ldflags=-funcalign=64 \
		-o "$WORK/jitkernels-$1" ./jitkernels)
}
echo "building $(date '+%T')"
build base "$BASE" ""
build jit "$JIT" moejs_jit
[ -f "${MOEJS_V8_DIR:-$HOME/.cache/moejs/v8-v7}/run.js" ] || sh "$REPO/bench/v8suite/fetch.sh"

binof() { case $1 in base) echo base ;; *) echo jit ;; esac; }
envof() {
	th=
	[ -z "${THRESHOLD:-}" ] || th="MOEJS_JIT_THRESHOLD=$THRESHOLD"
	case $1 in
	base | tagoff) echo "MOEJS_JIT=0" ;;
	b1) echo "MOEJS_JIT=1 MOEJS_JIT_OPT=0 $th" ;;
	b1d) echo "MOEJS_JIT=1 MOEJS_JIT_OPT=1 $th" ;;
	*) echo "jit_score.sh: unknown mode $1" >&2; exit 2 ;;
	esac
}

# timed <out> <stderr> <cmd...>: one run on CPU; the round holds the lock.
timed() {
	o=$1 e=$2
	shift 2
	env GOMAXPROCS=1 taskset -c "$CPU" "$@" >"$o" 2>"$e" || echo "exit $?" >>"$e"
}

set -- $MODES
n=$#
r=1
while [ $r -le "$ROUNDS" ]; do
	exec 9>"$LOCK"
	flock 9
	# Rotate: round r starts with mode ((r-1) mod n).
	k=$(((r - 1) % n))
	order=
	i=0
	for m in $MODES; do
		if [ $i -ge $k ]; then order="$order $m"; fi
		i=$((i + 1))
	done
	i=0
	for m in $MODES; do
		if [ $i -lt $k ]; then order="$order $m"; fi
		i=$((i + 1))
	done
	for m in $order; do
		b=$(binof "$m")
		for f in $(echo "$FILES" | tr ',' ' '); do
			timed "$WORK/v8-$m-r$r-$f.json" "$WORK/v8-$m-r$r-$f.err" env $(envof "$m") "$WORK/v8bench-$b" -json -only "$f" score
		done
		if [ "$KERNELS" = 1 ]; then
			timed "$WORK/k-$m-r$r.json" "$WORK/k-$m-r$r.err" env $(envof "$m") "$WORK/jitkernels-$b" -json
		fi
	done
	flock -u 9
	exec 9>&-
	echo "round $r of $ROUNDS done $(date '+%T') (order:$order)"
	r=$((r + 1))
done
# The JIT's counters, from one more run of each benchmark per JIT mode with
# MOEJS_JIT_STATS=1, untimed, on the build CPUs: counting costs (a Call
# exit's reason is a map entry keyed by a string), so the timed runs above
# run without it.
for m in $MODES; do
	case $m in base | tagoff) continue ;; esac
	for f in $(echo "$FILES" | tr ',' ' '); do
		env $(envof "$m") MOEJS_JIT_STATS=1 GOMAXPROCS=1 taskset -c "$CPUS" "$WORK/v8bench-jit" -json -only "$f" score \
			>"$WORK/v8-$m-stats-$f.json" 2>"$WORK/v8-$m-stats-$f.err" || echo "exit $?" >>"$WORK/v8-$m-stats-$f.err"
	done
done

python3 - "$WORK" "$ROUNDS" "$MODES" "$FILES" <<'EOF'
import glob, json, math, os, re, statistics, sys
work, rounds, modes, files = sys.argv[1], int(sys.argv[2]), sys.argv[3].split(), sys.argv[4].split(",")
# The suite's benchmarks per file: score lines name them.
scores = {}   # (mode, bench) -> [score per round]
errors = {}
for m in modes:
    for r in range(1, rounds + 1):
        for f in files:
            p = os.path.join(work, "v8-%s-r%d-%s.json" % (m, r, f))
            try:
                j = json.load(open(p))
            except Exception as e:
                errors.setdefault(m, []).append("%s r%d: %s" % (f, r, open(p.replace(".json", ".err")).read().strip()[-300:] if os.path.exists(p.replace(".json", ".err")) else e))
                continue
            for k, v in j["scores"].items():
                if k == "Score":
                    continue
                try:
                    scores.setdefault((m, k), []).append(float(v))
                except ValueError:
                    errors.setdefault(m, []).append("%s r%d: %s" % (k, r, v))
benches = []
for (m, k) in scores:
    if k not in benches:
        benches.append(k)
order = ["Richards", "DeltaBlue", "Crypto", "RayTrace", "EarleyBoyer", "RegExp", "Splay", "NavierStokes"]
benches.sort(key=lambda b: order.index(b) if b in order else 99)
def med(xs): return statistics.median(xs) if xs else float("nan")
hdr = "%-13s" % "benchmark" + "".join("  %22s" % m for m in modes) + "".join("  %8s" % (m + "/base") for m in modes if m != "base")
print(hdr)
totals = {m: [] for m in modes}
for b in benches:
    row = "%-13s" % b
    for m in modes:
        xs = scores.get((m, b), [])
        totals[m].append(med(xs))
        row += "  %22s" % ("%.0f (%.0f-%.0f)" % (med(xs), min(xs), max(xs)) if xs else "-")
    d = med(scores.get(("base", b), []))
    for m in modes:
        if m == "base":
            continue
        row += "  %7.2fx" % (med(scores.get((m, b), [])) / d) if d == d and d > 0 else "  %8s" % "-"
    print(row)
def geo(xs):
    xs = [x for x in xs if x == x and x > 0]
    return math.exp(sum(map(math.log, xs)) / len(xs)) if xs else float("nan")
row = "%-13s" % "Score (geo)"
for m in modes:
    row += "  %22.0f" % geo(totals[m])
for m in modes:
    if m != "base":
        row += "  %7.2fx" % (geo(totals[m]) / geo(totals["base"])) if "base" in totals else ""
print(row)
for m, es in errors.items():
    print("errors in %s:" % m)
    for e in es[:10]:
        print("  " + e)
# Kernels.
ks = {}
for m in modes:
    for r in range(1, rounds + 1):
        p = os.path.join(work, "k-%s-r%d.json" % (m, r))
        if not os.path.exists(p):
            continue
        for line in open(p):
            line = line.strip()
            if line.startswith("{"):
                j = json.loads(line)
                ks.setdefault((m, j["kernel"]), []).append(j["ns_per_step"])
if ks:
    print()
    print("%-26s" % "kernel (ns/step, min)" + "".join("  %9s" % m for m in modes) + "".join("  %8s" % ("base/" + m) for m in modes if m != "base"))
    names = []
    for (m, k) in ks:
        if k not in names:
            names.append(k)
    for k in names:
        row = "%-26s" % k
        for m in modes:
            xs = ks.get((m, k), [])
            row += "  %9.2f" % min(xs) if xs else "  %9s" % "-"
        d = min(ks.get(("base", k), [float("nan")]))
        for m in modes:
            if m != "base":
                xs = ks.get((m, k), [])
                row += "  %7.2fx" % (d / min(xs)) if xs and d == d else "  %8s" % "-"
        print(row)
# JIT counters, from the untimed MOEJS_JIT_STATS run of each benchmark.
print()
for m in modes:
    if m in ("base", "tagoff"):
        continue
    for f in files:
        p = os.path.join(work, "v8-%s-stats-%s.err" % (m, f))
        if os.path.exists(p):
            t = open(p).read().strip()
            if t:
                print("%s %s stats: %s" % (m, f, " | ".join(t.splitlines()[-12:])))
# The D check.
def dcount(m):
    regions = entries = exits = 0
    seen = False
    for f in files:
        p = os.path.join(work, "v8-%s-stats-%s.err" % (m, f))
        if not os.path.exists(p):
            continue
        for line in open(p):
            r = re.search(r"moejs-jit: D regions (\d+)", line)
            if r:
                seen = True
                regions += int(r.group(1))
                e = re.search(r"entries from Go (\d+)", line)
                if e:
                    entries += int(e.group(1))
            x = re.match(r"\s*moejs-jit: D exit \S+ (\d+)\s*$", line)
            if x:
                exits += int(x.group(1))
    return seen, regions, entries, exits
verdict = []
if "b1d" in modes:
    seen, regions, entries, exits = dcount("b1d")
    if not seen:
        verdict.append("FAIL b1d: no D counters printed (D is not in this build, or its counters are not in JITStats)")
    elif regions == 0:
        verdict.append("FAIL b1d: D made no region on any benchmark")
    elif entries + exits == 0:
        verdict.append("FAIL b1d: D made %d regions but none ran (no entry from Go, no exit)" % regions)
    else:
        verdict.append("ok   b1d: D made %d regions; %d entries from Go, %d exits from regions" % (regions, entries, exits))
if "b1" in modes:
    seen, regions, entries, exits = dcount("b1")
    if regions or entries or exits:
        verdict.append("FAIL b1: MOEJS_JIT_OPT=0 and still %d D regions, %d entries, %d exits" % (regions, entries, exits))
    else:
        verdict.append("ok   b1: no D region (MOEJS_JIT_OPT=0)")
print()
for v in verdict:
    print("D check: " + v)
open(os.path.join(work, "dcheck.txt"), "w").write("\n".join(verdict) + "\n")
EOF
echo "outputs in $WORK"
dfail=0
! grep -q '^FAIL' "$WORK/dcheck.txt" 2>/dev/null || dfail=1
if [ "${PLUGIN:-0}" = 1 ]; then
	echo "== plugin scenarios: base against the JIT tree with the JIT on"
	WORK=$WORK/plugin ROUNDS=$ROUNDS CPU=$CPU LOCK=$LOCK sh "$SD/jit_plugin.sh" "$BASE" "$JIT"
fi

exit $dfail
