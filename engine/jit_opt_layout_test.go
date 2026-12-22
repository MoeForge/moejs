//go:build moejs_jit && (amd64 || arm64)

package engine

import (
	"testing"
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/opt"
)

// TestJITOptLayout checks internal/jit/opt's DefaultLayout, and the
// InlineConv offsets the D tier compiled its guards against, with the
// engine's real types. A mismatch is a wrong-memory-read bug in compiled
// regions: it is reported here, field by field, to be fixed in
// DefaultLayout; the engine is not changed to match.
func TestJITOptLayout(t *testing.T) {
	L := opt.DefaultLayout()
	type row struct {
		name      string
		got, want int64
	}
	rows := []row{
		{"ValueSize", int64(L.ValueSize), int64(unsafe.Sizeof(Value{}))},
		{"ValuePtr", int64(L.ValuePtr), int64(unsafe.Offsetof(Value{}.ptr))},
		{"ValueBits", int64(L.ValueBits), int64(unsafe.Offsetof(Value{}.bits))},
		{"BitsUndefined", int64(L.BitsUndefined), int64(bitsUndefined)},
		{"BitsNull", int64(L.BitsNull), int64(bitsNull)},
		{"BitsTrue", int64(L.BitsTrue), int64(bitsTrue)},
		{"BitsFalse", int64(L.BitsFalse), int64(bitsFalse)},
		{"BitsHole", int64(L.BitsHole), int64(bitsHole)},
		{"TagObject", int64(L.TagObject), int64(tagObject)},
		{"TagString", int64(L.TagString), int64(tagString)},
		{"NaNBits", int64(L.NaNBits), int64(canonicalNaN)},

		{"ObjShape", int64(L.ObjShape), int64(unsafe.Offsetof(Object{}.shape))},
		{"ObjSlotsPtr", int64(L.ObjSlotsPtr), int64(unsafe.Offsetof(Object{}.slots))},
		{"ObjSlotsLen", int64(L.ObjSlotsLen), int64(unsafe.Offsetof(Object{}.slots)) + 8},
		{"ObjSlotsCap", int64(L.ObjSlotsCap), int64(unsafe.Offsetof(Object{}.slots)) + 16},
		{"ObjClass", int64(L.ObjClass), int64(unsafe.Offsetof(Object{}.class))},
		{"ObjFlags", int64(L.ObjFlags), int64(unsafe.Offsetof(Object{}.flags))},
		{"ObjBits", int64(L.ObjBits), int64(unsafe.Offsetof(Object{}.bits))},
		{"ObjAux", int64(L.ObjAux), int64(unsafe.Offsetof(Object{}.aux))},
		{"ObjSize", int64(L.ObjSize), int64(unsafe.Sizeof(Object{}))},
		{"ClassObject", int64(L.ClassObject), int64(ClassObject)},
		{"ClassArray", int64(L.ClassArray), int64(ClassArray)},
		{"ClassTypedArray", int64(L.ClassTypedArray), int64(ClassTypedArray)},
		{"ClassFunction", int64(L.ClassFunction), int64(ClassFunction)},
		{"BitInlineElems", int64(L.BitInlineElems), int64(bitInlineElems)},
		{"BitSharedElems", int64(L.BitSharedElems), int64(bitSharedElems)},
		{"FlagFrozen", int64(L.FlagFrozen), int64(flagFrozen)},
		{"FlagShared", int64(L.FlagShared), int64(flagShared)},
		{"FlagHasLazy", int64(L.FlagHasLazy), int64(flagHasLazy)},
		{"FlagExtensible", int64(L.FlagExtensible), int64(flagExtensible)},

		{"ElemPtr", int64(L.ElemPtr), int64(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.p))},
		{"ElemN", int64(L.ElemN), int64(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.n))},
		{"ElemC", int64(L.ElemC), int64(unsafe.Offsetof(inlineObject{}.el) + unsafe.Offsetof(elemStore{}.c))},

		{"TAViewBuf", int64(L.TAViewBuf), int64(unsafe.Offsetof(typedArrayObject{}.ta) + unsafe.Offsetof(typedArray{}.view) + unsafe.Offsetof(dataView{}.buf))},
		{"TAViewData", int64(L.TAViewData), int64(unsafe.Offsetof(typedArrayObject{}.ta) + unsafe.Offsetof(typedArray{}.view) + unsafe.Offsetof(dataView{}.data))},
		{"TAViewOffset", int64(L.TAViewOffset), int64(unsafe.Offsetof(typedArrayObject{}.ta) + unsafe.Offsetof(typedArray{}.view) + unsafe.Offsetof(dataView{}.offset))},
		{"TAViewLength", int64(L.TAViewLength), int64(unsafe.Offsetof(typedArrayObject{}.ta) + unsafe.Offsetof(typedArray{}.view) + unsafe.Offsetof(dataView{}.length))},
		{"TAKind", int64(L.TAKind), int64(unsafe.Offsetof(typedArrayObject{}.ta) + unsafe.Offsetof(typedArray{}.kind))},
		{"ABDataPtr", int64(L.ABDataPtr), int64(unsafe.Offsetof(arrayBuffer{}.data))},
		{"ABDataLen", int64(L.ABDataLen), int64(unsafe.Offsetof(arrayBuffer{}.data)) + 8},
		{"ABDetached", int64(L.ABDetached), int64(unsafe.Offsetof(arrayBuffer{}.detached))},

		{"ShapeProto", int64(L.ShapeProto), int64(unsafe.Offsetof(Shape{}.proto))},
		{"ShapeCount", int64(L.ShapeCount), int64(unsafe.Offsetof(Shape{}.count))},
		{"ICShape", int64(L.ICShape), int64(unsafe.Offsetof(ICEntry{}.Shape))},
		{"ICEpoch", int64(L.ICEpoch), int64(unsafe.Offsetof(ICEntry{}.Epoch))},
		{"ICLoc", int64(L.ICLoc), int64(unsafe.Offsetof(ICEntry{}.loc))},
		{"ICSize", int64(L.ICSize), int64(unsafe.Sizeof(ICEntry{}))},
		{"ICSlotMask", int64(L.ICSlotMask), 1<<24 - 1},
		{"ICDepthShift", int64(L.ICDepthShift), 24},
		{"ICAddDepth", int64(L.ICAddDepth), icAdd},

		{"FuncData", int64(L.FuncData), int64(unsafe.Sizeof(Object{}))},

		// The InlineConv offsets opt compiled its callee guards against
		// (offsets in the function object: FunctionData follows the
		// header), and the limits they compare with.
		{"InlineConv.Realm", 80, int64(jitFDRealm)},
		{"InlineConv.ICBase", 104, int64(jitFDICBase)},
		{"InlineConv.Env", 56, int64(jitFDEnv)},
		{"InlineConv.ICUnbound", 0xFFFFFFFF, int64(icUnbound)},
		{"InlineConv.MaxDepth", 4096, MaxCallDepth},
		{"CallConv.Identity", 48, int64(jitFDCode)},
	}
	for _, r := range rows {
		if r.got != r.want {
			t.Errorf("opt layout: %s is %d (%#x), the engine has %d (%#x)", r.name, r.got, r.got, r.want, r.want)
		}
	}
	// Widths the D tier reads.
	if unsafe.Sizeof(Shape{}.count) != 4 || unsafe.Sizeof(Object{}.class) != 1 || unsafe.Sizeof(FunctionData{}.icBase) != 4 {
		t.Error("opt layout: a field opt reads has another width")
	}
	if unsafe.Sizeof(Realm{}.callDepth) != 4 {
		t.Error("opt layout: Realm.callDepth is not the int32 InlineConv.Depth reads")
	}
}

