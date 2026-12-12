#!/bin/sh
# jit_offcheck.sh <treeA> <treeB>: proves that two moejs trees built without
# the moejs_jit tag are the same where the JIT must leave the default build
# alone. Each tree is a directory or a git revision of this repository.
# Run it on a Linux machine with memory to spare (below); it builds the engine package of both
# trees several ways and exits nonzero, printing the differences, unless
# all of these match:
#
#   - the machine code of (*Realm).run, callAt, callValue, enterFrame and
#     constructAt (FUNCS), disassembled from the engine package's archive
#     for every arch in ARCHES (default amd64 arm64). In the archive the
#     linker has not resolved anything yet: a relocated operand shows the
#     symbol it names and zeros in the encoding, so the comparison is exact
#     and independent of where the linker puts things;
#   - the same functions in the linked engine test binary of the
#     benchmarks (gatebuild.sh: -ldflags=-funcalign=64), on the host arch, with
#     addresses made relative to the function's start and the encoding of
#     every PC-relative operand (sym(SB), x(IP)) masked;
#   - the inliner's verdict on those functions from -gcflags=-m=2 (the cost
#     line, and whether run is "considered 'big'"). The engine's -m=2
#     output is 1.3 GB, and the go command holds a compile's output in
#     memory: that step alone peaked at 11.6 GB (and 5.7 GB of swap),
#     and the OOM killer stopped a run of this check. So the
#     compile runs through a -toolexec wrapper that writes its output to a
#     file and hands the go command only the inliner's lines (the same
#     4,975 lines, byte for byte, peak 2.5 GB), with a build cache of its
#     own (M2CACHE): the action ID does not cover -toolexec, so the default
#     cache would replay filtered output to an unfiltered build;
#   - run's IR node count as the inliner's IsBigFunc counts it, when a Go
#     SDK patched to print it is there (NODES_SDK, default ~/gosdk-nodes;
#     NODES=0 skips it): run must stay under 5,000;
#   - the size, alignment and field offsets of FunctionData, closureObject,
#     funcObject, Realm, funcMeta, Object, interpState and the other
#     structs in TYPES, on amd64 and 386 (LAYOUT_ARCHES), read with reflect
#     from a file added to the engine package through go build -overlay
#     (the checkout is not touched);
#   - dispatchscreen.sh: its verdict and the dispatch path it prints must
#     be the same on both trees (a failure on both is a note, not a
#     difference).
#
# Environment: WORK (directory for the outputs, default a new temporary
# one, kept), CPUS (taskset list for the builds, default 0-9,11-19), ARCHES,
# FUNCS, TYPES, LAYOUT_ARCHES, NODES, NODES_SDK, M2CACHE (default
# ~/.cache/go-build-m2filter). GOFLAGS is cleared, so no
# tag from the environment leaks into the default build.
#
# jit_offcheck_selftest.sh checks the check: a tree against itself passes,
# and a tree with one changed line in run fails.
set -eu
[ $# -eq 2 ] || { sed -n '2,8p' "$0" >&2; exit 2; }
SD=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$SD/../.." && pwd)
WORK=${WORK:-$(mktemp -d "${TMPDIR:-/tmp}/offcheck.XXXXXX")}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)
CPUS=${CPUS:-0-9,11-19}
ARCHES=${ARCHES:-amd64 arm64}
FUNCS=${FUNCS:-run callAt callValue enterFrame constructAt}
TYPES=${TYPES:-FunctionData closureObject funcObject Realm funcMeta Object interpState frameInfo frameEnv Env Value Shape ICEntry String}
LAYOUT_ARCHES=${LAYOUT_ARCHES:-amd64 386}
NODES_SDK=${NODES_SDK:-$HOME/gosdk-nodes}
NODES=${NODES:-auto}
M2CACHE=${M2CACHE:-$HOME/.cache/go-build-m2filter}
export GOFLAGS=

# The -toolexec wrapper of the -m=2 build: a compile with -m=2 writes its
# output to a file, and only the inliner's verdict lines (or, when it
# fails, the last 100 lines) go to the go command.
cat >"$WORK/m2filter.sh" <<'EOF'
#!/bin/sh
case " $* " in
*" -m=2 "*) ;;
*) exec "$@" ;;
esac
f=$(mktemp "${TMPDIR:-/tmp}/m2.XXXXXX")
"$@" >"$f" 2>&1
rc=$?
if [ $rc = 0 ]; then
	grep -E "(cannot inline|can inline) |considered .big." "$f"
else
	tail -100 "$f"
fi
rm -f "$f"
exit $rc
EOF
chmod +x "$WORK/m2filter.sh"
HOSTARCH=$(go env GOARCH)

gocmd() {
	if command -v taskset >/dev/null 2>&1; then
		taskset -c "$CPUS" go "$@"
	else
		go "$@"
	fi
}

