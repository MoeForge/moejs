package webapi_test

import (
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/webapi"
	"github.com/stretchr/testify/require"
)

func runWebAPIScript(t *testing.T, source string) string {
	t.Helper()
	rt := moejs.NewRuntime(moejs.Options{})
	loop, err := eventloop.New(rt, eventloop.Options{})
	require.NoError(t, err)
	api, err := webapi.Install(loop, webapi.Options{})
	require.NoError(t, err)
	defer api.Close()
	result := ""
	require.NoError(t, rt.SetGlobal("done", moejs.NativeFunc(func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		result = moejs.Arg(args, 0).String()
		return moejs.Undefined(), nil
	})))
	s, err := moejs.CompileScript("regression.js", source)
	require.NoError(t, err)
	require.NoError(t, loop.Run(func(rt *moejs.Runtime) error {
		_, err := rt.RunScript(s)
		return err
	}))
	require.NotEmpty(t, result, "script did not settle")
	return result
}

func TestRequestBodyTransferAndMatrix(t *testing.T) {
	got := runWebAPIScript(t, `(async () => {
  const url = "https://example.org/submit";
  const post = () => new Request(url, { method: "POST", body: "abc" });
  const out = {};
  for (const method of ["GET", "HEAD", "PUT"]) {
    const input = post();
    try {
      const req = new Request(input, { method });
      out[method] = [req.method, await req.text(), input.bodyUsed];
    } catch (e) {
      out[method] = [e.name, input.bodyUsed];
    }
  }
  const input = post(), stream = input.body;
  const next = new Request(input);
  out.transfer = [stream === input.body, stream === next.body, stream.locked, input.bodyUsed, next.bodyUsed];
  try {
    const reader = stream.getReader();
    out.oldStreamRead = new TextDecoder().decode((await reader.read()).value);
    reader.releaseLock();
  } catch (e) { out.oldStreamRead = e.name; }
  out.newRequestRead = await next.text();

  // With init object preserving body from input Request whose stream was read.
  const input2 = post(), stream2 = input2.body;
  const next2 = new Request(input2, { method: "PUT" });
  out.initTransfer = [stream2 === input2.body, stream2 === next2.body, stream2.locked, await next2.text(), input2.bodyUsed];

  for (const [label, opts] of Object.entries({
    cacheWithoutMode: { cache: "only-if-cached" },
    cacheWithMode: { cache: "only-if-cached", mode: "same-origin" },
    streamWithoutDuplex: { method: "POST", body: new ReadableStream() },
    streamWithDuplex: { method: "POST", body: new ReadableStream(), duplex: "half" }
  })) {
    try { new Request(url, opts); out[label] = "ok"; }
    catch (e) { out[label] = e.name; }
  }

  let badCount = 0;
  for (const state of ["empty", "fresh", "used"]) {
    for (const method of ["GET", "HEAD", "PUT", "POST"]) {
      for (const variant of ["absent", "null", "emptyString", "replacement"]) {
        const req = state === "empty" ? new Request(url, { method: "POST" }) : post();
        if (state === "used") await req.text();
        const init = { method };
        if (variant !== "absent") init.body = variant === "null" ? null : variant === "emptyString" ? "" : "new";
        const expectTypeError =
          ((method === "GET" || method === "HEAD") && (variant === "emptyString" || variant === "replacement")) ||
          (state === "fresh" && (method === "GET" || method === "HEAD") && (variant === "absent" || variant === "null")) ||
          (state === "used" && (variant === "absent" || variant === "null"));
        if (state === "used" && (method === "GET" || method === "HEAD") && (variant === "absent" || variant === "null")) {
          // Per Fetch spec / Node 24: used body + GET/HEAD throws TypeError with bodyUsed=true.
        }
        let ok = true, body = "", used = req.bodyUsed;
        try {
          const result = new Request(req, init);
          body = await result.text();
          used = req.bodyUsed;
        } catch (e) {
          ok = false;
          used = req.bodyUsed;
          if (e.name !== "TypeError") badCount++;
        }
        if (expectTypeError && ok) badCount++;
        if (!expectTypeError && !ok) badCount++;
        if (state === "fresh" && (method === "GET" || method === "HEAD") && (variant === "absent" || variant === "null") && used !== false) badCount++;
      }
    }
  }
  out.matrixBadCount = badCount;
  return JSON.stringify(out);
})().then(done, e => done("ERROR: " + e))`)

	require.Equal(t,
		`{"GET":["TypeError",false],"HEAD":["TypeError",false],"PUT":["PUT","abc",true],"transfer":[true,false,true,true,false],"oldStreamRead":"TypeError","newRequestRead":"abc","initTransfer":[true,false,true,"abc",true],"cacheWithoutMode":"TypeError","cacheWithMode":"ok","streamWithoutDuplex":"TypeError","streamWithDuplex":"ok","matrixBadCount":0}`,
		got,
	)
}

