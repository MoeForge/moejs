package tests

import (
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTimeZoneOption checks that Options.TimeZone is the local zone of Date,
// with shared and mutable intrinsics: the local getters and toString use it,
// Dates export as time.Time in it, and a Date made from a time.Time keeps
// its instant. The clock is frozen through the realm's SetNow; nil restores
// time.Now. Without the option the zone is time.Local.
func TestTimeZoneOption(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	mod, err := moejs.Compile("date.js", `
export function now() { return Date.now(); }
export function show() { const d = new Date(); return [String(d), d.getHours(), d.getTimezoneOffset()]; }
export function local() { return new Date(2024, 0, 2, 3, 4, 5); }
export function iso(d) { return d.toISOString(); }
`)
	require.NoError(t, err)
	frozen := time.Date(2024, 7, 4, 12, 0, 0, 0, time.UTC)
	for _, mutable := range []bool{false, true} {
		rt := moejs.NewRuntime(moejs.Options{MutableIntrinsics: mutable, TimeZone: ny})
		require.NoError(t, rt.Load(mod))
		rt.Realm().SetNow(func() time.Time { return frozen })
		call := func(export string, args ...moejs.Value) any {
			t.Helper()
			v, err := rt.Call(mustHook(t, mod, export), args...)
			require.NoError(t, err)
			out, err := rt.ToGo(v)
			require.NoError(t, err)
			return out
		}
		assert.Equal(t, frozen.UnixMilli(), call("now"))
		assert.Equal(t, []any{"Thu Jul 04 2024 08:00:00 GMT-0400 (EDT)", int64(8), int64(240)}, call("show"))
		d, ok := call("local").(time.Time)
		require.True(t, ok)
		assert.Same(t, ny, d.Location())
		assert.Equal(t, time.Date(2024, 1, 2, 3, 4, 5, 0, ny), d)
		date := engine.ObjectValue(rt.Realm().NewDate(time.Date(2024, 1, 2, 3, 4, 5, 6_999_999, time.UTC)))
		assert.Equal(t, "2024-01-02T03:04:05.006Z", call("iso", date))
		rt.Realm().SetNow(nil)
		assert.InDelta(t, float64(time.Now().UnixMilli()), float64(call("now").(int64)), 60_000)
	}
	rt := moejs.NewRuntime(moejs.Options{})
	require.NoError(t, rt.Load(mod))
	v, err := rt.Call(mustHook(t, mod, "local"))
	require.NoError(t, err)
	d, err := rt.ToGo(v)
	require.NoError(t, err)
	assert.Same(t, time.Local, d.(time.Time).Location())
}

// TestClockOption checks that Options.Clock is the clock of the engine's
// current-time reads, with shared and mutable intrinsics: Date.now(), new
// Date(), Date() as a function, and Intl.DateTimeFormat's format and
// formatToParts when their argument is undefined. The clock is read on each
// call, so a host can advance it, and each runtime keeps its own clock. nil
// means time.Now.
func TestClockOption(t *testing.T) {
	mod, err := moejs.Compile("clock.js", `
const fmt = new Intl.DateTimeFormat("en-US", {
	hour: "numeric", minute: "numeric", second: "numeric", hour12: false, timeZone: "UTC",
});
export function read() {
	const parts = fmt.formatToParts()
		.filter((p) => p.type === "hour" || p.type === "minute" || p.type === "second")
		.map((p) => p.value);
	return [Date.now(), new Date().getTime(), Date(), fmt.format(), parts];
}
`)
	require.NoError(t, err)
	fixed := time.Unix(1700000000, 0).UTC()
	for _, mutable := range []bool{false, true} {
		now := fixed
		rt := moejs.NewRuntime(moejs.Options{MutableIntrinsics: mutable, TimeZone: time.UTC, Clock: func() time.Time { return now }})
		require.NoError(t, rt.Load(mod))
		read := func() []any {
			t.Helper()
			v, err := rt.Call(mustHook(t, mod, "read"))
			require.NoError(t, err)
			out, err := rt.ToGo(v)
			require.NoError(t, err)
			return out.([]any)
		}
		assert.Equal(t, []any{
			fixed.UnixMilli(), fixed.UnixMilli(),
			"Tue Nov 14 2023 22:13:20 GMT+0000 (UTC)",
			"22:13:20", []any{"22", "13", "20"},
		}, read())
		now = fixed.Add(90 * time.Second)
		got := read()
		assert.Equal(t, fixed.UnixMilli()+90_000, got[0])
		assert.Equal(t, "Tue Nov 14 2023 22:14:50 GMT+0000 (UTC)", got[2])
		assert.Equal(t, "22:14:50", got[3])
		assert.Equal(t, []any{"22", "14", "50"}, got[4])
	}

	// The Date intrinsic is shared, the clock is not.
	rt := moejs.NewRuntime(moejs.Options{Clock: func() time.Time { return fixed.Add(time.Hour) }})
	require.NoError(t, rt.Load(mod))
	v, err := rt.Call(mustHook(t, mod, "read"))
	require.NoError(t, err)
	out, err := rt.ToGo(v)
	require.NoError(t, err)
	got := out.([]any)
	assert.Equal(t, fixed.UnixMilli()+3_600_000, got[0])
	assert.Equal(t, fixed.UnixMilli()+3_600_000, got[1])
	assert.Equal(t, "23:13:20", got[3])
	assert.Equal(t, []any{"23", "13", "20"}, got[4])

	// nil is the live clock.
	rt = moejs.NewRuntime(moejs.Options{})
	require.NoError(t, rt.Load(mod))
	v, err = rt.Call(mustHook(t, mod, "read"))
	require.NoError(t, err)
	out, err = rt.ToGo(v)
	require.NoError(t, err)
	assert.InDelta(t, float64(time.Now().UnixMilli()), float64(out.([]any)[0].(int64)), 60_000)
}
