package node_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/node"
	"github.com/stretchr/testify/require"
)

func TestBufferUTF16LEAlignment(t *testing.T) {
	mod, err := moejs.Compile("utf16_align.mjs", `import { Buffer } from "node:buffer";
export function run() {
  const b = Buffer.from("A一", "utf16le");
  const aa = Buffer.from("AA", "utf16le");
  const odd = Buffer.from([0x41, 0x00, 0x42]);
  return JSON.stringify({
    hex: b.toString("hex"),
    indexOfNul: b.indexOf("\0", 0, "utf16le"),
    lastIndexOfNul: b.lastIndexOf("\0", undefined, "ucs2"),
    includesNul: b.includes("\0", "utf16le"),
    realChar: b.indexOf("一", 0, "utf16le"),
    rawBytes: b.indexOf(Buffer.from([0, 0])),
    neg3: b.indexOf("A", -3, "utf16le"),
    neg2: b.indexOf("一", -2, "utf16le"),
    neg1: b.indexOf("一", -1, "utf16le"),
    lastNeg1: b.lastIndexOf("一", -1, "utf16le"),
    lastOne: b.lastIndexOf("一", 1, "utf16le"),
    aaOne: aa.indexOf("A", 1, "utf16le"),
    aaLastOne: aa.lastIndexOf("A", 1, "utf16le"),
    oddB: odd.indexOf("B", 0, "utf16le"),
    oddA: odd.indexOf("A", 0, "utf16le"),
  });
}`)
	require.NoError(t, err)
	linked, err := moejs.Link(mod, node.Resolver(func(moejs.Referrer, string) (*moejs.Module, error) {
		return nil, os.ErrNotExist
	}))
	require.NoError(t, err)
	rt := moejs.NewRuntime(moejs.Options{})
	loop, err := eventloop.New(rt, eventloop.Options{})
	require.NoError(t, err)
	api, err := node.InstallLoop(loop, node.Options{})
	require.NoError(t, err)
	defer api.Close()
	hook, err := linked.Hook("run")
	require.NoError(t, err)
	var out moejs.Value
	require.NoError(t, loop.Run(func(rt *moejs.Runtime) error {
		if err := rt.Load(linked); err != nil {
			return err
		}
		var err error
		out, err = rt.Call(hook)
		return err
	}))
	require.Equal(t,
		`{"hex":"4100004e","indexOfNul":-1,"lastIndexOfNul":-1,"includesNul":false,"realChar":2,"rawBytes":1,"neg3":0,"neg2":2,"neg1":-1,"lastNeg1":2,"lastOne":-1,"aaOne":0,"aaLastOne":0,"oddB":-1,"oddA":0}`,
		out.String(),
	)
}

