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

func TestByteStreamTransferOwnership(t *testing.T) {
	got := runWebAPIScript(t, `(async () => {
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
