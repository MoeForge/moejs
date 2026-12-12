#!/bin/sh
# jit_offcheck_selftest.sh <revision>: checks jit_offcheck.sh itself. The
# revision against itself must pass; against a copy whose run has one line
# changed (LoadInt loads int16+0 as a uint16, a different instruction) it
# must fail on the code of amd64, arm64 and the linked binary; against a
# copy whose LoadInt line adds int(w&0) (the same value, a few more IR nodes
# for the inliner to count) it must fail on the inliner's verdict. Exits
# nonzero if any outcome is wrong. WORK as in jit_offcheck.sh.
set -eu
REV=${1:-HEAD}
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/offself.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
rm -rf "$WORK/base" "$WORK/changed" "$WORK/cost"
mkdir -p "$WORK/base" "$WORK/changed" "$WORK/cost"
git -C "$REPO" archive "$REV" | tar -x -C "$WORK/base"
git -C "$REPO" archive "$REV" | tar -x -C "$WORK/changed"
git -C "$REPO" archive "$REV" | tar -x -C "$WORK/cost"
old='regs[a] = IntValue(int(int16(w >> 16)))'
new='regs[a] = IntValue(int(uint16(w >> 16)))'
grep -qF "$old" "$WORK/changed/engine/interp_run.go" || { echo "selftest: the LoadInt line is not in $REV's run" >&2; exit 1; }
sed -i "s/int(int16(w >> 16)))/int(uint16(w >> 16)))/" "$WORK/changed/engine/interp_run.go"
[ "$(grep -cF "$new" "$WORK/changed/engine/interp_run.go")" = 1 ] || { echo "selftest: the edit did not change exactly one line" >&2; exit 1; }
sed -i "s/int(int16(w >> 16)))/int(int16(w>>16)) + int(w\&0))/" "$WORK/cost/engine/interp_run.go"
[ "$(grep -cF 'int(int16(w>>16)) + int(w&0))' "$WORK/cost/engine/interp_run.go")" = 1 ] || { echo "selftest: the cost edit did not change exactly one line" >&2; exit 1; }
ok=1
if WORK=$WORK/same sh "$SD/jit_offcheck.sh" "$WORK/base" "$REV" >"$WORK/same.txt" 2>&1; then
	echo "selftest: $REV vs $REV passes: ok"
else
	echo "selftest: FAIL: $REV vs $REV did not pass:"
	tail -40 "$WORK/same.txt"
	ok=0
fi
if WORK=$WORK/diff sh "$SD/jit_offcheck.sh" "$WORK/base" "$WORK/changed" >"$WORK/diff.txt" 2>&1; then
	echo "selftest: FAIL: the changed run passed"
	ok=0
else
	if grep -q '^DIFF code-amd64-run.s' "$WORK/diff.txt" && grep -q '^DIFF code-arm64-run.s' "$WORK/diff.txt" && grep -q '^DIFF linked-' "$WORK/diff.txt"; then
		echo "selftest: the changed run fails on amd64, arm64 and the linked binary: ok"
		grep '^DIFF' "$WORK/diff.txt" | sed 's/^/  /'
	else
		echo "selftest: FAIL: the changed run failed, but not on every code check:"
		grep '^DIFF\|FAIL' "$WORK/diff.txt"
		ok=0
	fi
fi
if WORK=$WORK/costdiff sh "$SD/jit_offcheck.sh" "$WORK/base" "$WORK/cost" >"$WORK/cost.txt" 2>&1; then
	echo "selftest: FAIL: the run with a higher inline cost passed"
	ok=0
elif grep -q '^DIFF inliner' "$WORK/cost.txt"; then
	echo "selftest: the run with a higher inline cost fails on the inliner's verdict: ok"
	grep '^DIFF' "$WORK/cost.txt" | sed 's/^/  /'
	grep -A4 '^DIFF inliner' "$WORK/cost.txt" | grep 'run' | sed 's/^/  /'
else
	echo "selftest: FAIL: the run with a higher inline cost failed, but not on the inliner's verdict:"
	grep '^DIFF\|FAIL\|jit_offcheck' "$WORK/cost.txt"
	ok=0
fi
echo "outputs in $WORK"
[ $ok = 1 ]