func TestRequestBodyTransferCancelPropagation(t *testing.T) {
	got := runWebAPIScript(t, `(async () => {
  const url = "https://example.org/upload";
  const out = {};

  let seenReason = "";
  const rejectingStream = new ReadableStream({
    cancel(reason) {
      seenReason = reason;
      return Promise.resolve().then(() => { throw new Error("cancel boom: " + reason); });
    }
  });
  const r1 = new Request(url, { method: "POST", body: rejectingStream, duplex: "half" });
  void r1.body;
  const r2 = new Request(r1);
  try {
    await r2.body.cancel("why");
    out.reject = "unexpectedly fulfilled";
  } catch (e) {
    out.reject = [seenReason, e.name, e.message];
  }

  let settled = false;
  const resolvingStream = new ReadableStream({
    cancel(reason) {
      return Promise.resolve().then(() => { settled = reason === "done"; });
    }
  });
  const r3 = new Request(url, { method: "POST", body: resolvingStream, duplex: "half" });
  void r3.body;
  const r4 = new Request(r3);
  const v = await r4.body.cancel("done");
  out.resolve = [settled, v === undefined];

  return JSON.stringify(out);
})().then(done, e => done("ERROR: " + e))`)

	require.Equal(t, `{"reject":["why","Error","cancel boom: why"],"resolve":[true,true]}`, got)
}

