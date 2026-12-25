package webapi_test

import (
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/eventloop"
	"github.com/MoeForge/moejs/webapi"
	"github.com/stretchr/testify/require"
)

func runByteStreamTransferScript(t *testing.T, source string) string {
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

func TestByteStreamTransferOwnership(t *testing.T) {
	got := runByteStreamTransferScript(t, `(async () => {
  const out = {};
  for (const kind of ["bytes", "default"]) {
    const chunk = new Uint8Array([65, 66]);
    const stream = new ReadableStream({
      type: kind === "bytes" ? "bytes" : undefined,
      start(c) {
        c.enqueue(chunk);
        chunk[0] = 88;
        c.close();
      }
    });
    const first = await stream.getReader().read();
    out[kind] = [chunk.byteLength, first.value === chunk, new TextDecoder().decode(first.value)];
  }
  const raw = new Uint8Array([9, 65, 66, 9]);
  const view = raw.subarray(1, 3);
  const offsetStream = new ReadableStream({
    type: "bytes",
    start(c) { c.enqueue(view); view[0] = 88; c.close(); }
  });
  const offRes = await offsetStream.getReader().read();
  out.offset = [view.byteLength, raw.byteLength, offRes.value.byteOffset, offRes.value.byteLength, new TextDecoder().decode(offRes.value)];

  const dvBuf = new ArrayBuffer(4);
  const dv = new DataView(dvBuf, 1, 2);
  dv.setUint8(0, 65); dv.setUint8(1, 66);
  const dvStream = new ReadableStream({ type: "bytes", start(c) { c.enqueue(dv); c.close(); } });
  const dvRes = await dvStream.getReader().read();
  out.dataview = [dvBuf.byteLength, dvBuf.detached, dvRes.value.byteOffset, dvRes.value.byteLength, new TextDecoder().decode(dvRes.value)];

  let ctrl;
  const pendingStream = new ReadableStream({ type: "bytes", start(c) { ctrl = c; } });
  const pr = pendingStream.getReader().read();
  const c3 = new Uint8Array([65, 66]);
  ctrl.enqueue(c3);
  c3[0] = 88;
  ctrl.close();
  const pRes = await pr;
  out.pending = [c3.byteLength, new TextDecoder().decode(pRes.value)];

  new ReadableStream({
    type: "bytes",
    start(c) {
      try { c.enqueue(new Uint8Array(0)); out.zero = "ok"; }
      catch (e) { out.zero = e.name; }
      c.close();
    }
  });
  return JSON.stringify(out);
})().then(done, e => done("ERROR: " + e))`)

	require.Equal(t,
		`{"bytes":[0,false,"AB"],"default":[2,true,"XB"],"offset":[0,0,1,2,"AB"],"dataview":[0,true,1,2,"AB"],"pending":[0,"AB"],"zero":"TypeError"}`,
		got,
	)
}

func TestByteStreamTransferResizable(t *testing.T) {
	got := runByteStreamTransferScript(t, `(async () => {
  const results = [];
  for (const kind of ["u16", "offset", "dataview"]) {
    const ab = new ArrayBuffer(6, { maxByteLength: 16 });
    new Uint8Array(ab).set([1, 2, 3, 4, 5, 6]);
    const view = kind === "dataview" ? new DataView(ab, 2)
                                     : new Uint16Array(ab, kind === "offset" ? 2 : 0);
    ab.resize(5);
    const size = view.byteLength;
    const stream = new ReadableStream({
      type: "bytes",
      start(c) { c.enqueue(view); c.close(); }
    });
    const { value } = await stream.getReader().read();
    const buf = value.buffer;
    results.push([size, ab.detached, value instanceof Uint8Array, value.byteOffset,
                  value.byteLength, Array.from(value), buf.byteLength, buf.maxByteLength]);
    buf.resize(8);
    if (value.byteLength !== size) throw new Error("chunk must have fixed length");
  }
  return JSON.stringify(results);
})().then(done, e => done("ERROR: " + e))`)

	require.Equal(t, `[[4,true,true,0,4,[1,2,3,4],5,16],[2,true,true,2,2,[3,4],5,16],[3,true,true,2,3,[3,4,5],5,16]]`, got)
}

func TestByteStreamTransferRejectsInvalidViews(t *testing.T) {
	got := runByteStreamTransferScript(t, `(async () => {
  let ctrl;
  const stream = new ReadableStream({ type: "bytes", start(c) { ctrl = c; } });
  const pending = stream.getReader().read();
  function reject(name, view) {
    const buf = view.buffer;
    const size = buf.byteLength;
    const detached = buf.detached;
    try { ctrl.enqueue(view); }
    catch (e) {
      if (!(e instanceof TypeError)) throw e;
      if (buf.detached !== detached || buf.byteLength !== size)
        throw new Error(name + " changed the source buffer");
      return;
    }
    throw new Error(name + " should throw TypeError");
  }
  const ab = new ArrayBuffer(6, { maxByteLength: 16 });
  const tracking = new Uint16Array(ab);
  const fixed = new Uint16Array(ab, 0, 3);
  const dv = new DataView(ab, 2);
  new Uint8Array(ab)[0] = 42;
  ab.resize(1);
  if (tracking.byteLength !== 0) throw new Error("expected zero whole elements");
  reject("no whole elements", tracking);
  reject("out-of-bounds TypedArray", fixed);
  reject("out-of-bounds DataView", dv);
  reject("empty TypedArray", new Uint8Array(ab, 0, 0));
  reject("empty DataView", new DataView(ab, 1));
  const shared = new SharedArrayBuffer(4);
  reject("shared TypedArray", new Uint8Array(shared));
  reject("shared DataView", new DataView(shared));
  const other = new ArrayBuffer(4);
  const bytes = new Uint8Array(other);
  const data = new DataView(other);
  other.transfer();
  reject("detached TypedArray", bytes);
  reject("detached DataView", data);

  // A failed enqueue must leave the pending read available for the next chunk.
  ctrl.enqueue(new Uint8Array(ab));
  ctrl.close();
  reject("closed controller", new Uint8Array(1));
  const { value, done } = await pending;
  return JSON.stringify([ab.detached, done, Array.from(value)]);
})().then(done, e => done("ERROR: " + e))`)

	require.Equal(t, `[true,false,[42]]`, got)
}

// BenchmarkByteStreamEnqueueRead64 includes a fresh producer view per
// chunk because enqueue transfers its buffer to the reader.
func BenchmarkByteStreamEnqueueRead64(b *testing.B) {
	benchJS(b, nil, `
async function bench(n) {
  let c;
  const stream = new ReadableStream({ type: "bytes", start(ctrl) { c = ctrl; } });
  const reader = stream.getReader();
  for (let i = 0; i < n; i++) {
    c.enqueue(new Uint8Array(64));
    await reader.read();
  }
  c.close();
}`)
}