# tree <side> <dir or revision>: prints the directory of the side's tree.
tree() {
	if [ -d "$2" ]; then
		(cd "$2" && pwd)
		return
	fi
	rm -rf "$WORK/$1-tree"
	mkdir -p "$WORK/$1-tree"
	git -C "$REPO" archive "$2" | tar -x -C "$WORK/$1-tree"
	echo "$WORK/$1-tree"
}

# norm <archive|linked>: normalizes go tool objdump output of one function.
# The source positions go (a moved line is not a code change); addresses
# become offsets from the function's start, branch targets too; in linked
# mode the encoding of an instruction with a PC-relative operand is masked
# and an unresolved x(IP) displacement hidden.
norm() {
	awk -F '\t+' -v mode="$1" '
	function hex(s,    i, v) {
		v = 0
		s = tolower(s)
		sub(/^0x/, "", s)
		for (i = 1; i <= length(s); i++) v = v * 16 + index("0123456789abcdef", substr(s, i, 1)) - 1
		return v
	}
	/^TEXT / { sub(/\(SB\) .*/, "(SB)"); print; next }
	$2 ~ /^0x[0-9a-f]+$/ {
		a = hex($2)
		if (base == "") base = a
		enc = $3; asm = $4; rel = (NF >= 5 ? $5 : "")
		if (asm ~ /^(J[A-Z]*|CALL|LOOP[A-Z]*) 0x[0-9a-f]+$/) {
			t = asm; sub(/^[A-Z]+ /, "", t)
			sub(/0x[0-9a-f]+$/, "@" (hex(t) - base), asm)
		}
		if (mode == "linked" && (asm ~ /\(SB\)/ || asm ~ /\(IP\)/)) {
			gsub(/-?0x[0-9a-f]+\(IP\)/, "?(IP)", asm)
			enc = "<" length(enc) / 2 " bytes, pc-relative>"
		}
		n++
		bytes += length($3) / 2
		print enc "\t" asm (rel != "" ? "\t" rel : "")
	}
	END { print "# " n " instructions, " bytes " bytes" }
	'
}

# layout <tree> <out> <arch>: struct layouts through an overlay.
layout() {
	d=$WORK/overlay
	mkdir -p "$d"
	{
		printf 'package engine\n\nimport (\n\t"fmt"\n\t"reflect"\n\t"strings"\n)\n\n'
		printf '// ZZOffcheckLayout is added by jit_offcheck.sh through -overlay.\n'
		printf 'func ZZOffcheckLayout() string {\n\tvar b strings.Builder\n\tfor _, t := range []reflect.Type{\n'
		for ty in $TYPES; do printf '\t\treflect.TypeFor[%s](),\n' "$ty"; done
		printf '\t} {\n\t\tfmt.Fprintf(&b, "%%s size %%d align %%d\\n", t.Name(), t.Size(), t.Align())\n'
		printf '\t\tif t.Kind() == reflect.Struct {\n\t\t\tfor i := range t.NumField() {\n'
		printf '\t\t\t\tf := t.Field(i)\n\t\t\t\tfmt.Fprintf(&b, "\\t+%%d %%s %%s\\n", f.Offset, f.Name, f.Type)\n'
		printf '\t\t\t}\n\t\t}\n\t}\n\treturn b.String()\n}\n'
	} >"$d/layout.go"
	printf 'package main\n\nimport (\n\t"fmt"\n\n\t"github.com/MoeForge/moejs/engine"\n)\n\nfunc main() { fmt.Print(engine.ZZOffcheckLayout()) }\n' >"$d/main.go"
	printf '{"Replace":{"%s":"%s","%s":"%s"}}\n' \
		"$1/engine/zz_offcheck_layout.go" "$d/layout.go" \
		"$1/internal/zzoffcheck/main.go" "$d/main.go" >"$d/overlay.json"
	(cd "$1" && GOARCH=$3 gocmd build -tags= -overlay "$d/overlay.json" -o "$d/layout-$3" ./internal/zzoffcheck)
	if [ "$3" = "$HOSTARCH" ] || { [ "$HOSTARCH" = amd64 ] && [ "$3" = 386 ]; }; then
		"$d/layout-$3" >"$2" || { echo "jit_offcheck.sh: the $3 layout binary did not run" >&2; exit 1; }
	else
		echo "layout: cannot run a $3 binary on $HOSTARCH" >"$2"
	fi
}