func TestRequestBodyProxyClosureAndUnlock(t *testing.T) {
	h := newHarness(t, webapi.Options{})
	got := h.run(`
  const url = "https://example.org/submit";
  const out = {};

  // Empty stream close/error settles new reader.closed without read()
  // and unlocks the original stream by the next event loop tick.
  for (const mode of ["close", "error"]) {
    let ctrl;
    const s = new ReadableStream({ start(c) { ctrl = c; } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const r = new Request(a).body.getReader();
    let settled = "pending";
    r.closed.then(() => settled = "closed", e => settled = String(e));
    if (mode === "error") ctrl.error("source failed"); else ctrl.close();
    await new Promise(resolve => setImmediate(resolve));
    out["empty-" + mode] = [settled, s.locked];
  }

  // Reading to done unlocks old stream and delivers body once.
  {
    const s = new ReadableStream({ start(c) { c.enqueue(new Uint8Array([65, 66])); c.close(); } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const b = new Request(a);
    const lockedBefore = s.locked;
    const text = await b.text();
    await new Promise(resolve => setImmediate(resolve));
    out.readUntilDone = [lockedBefore, text, s.locked];
  }

  // Buffered chunks when downstream has not called read() yet must not be dropped.
  {
    let ctrl;
    const s = new ReadableStream({ start(c) { ctrl = c; } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const b = new Request(a);
    ctrl.enqueue(new Uint8Array([65, 66]));
    ctrl.enqueue(new Uint8Array([67]));
    ctrl.close();
    await new Promise(resolve => setImmediate(resolve));
    const lockedWhileBuffered = s.locked;
    const text = await b.text();
    await new Promise(resolve => setImmediate(resolve));
    out.buffered = [lockedWhileBuffered, text, s.locked];
  }

  // Pre-closed and pre-errored streams propagate without read().
  for (const kind of ["closed", "errored"]) {
    const s = new ReadableStream({ start(c) { if (kind === "closed") c.close(); else c.error("pre-err"); } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const r = new Request(a).body.getReader();
    let settled = "pending";
    r.closed.then(() => settled = "closed", e => settled = String(e));
    await new Promise(resolve => setImmediate(resolve));
    out["pre-" + kind] = [settled, s.locked];
  }

  // Buffered chunk followed by error waits for downstream read (matching Node 24 / pipeTo).
  {
    let ctrl;
    const s = new ReadableStream({ start(c) { ctrl = c; } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const b = new Request(a);
    const r = b.body.getReader();
    let settled = "pending";
    r.closed.then(() => settled = "closed", e => settled = String(e));
    ctrl.enqueue(new Uint8Array([65]));
    ctrl.error("boom");
    await new Promise(resolve => setImmediate(resolve));
    const beforeRead = [settled, s.locked];
    const first = new TextDecoder().decode((await r.read()).value);
    await new Promise(resolve => setImmediate(resolve));
    out.errAfterChunk = [beforeRead, first, settled, s.locked];
  }

  // Cancel forwards reason once, awaits cleanup, and unlocks old stream (including when buffered).
  {
    let ctrl;
    const reasons = [];
    let cleaned = false;
    const s = new ReadableStream({
      start(c) { ctrl = c; },
      cancel(reason) {
        reasons.push(reason);
        return Promise.resolve().then(() => { cleaned = true; });
      }
    });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const b = new Request(a);
    ctrl.enqueue(new Uint8Array([65]));
    await b.body.cancel("stop");
    await new Promise(resolve => setImmediate(resolve));
    out.cancelOnce = [reasons, cleaned, s.locked];
  }

  // Byte stream proxy must NOT copy byte stream flag (default proxy stream shares chunk on tee()).
  {
    const s = new ReadableStream({ type: "bytes", start(c) { c.enqueue(new Uint8Array([65, 66])); c.close(); } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const b = new Request(a);
    const [t1, t2] = b.body.tee();
    const c1 = (await t1.getReader().read()).value;
    const c2 = (await t2.getReader().read()).value;
    out.byteProxy = [c1 === c2, c1.buffer === c2.buffer, new TextDecoder().decode(c1)];
  }

  // Transferring a stream preserves hasSrc=false across proxy hops for no-cors rejection.
  {
    const s = new ReadableStream({ start(c) { c.enqueue(new Uint8Array([65])); c.close(); } });
    const a = new Request(url, { method: "POST", body: s, duplex: "half" });
    const mid = new Request(a);
    let noCorsErr = "ok";
    try { new Request(mid, { mode: "no-cors" }); } catch (e) { noCorsErr = e.name; }
    out.hasSrcPreserved = [noCorsErr, mid.bodyUsed];
  }

  // Proxy over a bytes-origin stream also remains a default stream (shares chunk on tee()).
  {
    const bytesReq = new Request(url, { method: "POST", body: new Uint8Array([65]) });
    const orig = bytesReq.body;
    const proxied = new Request(bytesReq);
    const [t1, t2] = proxied.body.tee();
    const c1 = (await t1.getReader().read()).value;
    const c2 = (await t2.getReader().read()).value;
    await new Promise(resolve => setImmediate(resolve));
    out.bytesOriginProxy = [c1 === c2, new TextDecoder().decode(c1), orig.locked];
  }

  return out;
`)

	require.JSONEq(t, `{
  "empty-close": ["closed", false],
  "empty-error": ["source failed", false],
  "readUntilDone": [true, "AB", false],
  "buffered": [true, "ABC", false],
  "pre-closed": ["closed", false],
  "pre-errored": ["pre-err", false],
  "errAfterChunk": [["pending", true], "A", "boom", false],
  "cancelOnce": [["stop"], true, false],
  "byteProxy": [true, true, "AB"],
  "hasSrcPreserved": ["TypeError", false],
  "bytesOriginProxy": [true, "A", false]
}`, got)
}