func TestBufferUTF16EncodingMatrix(t *testing.T) {
	const expr = `(() => {
  const b = Buffer.from("A一", "utf16le");
  const b6 = Buffer.from("A一B", "utf16le");
  const aa = Buffer.from("AA", "utf16le");
  const raw = Buffer.from([0, 0]);
  const aligned = Buffer.from([0, 78]);
  const results = (buf, value, encoding) => [
    buf.indexOf(value, 0, encoding),
    buf.lastIndexOf(value, undefined, encoding),
    buf.includes(value, 0, encoding),
  ];
  const safeCode = (fn) => {
    try { return fn(); } catch (e) { return e.code || e.name; }
  };
  const n3 = Buffer.from([0x00, 0x4e, 0x99]);
  const n3a = Buffer.from([0x41, 0x00, 0x99]);

  return {
    // Buffer/Uint8Array UTF-16LE/UCS-2 encoding matrix
    noEncoding: results(b, raw, undefined),
    stringUTF16: results(b, "\0", "utf16le"),
    bufferUTF16: results(b, raw, "utf16le"),
    uint8UTF16: results(b, new Uint8Array([0, 0]), "utf16le"),
    bufferUCS2: results(b, raw, "ucs2"),
    alignedUTF16: results(b, aligned, "utf16le"),
    uint8UCS2: results(b, new Uint8Array([0, 0]), "ucs2"),
    alignedUint8UCS2: results(b, new Uint8Array([0, 78]), "UCS-2"),
    upperUTF16LE: results(b, raw, "UTF-16LE"),
    objEncUTF16: results(b, raw, { toString() { return "utf16le"; } }),
    encAsSecondArg: [b.indexOf(raw, "utf16le"), b.indexOf(aligned, "utf16le")],

    // Forward & backward across odd, negative, NaN, and Infinity offsets
    offsetsAligned: [undefined, 0, 1, 2, 3, 4, -1, -2, -3, -4, -5, NaN, Infinity, -Infinity].map((off) => [
      b.indexOf(aligned, off, "utf16le"),
      b.lastIndexOf(aligned, off, "utf16le"),
      b.indexOf(new Uint8Array([0, 78]), off, "ucs2"),
      b.lastIndexOf(new Uint8Array([0, 78]), off, "ucs2"),
    ]),
    aaOddOffsets: [
      aa.indexOf(Buffer.from([0x41, 0]), 1, "utf16le"),
      aa.lastIndexOf(Buffer.from([0x41, 0]), 1, "utf16le"),
      aa.indexOf(Buffer.from([0x41, 0]), 3, "utf16le"),
      aa.lastIndexOf(Buffer.from([0x41, 0]), 3, "utf16le"),
      aa.indexOf(new Uint8Array([0x41, 0]), -3, "ucs2"),
      aa.lastIndexOf(new Uint8Array([0x41, 0]), -3, "ucs2"),
    ],

    // Odd-length needles
    oddLen1: [
      results(b, Buffer.from([0x41]), "utf16le"),
      results(b, Buffer.from([0x00]), "ucs2"),
      results(b, new Uint8Array([0x00]), "utf16le"),
    ],
    oddLen3: [0, 1, 2, 3, 4, -1, -2, -3, -4, -5].map((off) => [
      b6.indexOf(n3, off, "utf16le"),
      b6.lastIndexOf(n3, off, "utf16le"),
      b6.indexOf(n3a, off, "ucs2"),
      b6.lastIndexOf(n3a, off, "ucs2"),
    ]),

    // Empty needles
    emptyNeedles: ["", Buffer.alloc(0), new Uint8Array(0)].map((needle) => [
      b.indexOf(needle, 0, "utf16le"),
      b.indexOf(needle, 1, "utf16le"),
      b.indexOf(needle, -1, "utf16le"),
      b.indexOf(needle, 9, "utf16le"),
      b.lastIndexOf(needle, undefined, "utf16le"),
      b.lastIndexOf(needle, 1, "utf16le"),
      b.lastIndexOf(needle, -1, "utf16le"),
      b.lastIndexOf(needle, -9, "utf16le"),
    ]),

    // Unknown / non-string / Symbol encodings
    unknownEnc: {
      strBad: [safeCode(() => b.indexOf("A", 0, "nope")), safeCode(() => b.lastIndexOf("A", undefined, "nope")), safeCode(() => b.includes("A", 0, "nope"))],
      strEmpty: safeCode(() => b.indexOf("A", 0, "")),
      bufBad: [safeCode(() => b.indexOf(raw, 0, "nope")), safeCode(() => b.lastIndexOf(raw, undefined, "nope")), safeCode(() => b.includes(raw, 0, "nope"))],
      u8Bad: [safeCode(() => b.indexOf(new Uint8Array([0, 0]), 0, "nope")), safeCode(() => b.lastIndexOf(new Uint8Array([0, 0]), undefined, "nope")), safeCode(() => b.includes(new Uint8Array([0, 0]), 0, "nope"))],
      bufEmptyEnc: safeCode(() => b.indexOf(raw, 0, "")),
      bufNumEnc: safeCode(() => b.indexOf(raw, 0, 123)),
      bufNullEnc: safeCode(() => b.indexOf(raw, 0, null)),
      bufSymEnc: safeCode(() => b.indexOf(raw, 0, Symbol.iterator)),
      badValBadEnc: safeCode(() => b.indexOf({}, 0, "nope")),
    },

    // Number branches (raw byte search regardless of encoding)
    numbers: {
      numUtf16: [b.indexOf(0, 0, "utf16le"), b.lastIndexOf(0, undefined, "utf16le"), b.includes(0, 0, "utf16le")],
      numUcs2Off1: [b.indexOf(0, 1, "ucs2"), b.lastIndexOf(0, 1, "ucs2")],
      numBadEnc: [b.indexOf(0, 0, "nope"), b.lastIndexOf(0, undefined, "nope"), b.includes(0, 0, "nope")],
      numEncSecond: [b.indexOf(0, "utf16le"), b.indexOf(0x4e, 0, "utf16le")],
    },
  };
})()`

	mod, err := moejs.Compile("utf16_matrix.mjs", `import { Buffer } from "node:buffer";
export function run() { return JSON.stringify(`+expr+`); }`)
	require.NoError(t, err)
	linked, err := moejs.Link(mod, node.Resolver(func(moejs.Referrer, string) (*moejs.Module, error) {
		return nil, os.ErrNotExist
	}))
	require.NoError(t, err)
	rt := moejs.NewRuntime(moejs.Options{})
	loop, err := eventloop.New(rt, eventloop.Options{})
	require.NoError(t, err)
	api, err := node.InstallLoop(loop, node.Options{})
	require.NoError(t, err)
	defer api.Close()
	hook, err := linked.Hook("run")
	require.NoError(t, err)
	var out moejs.Value
	require.NoError(t, loop.Run(func(rt *moejs.Runtime) error {
		if err := rt.Load(linked); err != nil {
			return err
		}
		var err error
		out, err = rt.Call(hook)
		return err
	}))

	// Golden expectation observed on Node.js v24.18.0.
	const wantNode24 = `{"noEncoding":[1,1,true],"stringUTF16":[-1,-1,false],"bufferUTF16":[-1,-1,false],"uint8UTF16":[-1,-1,false],"bufferUCS2":[-1,-1,false],"alignedUTF16":[2,2,true],"uint8UCS2":[-1,-1,false],"alignedUint8UCS2":[2,2,true],"upperUTF16LE":[-1,-1,false],"objEncUTF16":[-1,-1,false],"encAsSecondArg":[-1,2],"offsetsAligned":[[2,2,2,2],[2,-1,2,-1],[2,-1,2,-1],[2,2,2,2],[-1,2,-1,2],[-1,2,-1,2],[-1,2,-1,2],[2,2,2,2],[2,-1,2,-1],[2,-1,2,-1],[2,-1,2,-1],[2,2,2,2],[-1,2,-1,2],[2,-1,2,-1]],"aaOddOffsets":[0,0,-1,2,0,0],"oddLen1":[[-1,-1,false],[-1,-1,false],[-1,-1,false]],"oddLen3":[[2,-1,0,0],[2,-1,0,0],[2,2,-1,0],[2,2,-1,0],[-1,2,-1,0],[-1,2,-1,0],[-1,2,-1,0],[2,2,-1,0],[2,2,-1,0],[2,-1,0,0]],"emptyNeedles":[[0,1,3,4,4,1,3,0],[0,1,3,4,4,1,3,0],[0,1,3,4,4,1,3,0]],"unknownEnc":{"strBad":["ERR_UNKNOWN_ENCODING","ERR_UNKNOWN_ENCODING","ERR_UNKNOWN_ENCODING"],"strEmpty":"ERR_UNKNOWN_ENCODING","bufBad":[1,1,true],"u8Bad":[1,1,true],"bufEmptyEnc":1,"bufNumEnc":1,"bufNullEnc":1,"bufSymEnc":"TypeError","badValBadEnc":"ERR_INVALID_ARG_TYPE"},"numbers":{"numUtf16":[1,2,true],"numUcs2Off1":[1,1],"numBadEnc":[1,2,true],"numEncSecond":[1,3]}}`
	require.JSONEq(t, wantNode24, out.String())

	// Cross-check live against local node when available.
	nodeBin := os.Getenv("MOEJS_NODE")
	if nodeBin == "" {
		if p, err := exec.LookPath("node"); err == nil {
			nodeBin = p
		}
	}
	if nodeBin != "" {
		cmd := exec.Command(nodeBin, "-e", "process.stdout.write(JSON.stringify("+expr+"))")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		live, err := cmd.Output()
		require.NoError(t, err, "node stderr: %s", stderr.String())
		require.JSONEq(t, string(live), out.String())
		var gotMap map[string]any
		require.NoError(t, json.Unmarshal([]byte(out.String()), &gotMap))
		require.Equal(t, []any{float64(-1), float64(-1), false}, gotMap["bufferUTF16"])
		require.Equal(t, []any{float64(-1), float64(-1), false}, gotMap["uint8UTF16"])
		require.Equal(t, []any{float64(-1), float64(-1), false}, gotMap["bufferUCS2"])
	}
}