// TestJITCtxLayout checks the context and record offsets jit_amd64.s,
// jit_arm64.s and jitRun hard-code.
func TestJITCtxLayout(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want int32
	}{
		{"base", jitCtxBase, 16},
		{"frame", jitCtxFrame, 24},
		{"rec", jitCtxRec, 32},
	} {
		if c.got != c.want {
			t.Errorf("jitCtx.%s at %d, jitEnter reads it at %d", c.name, c.got, c.want)
		}
	}
	if jitRecSize != 4*int(unsafe.Sizeof(Value{})) {
		t.Errorf("the frame record is %d bytes, jitRun writes four Values", jitRecSize)
	}
}

// TestJITOptConv checks the context words used by jitOptConv and the D exit
// stub: each lies inside jitCtx with the width native code reads or writes,
// and no two overlap, so a region's store to one cannot clobber another.
func TestJITOptConv(t *testing.T) {
	c := jitOptConv()
	if jitCtxDFuelCut%8 != 0 || unsafe.Sizeof(jitDCtx{}.fuelCut) != 8 {
		t.Errorf("jitCtx.d.fuelCut at %d must be an aligned 64-bit word", jitCtxDFuelCut)
	}
	type word struct {
		name     string
		off, len int32
	}
	words := []word{
		{"Fuel", c.Fuel, 8},
		{"FuelCut", jitCtxDFuelCut, 8},
		{"Scratch", c.Scratch, 8 * int32(c.ScratchWords)},
		{"WBFlag", c.WBFlag, 8},
		{"Pool", c.Pool, 8}, {"PoolIdx", c.PoolIdx, 8}, {"PoolLen", c.PoolLen, 8},
		{"PoolOK", c.PoolOK, 8},
		{"PlainRoot", c.PlainRoot, 8},
		{"Epoch", c.Epoch, 4}, {"ICTable", c.ICTable, 8}, {"ICBase", c.ICBase, 8},
		{"ExitPC", c.ExitPC, 8}, {"ExitStub", c.ExitStub, 8},
		{"Global", c.Global, 8}, {"Realm", c.Realm, 8}, {"Env", c.Env, 8},
		{"Call.ReturnPC", c.Call.ReturnPC, 8}, {"Call.CallWord", c.Call.CallWord, 8},
		{"Call.Inline.Depth", c.Call.Inline.Depth, 8},
	}
	size := int32(unsafe.Sizeof(jitCtx{}))
	for i, a := range words {
		if a.off < 0 || a.off%4 != 0 || a.off+a.len > size {
			t.Errorf("Conv.%s at %d (%d bytes) is not inside the %d-byte context", a.name, a.off, a.len, size)
		}
		for _, b := range words[:i] {
			if a.off < b.off+b.len && b.off < a.off+a.len {
				t.Errorf("Conv.%s [%d,%d) overlaps Conv.%s [%d,%d)", a.name, a.off, a.off+a.len, b.name, b.off, b.off+b.len)
			}
		}
	}
	if c.ScratchWords != jitDScratch || unsafe.Sizeof(jitCtx{}.d.dscr) != 8*jitDScratch {
		t.Errorf("Conv.ScratchWords %d, the context has %d", c.ScratchWords, unsafe.Sizeof(jitCtx{}.d.dscr)/8)
	}
	// The region prologue stores the region's index into the record's pc
	// word (a 32-bit store) for the exit stub, which reads it back.
	if jitRecDepth-jitRecPC != 4 {
		t.Errorf("the record's pc word is %d bytes, the region prologue stores 4", jitRecDepth-jitRecPC)
	}
	// The IC guards' polyIC probe (Conv.Poly): a polyIC's ways are site
	// entries (Layout.ICSize each), the slots' fields uint32, the hit
	// count a uint32 and the flag a byte.
	P, L := c.Poly, opt.DefaultLayout()
	if !P.Supported || int32(unsafe.Sizeof(ICEntry{})) != L.ICSize ||
		unsafe.Sizeof(polyIC{}.w) != uintptr(P.Ways*L.ICSize) || P.W+P.Ways*L.ICSize > P.ICSize ||
		unsafe.Sizeof(polySlot{}.site) != 4 || unsafe.Sizeof(polySlot{}.way) != 4 ||
		unsafe.Sizeof(polyIC{}.hits) != 4 || unsafe.Sizeof(polyIC{}.mega) != 1 {
		t.Errorf("Conv.Poly %+v does not match polyIC (%d bytes), polySlot, ICEntry (%d bytes)", P, unsafe.Sizeof(polyIC{}), unsafe.Sizeof(ICEntry{}))
	}
}