func TestRequestBodyDuplexAndModeValidation(t *testing.T) {
	h := newHarness(t, webapi.Options{})
	got := h.run(`
  const url = "https://example.org/submit";
  const stream = () => new ReadableStream({ start(c) { c.enqueue(new Uint8Array([65])); c.close(); } });
  const post = () => new Request(url, { method: "POST", body: stream(), duplex: "half" });
  const out = {};

  // Inherited, replacement, duplex, no-cors, and keepalive validation cases
  for (const [key, opts] of Object.entries({
    inherited: undefined,
    emptyInit: {},
    undefBody: { body: undefined },
    replacement: { body: stream() },
    explicitUndefDuplex: { body: stream(), duplex: undefined },
    explicit: { body: stream(), duplex: "half" },
    noCors: { body: stream(), duplex: "half", mode: "no-cors" },
    keepalive: { body: stream(), duplex: "half", keepalive: true },
    inheritNoCors: { mode: "no-cors" },
    inheritNullNoCors: { body: null, mode: "no-cors" },
    strNoCors: { body: "new", mode: "no-cors" },
    strKeepalive: { body: "new", keepalive: true }
  })) {
    const req = post();
    try {
      const x = opts === undefined ? new Request(req) : new Request(req, opts);
      out[key] = [await x.text(), req.bodyUsed];
    } catch (e) {
      out[key] = [e.name, req.bodyUsed];
    }
  }

  // init.duplex getter must be read exactly once on both valid and rejected calls.
  {
    let countValid = 0;
    const old1 = post();
    const r1 = new Request(old1, { body: stream(), get duplex() { countValid++; return "half"; } });
    let countReject = 0;
    const old2 = post();
    let rejectName = "ok";
    try {
      new Request(old2, { body: stream(), mode: "no-cors", get duplex() { countReject++; return "half"; } });
    } catch (e) { rejectName = e.name; }
    out.duplexGetter = [countValid, await r1.text(), old1.bodyUsed, countReject, rejectName, old2.bodyUsed];
  }

  // Inherited mode="no-cors" and keepalive=true from input Request apply to replacement stream,
  // and explicit overrides allow it.
  {
    const nc = new Request(url, { method: "POST", mode: "no-cors" });
    let ncErr = "ok";
    try { new Request(nc, { body: stream(), duplex: "half" }); } catch (e) { ncErr = e.name; }
    const ncOverride = new Request(nc, { body: stream(), duplex: "half", mode: "cors" });

    const ka = new Request(url, { method: "POST", keepalive: true });
    let kaErr = "ok";
    try { new Request(ka, { body: stream(), duplex: "half" }); } catch (e) { kaErr = e.name; }
    const kaOverride = new Request(ka, { body: stream(), duplex: "half", keepalive: false });

    out.inheritedFlags = [ncErr, await ncOverride.text(), kaErr, await kaOverride.text()];
  }

  // Reconstructible bytes body whose .body was accessed keeps hasSrc=true so mode="no-cors" succeeds.
  {
    const b = new Request(url, { method: "POST", body: "abc" });
    void b.body;
    const c = new Request(b, { mode: "no-cors" });
    out.bytesStreamedNoCors = [await c.text(), b.bodyUsed];
  }

  // Exact 48-case inheritance matrix (3 source states x 4 methods x 4 body args).
  const matrix = {};
  for (const state of ["empty", "fresh", "used"]) {
    for (const method of ["GET", "HEAD", "PUT", "POST"]) {
      for (const variant of ["absent", "null", "emptyString", "replacement"]) {
        const req = state === "empty"
          ? new Request(url, { method: "POST" })
          : new Request(url, { method: "POST", body: "abc" });
        if (state === "used") await req.text();
        const init = { method };
        if (variant !== "absent") init.body = variant === "null" ? null : variant === "emptyString" ? "" : "new";
        const key = [state, method, variant].join("/");
        try {
          const res = new Request(req, init);
          matrix[key] = ["ok", await res.text(), req.bodyUsed];
        } catch (e) {
          matrix[key] = [e.name, req.bodyUsed];
        }
      }
    }
  }
  out.matrix = matrix;
  return out;
`)

	require.JSONEq(t, `{
  "inherited": ["A", true],
  "emptyInit": ["A", true],
  "undefBody": ["A", true],
  "replacement": ["TypeError", false],
  "explicitUndefDuplex": ["TypeError", false],
  "explicit": ["A", false],
  "noCors": ["TypeError", false],
  "keepalive": ["TypeError", false],
  "inheritNoCors": ["TypeError", false],
  "inheritNullNoCors": ["TypeError", false],
  "strNoCors": ["new", false],
  "strKeepalive": ["new", false],
  "duplexGetter": [1, "A", false, 1, "TypeError", false],
  "inheritedFlags": ["TypeError", "A", "TypeError", "A"],
  "bytesStreamedNoCors": ["abc", true],
  "matrix": {
    "empty/GET/absent": ["ok", "", false],
    "empty/GET/null": ["ok", "", false],
    "empty/GET/emptyString": ["TypeError", false],
    "empty/GET/replacement": ["TypeError", false],
    "empty/HEAD/absent": ["ok", "", false],
    "empty/HEAD/null": ["ok", "", false],
    "empty/HEAD/emptyString": ["TypeError", false],
    "empty/HEAD/replacement": ["TypeError", false],
    "empty/PUT/absent": ["ok", "", false],
    "empty/PUT/null": ["ok", "", false],
    "empty/PUT/emptyString": ["ok", "", false],
    "empty/PUT/replacement": ["ok", "new", false],
    "empty/POST/absent": ["ok", "", false],
    "empty/POST/null": ["ok", "", false],
    "empty/POST/emptyString": ["ok", "", false],
    "empty/POST/replacement": ["ok", "new", false],
    "fresh/GET/absent": ["TypeError", false],
    "fresh/GET/null": ["TypeError", false],
    "fresh/GET/emptyString": ["TypeError", false],
    "fresh/GET/replacement": ["TypeError", false],
    "fresh/HEAD/absent": ["TypeError", false],
    "fresh/HEAD/null": ["TypeError", false],
    "fresh/HEAD/emptyString": ["TypeError", false],
    "fresh/HEAD/replacement": ["TypeError", false],
    "fresh/PUT/absent": ["ok", "abc", true],
    "fresh/PUT/null": ["ok", "abc", true],
    "fresh/PUT/emptyString": ["ok", "", false],
    "fresh/PUT/replacement": ["ok", "new", false],
    "fresh/POST/absent": ["ok", "abc", true],
    "fresh/POST/null": ["ok", "abc", true],
    "fresh/POST/emptyString": ["ok", "", false],
    "fresh/POST/replacement": ["ok", "new", false],
    "used/GET/absent": ["TypeError", true],
    "used/GET/null": ["TypeError", true],
    "used/GET/emptyString": ["TypeError", true],
    "used/GET/replacement": ["TypeError", true],
    "used/HEAD/absent": ["TypeError", true],
    "used/HEAD/null": ["TypeError", true],
    "used/HEAD/emptyString": ["TypeError", true],
    "used/HEAD/replacement": ["TypeError", true],
    "used/PUT/absent": ["TypeError", true],
    "used/PUT/null": ["TypeError", true],
    "used/PUT/emptyString": ["ok", "", true],
    "used/PUT/replacement": ["ok", "new", true],
    "used/POST/absent": ["TypeError", true],
    "used/POST/null": ["TypeError", true],
    "used/POST/emptyString": ["ok", "", true],
    "used/POST/replacement": ["ok", "new", true]
  }
}`, got)
}