side() { # side <a|b> <tree>
	s=$1 t=$2 o=$WORK/$1
	rm -rf "$o"
	mkdir -p "$o"
	echo "== $s: $t"
	for arch in $ARCHES; do
		(cd "$t" && GOARCH=$arch gocmd build -tags= -o "$WORK/$s-$arch.a" ./engine)
		for f in $FUNCS; do
			go tool objdump -s "engine\.\(\*Realm\)\.$f\$" "$WORK/$s-$arch.a" | norm archive >"$o/code-$arch-$f.s"
		done
	done
	(cd "$t" && gocmd test -c -tags= -ldflags=-funcalign=64 -o "$WORK/$s-engine.test" ./engine)
	for f in $FUNCS; do
		go tool objdump -s "engine\.\(\*Realm\)\.$f\$" "$WORK/$s-engine.test" | norm linked >"$o/linked-$HOSTARCH-$f.s"
	done
	(cd "$t/engine" && GOCACHE=$M2CACHE gocmd build -tags= -gcflags=-m=2 -toolexec "$WORK/m2filter.sh" -o /dev/null . >"$WORK/$s-m2.txt" 2>&1) || {
		cat "$WORK/$s-m2.txt" >&2
		exit 1
	}
	pat=$(echo "$FUNCS" | tr ' ' '|')
	grep -E "(cannot inline|can inline) \(\*Realm\)\.($pat): |function \(\*Realm\)\.($pat) considered 'big'" "$WORK/$s-m2.txt" |
		sed -E 's/^[^ ]+: //' | sort >"$o/inliner.txt"
	# Every function has its verdict: an empty file on both sides would
	# compare equal.
	for f in $FUNCS; do
		grep -q "(\*Realm)\.$f: " "$o/inliner.txt" || {
			echo "jit_offcheck: no inliner verdict for (*Realm).$f in $s's -m=2 output ($WORK/$s-m2.txt)" >&2
			exit 1
		}
	done
	if [ "$NODES" != 0 ] && [ -x "$NODES_SDK/bin/go" ]; then
		(cd "$t" && GOCACHE=$HOME/.cache/go-build-nodes GOROOT=$NODES_SDK MOEJS_NODES='(*Realm).run' \
			taskset -c "$CPUS" "$NODES_SDK/bin/go" build -a -tags= -o /dev/null ./engine 2>&1) |
			grep NODES | sort -u >"$o/nodes.txt" || true
	elif [ "$NODES" = 1 ]; then
		echo "jit_offcheck.sh: NODES=1 but no patched SDK at $NODES_SDK" >&2
		exit 1
	fi
	for arch in $LAYOUT_ARCHES; do
		layout "$t" "$o/layout-$arch.txt" "$arch"
	done
	# The screen's verdict and path, with the table's PC-relative address
	# and the source lines masked. Both trees must give the same; a base
	# that fails the screen is reported, not a difference.
	if sh "$SD/dispatchscreen.sh" "$WORK/$s-engine.test" "$t" >"$WORK/$s-screen.raw" 2>&1; then
		echo "pass" >"$o/screen-status.txt"
	else
		echo "FAIL" >"$o/screen-status.txt"
	fi
	sed -E -e 's/-?0x[0-9a-f]+\(IP\)/?(IP)/g' -e 's/^(	[a-z_0-9]+\.go):[0-9]+	/\1	/' \
		"$WORK/$s-screen.raw" >"$o/screen.txt"
}

A=$(tree a "$1")
B=$(tree b "$2")
side a "$A"
side b "$B"

fail=0
seen=
for f in $(cd "$WORK/a" && ls) $(cd "$WORK/b" && ls); do
	case " $seen " in *" $f "*) continue ;; esac
	seen="$seen $f"
	if [ ! -f "$WORK/a/$f" ] || [ ! -f "$WORK/b/$f" ]; then
		echo "DIFF $f: only in one tree"
		fail=1
		continue
	fi
	if ! cmp -s "$WORK/a/$f" "$WORK/b/$f"; then
		echo "DIFF $f:"
		diff -u "$WORK/a/$f" "$WORK/b/$f" | head -n "${DIFFLINES:-120}" || true
		fail=1
	fi
done
for s in a b; do
	if [ "$(cat "$WORK/$s/screen-status.txt")" != pass ]; then
		echo "note: the dispatch screen fails on $s (the same on both trees unless a DIFF above says otherwise)"
	fi
done

echo "== summary"
for f in $FUNCS; do
	for arch in $ARCHES; do
		printf '%-12s %-6s %s\n' "$f" "$arch" "$(tail -1 "$WORK/a/code-$arch-$f.s" | sed 's/^# //')"
	done
done
sed 's/^/inliner: /' "$WORK/a/inliner.txt"
[ ! -s "$WORK/a/nodes.txt" ] || sed 's/^/nodes: /' "$WORK/a/nodes.txt"
grep -h ' size ' "$WORK/a/layout-amd64.txt" | sed 's/^/amd64: /'
sed 's/^/screen: /' "$WORK/a/screen.txt"
echo "outputs in $WORK"
if [ $fail != 0 ]; then
	echo "jit_offcheck: FAIL: $1 and $2 differ"
	exit 1
fi
echo "jit_offcheck: ok: $1 and $2 are the same"
