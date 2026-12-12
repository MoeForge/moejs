#!/bin/sh
# jit_plugin.sh <base tree> <jit tree>: the plugin scenarios of
# bench/cmd/pluginbench (plugin_ab.sh's) with moejs at <base tree>, the
# default build, against <jit tree> built with -tags moejs_jit and run with
# MOEJS_JIT=1 (MOEJS_JIT_OPT=1, the JIT's own threshold unless THRESHOLD is
# set), and also with the tag and the JIT off (tagoff). Both sides check
# every request's result first, as plugin_ab.sh does; then ROUNDS rounds
# (default 3), the order rotated, every run on CPU $CPU (default 10) under
# flock $LOCK, CELLS and WARM as in plugin_ab.sh but one worker each
# (GOMAXPROCS=1 on one CPU). Run bench/testdata/plugins/fetch.sh and
# bench/scenarios/gen.py in this checkout first.
set -eu
[ $# -eq 2 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
SCN=$REPO/bench/testdata/scenarios
[ -f "$SCN/plugins.mjs" ] || { echo "jit_plugin.sh: $SCN is empty; run bench/scenarios/gen.py" >&2; exit 1; }
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/jitplugin.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
ROUNDS=${ROUNDS:-3}
CPU=${CPU:-10}
LOCK=${LOCK:-$HOME/moejs-bench/lock}
CPUS=${CPUS:-0-9,11-19}
CELLS=${CELLS:-small:1:6 agent100k:1:6 big8m:1:8}
WARM=${WARM:-2}
export GOFLAGS=
unset MOEJS_JIT MOEJS_JIT_THRESHOLD MOEJS_JIT_OPT MOEJS_JIT_STATS 2>/dev/null || true

tree() {
	if [ -d "$2" ]; then (cd "$2" && pwd); return; fi
	rm -rf "$WORK/$1-tree"; mkdir -p "$WORK/$1-tree"
	git -C "$REPO" archive "$2" | tar -x -C "$WORK/$1-tree"
	echo "$WORK/$1-tree"
}
build() { # build <name> <tree> <tags>
	cp "$REPO/bench/go.mod" "$WORK/$1.mod"; cp "$REPO/bench/go.sum" "$WORK/$1.sum"
	go mod edit -replace "github.com/MoeForge/moejs=$2" "$WORK/$1.mod"
	(cd "$REPO/bench" && taskset -c "$CPUS" go build -mod=mod -modfile="$WORK/$1.mod" -tags "$3" -ldflags=-funcalign=64 \
		-o "$WORK/pluginbench-$1" ./cmd/pluginbench)
}
build base "$(tree base "$1")" ""
build jit "$(tree jit "$2")" moejs_jit
th=
[ -z "${THRESHOLD:-}" ] || th="MOEJS_JIT_THRESHOLD=$THRESHOLD"
binof() { case $1 in base) echo base ;; *) echo jit ;; esac; }
envof() { case $1 in base | tagoff) echo "MOEJS_JIT=0" ;; jit) echo "MOEJS_JIT=1 MOEJS_JIT_OPT=1 $th" ;; esac; }
SIDES="base tagoff jit"

echo "checking that every side returns the same results"
seen=" "
for cell in $CELLS; do
	s=${cell%%:*}
	case $seen in *" $s "*) continue ;; esac
	seen="$seen$s "
	for side in $SIDES; do
		env $(envof $side) "$WORK/pluginbench-$(binof $side)" -dir "$SCN" -engine moejs -scenario "$s" -check "$WORK/check-$side-$s.txt"
	done
	for side in tagoff jit; do
		cmp -s "$WORK/check-base-$s.txt" "$WORK/check-$side-$s.txt" ||
			{ echo "jit_plugin.sh: $s: $side's results differ from base's, see $WORK/check-*-$s.txt" >&2; exit 1; }
	done
done
OUT=$WORK/ab.jsonl
: >"$OUT"
r=1
while [ $r -le "$ROUNDS" ]; do
	case $((r % 3)) in 1) order="base tagoff jit" ;; 2) order="tagoff jit base" ;; 0) order="jit base tagoff" ;; esac
	for cell in $CELLS; do
		s=${cell%%:*} rest=${cell#*:}
		w=${rest%%:*} d=${rest#*:}
		for side in $order; do
			res=$(flock "$LOCK" env GOMAXPROCS=1 $(envof $side) taskset -c "$CPU" "$WORK/pluginbench-$(binof $side)" -dir "$SCN" -engine moejs \
				-scenario "$s" -workers "$w" -warm "${WARM}s" -dur "${d}s" | tail -1)
			printf '{"round":%d,"side":"%s","result":%s}\n' "$r" "$side" "$res" >>"$OUT"
		done
	done
	echo "round $r of $ROUNDS done"
	r=$((r + 1))
done
python3 - "$OUT" <<'PY'
import json, statistics, sys
cells = {}
for line in open(sys.argv[1]):
    j = json.loads(line)
    r = j["result"]
    cells.setdefault((r["scenario"], r["workers"]), {}).setdefault(j["side"], []).append(r["rps"])
print("%-10s %3s  %22s  %22s  %22s  %8s  %8s" % ("scenario", "w", "base req/s", "tagoff req/s", "jit req/s", "tagoff", "jit"))
for (s, w), sides in cells.items():
    def cell(k):
        v = sides.get(k, [])
        return (statistics.median(v), "%.0f (%.0f-%.0f)" % (statistics.median(v), min(v), max(v))) if v else (float("nan"), "-")
    (md, td), (mt, tt), (mj, tj) = cell("base"), cell("tagoff"), cell("jit")
    print("%-10s %3d  %22s  %22s  %22s  %+7.1f%%  %+7.1f%%" % (s, w, td, tt, tj, 100 * (mt / md - 1), 100 * (mj / md - 1)))
PY
echo "results in $OUT"
