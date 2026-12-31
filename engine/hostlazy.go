package engine

import (
	"bytes"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/MoeForge/moego/json"
)

// Lazy host conversion. FromGo turns a non-empty JSON-shaped Go map
// or slice into a placeholder node that holds the Go value and nothing else;
// the node materializes on the first operation that needs its own
// properties, converting exactly one level: its direct children become
// placeholders in turn (or leaves: strings, numbers, functions, ...). A hook
// therefore pays for the parts of its argument it reads.
//
// Every JavaScript-observable operation behaves as it did under the eager
// conversion: materialization produces the object eager conversion built
// (named keys sorted and laid out by the shared host shape, canonical array
// indices stored as elements, the same attributes), and each Go container
// reached along a property path becomes one JavaScript object, materialized
// at most once. What changes is when the Go value is read: at the first
// touch of each node, not at the call.
//
// A placeholder is in dictionary mode with no dictionary and has its realm's
// host sentinel as shape, so every inline cache misses and every shape-mode
// fast path skips it; flagHasLazy routes the slow paths to resolveHost, which
// materializes the node. A sentinel holds the placeholder's prototype, so a
// realm has two: an object's, the first field of the realm's hostHeap, and
// an array's, allocated with the first slice placeholder, which points to
// the heap. That is how a placeholder finds its realm (hostlazy_unsafe.go).
// A node of a map is an ordinary Object whose internal holds the Go map (a
// pointer, so boxing it allocates nothing). A node of a slice is an ordinary
// array; it keeps the address of the boxed Go slice header as the data
// pointer of its empty slots (hostlazy_unsafe.go) and the slice's type in
// the header's bits (hostSliceKind), so it is no larger than an eager array. A placeholder's slots
// are unused (it is in dictionary mode), and a materialized array has no named
// properties until JavaScript adds one, which replaces the slots: from then
// on the node counts as modified. Map nodes keep their Go value for the
// node's lifetime; Internal hides it.
//
// Export (ToGo) of a node JavaScript did not modify returns the original Go
// value, so a map or slice JavaScript only passed through comes back as
// itself. Tracked host nodes carry flagHostNode: write paths (interpreter, JIT,
// polymorphic SetProp, Object.Push, fill, createDataProp, DefineOwnProperty,
// Delete, and array length mutation) guard on flagHostNode and call
// markHostDirty() on every successful write (including rewriting the same JS
// Number), while hostUnchanged also verifies exact child identity, nil-slice
// provenance, and verbatim RawMessage bytes. Anything else exports a snapshot
// of the node's current JavaScript state, whose unmodified child nodes still
// export their Go values. An empty map/slice is no node (hostRoot, mapChild,
// sliceChild make it an ordinary object or array), whereas nested
// json.RawMessage objects/arrays (including empty `{}` / `[]`) carry rawState
// so later mutations mark them dirty. A []byte or function child is a new
// object at each materialization, which hostUnchanged cannot match: its parent
// exports a snapshot once materialized.

// hostSentinelKey is the key of every realm's host sentinel shape; like
// rootKey it is a reserved bit pattern no property key can have.
var hostSentinelKey = PropertyKey{Value{bits: reservedPrefix | 5}}

// hostHeap is a realm's lazy-conversion state (Realm.fromGo), allocated by
// the first container conversion.
//
// Storage: roots, nodes and values are carved from chunks, one per kind. A
// chunk is sized from the usage of earlier periods. A period ends at
// Realm.ReleaseCallData, which a host that pools realms calls where a
// request ends, or else at the first top-level FromGo of a container (one
// made outside any JavaScript call) after the period materialized something.
// In a hook runtime it is therefore one request, or one call without
// ReleaseCallData: all the arguments plus everything the calls materialize,
// including containers host functions return. A hook that reads the same
// parts of a same-shaped argument on every call therefore costs one chunk of
// each kind per call, as the eager conversion's slabs did. Ending a period
// drops the realm's references to its chunks: they live on only through the
// nodes that point into them, so a string the module stores keeps every
// string converted in its period (up to 512), and an object it stores keeps
// its chunk and, through the root placeholder in it, the whole argument.
// Until then the realm retains the period's chunks, at most one of each
// kind, and through their placeholders the Go values of the arguments, as
// the interpreter's register stack retains the last call's arguments until
// ReleaseCallData clears it. Without a prediction (a realm's first
// conversions) a root is allocated on its own rather than opening a chunk
// for one object.
type hostHeap struct {
	// sentinel, the shape of an object's placeholder, must stay the first
	// field: hostHeapOf maps a placeholder's shape back to its heap.
	// arraySentinel is the shape of an array's (arrayShape).
	sentinel      Shape
	arraySentinel *hostArraySentinel
	r             *Realm

	maps    []Object
	arrays  []arrayObject
	values  []Value
	strings []String

	used hostCounts // handed out in the current period
	hint hostCounts // chunk sizing: the recent periods' usage

	// strs holds the strings converted since the current strings chunk
	// began, indexed by a hash of their content (strSlot): a hook argument
	// often holds one Go string in several places (new-api copies the model
	// into upstreamModel), and sharing an immutable String is unobservable.
	strs [hostStrSlots]*String

	// shapes predicts the host shape of the next map from its size: the
	// entries of the last two key sets of each size (modulo hostShapeSlots)
	// laid out, most recent first. A map of the size that holds every key
	// of one is laid out by looking its keys up in the entry's order, which
	// skips collecting, sorting and hashing its entries: the maps of a hook
	// argument's list mostly share one key set.
	shapes [hostShapeSlots][2]*hostShapeEntry
	// shapeKeys counts the keys of the entries in Realm.hostShapes
	// (hostShapeKeysMax).
	shapeKeys int32
	// touched is set by a materialization: the next top-level root starts
	// a new period.
	touched bool

	// Pair scratch for materializing maps, kept between calls (cleared of
	// host data) so steady-state materialization allocates none.
	anyPairs  []hostPair[any]
	strPairs  []hostPair[string]
	listPairs []hostPair[[]string]
}

// hostArraySentinel is the sentinel of a realm's array placeholders, apart
// from its heap so that a realm converting no slice does not hold it.
type hostArraySentinel struct {
	shape Shape // first: hostHeapOf
	h     *hostHeap
}

// hostCounts tallies chunk storage by kind.
type hostCounts struct {
	maps, arrays, values, strings int
}

// The Go slice types a host array node converts (hostSliceKind); a
// json.RawMessage is the text of an array (hostraw.go). hostSliceNil marks
// an ordinary (non-placeholder) empty array materialized from a nil Go slice
// so hostUnchanged distinguishes it from an explicit JS `[]` assignment.
const (
	hostSliceAny uint8 = 1 + iota
	hostSliceString
	hostSliceMaps
	hostSliceRaw
	hostSliceNil
	hostSliceTopRaw
)

// hostMapSnap wraps a materialized map[string]any that holds at least one
// non-placeholder json.RawMessage entry (primitive, empty container, or nil),
// recording the immutable text copied at materialization time so buffer reuse
// is detected by exact byte equality instead of float64 comparison.
type hostMapSnap struct {
	src any
	raw map[string]string
}

// hostSliceSnap records immutable json.RawMessage byte copies captured when a
// []any host slice materialized.
type hostSliceSnap struct {
	raw map[uint32]string
}

// Chunk sizing: a chunk holds exactly what the recent periods predict the
// rest of the period needs. Past the prediction (or without one) a chunk
// holds what the period has already used beyond it, at least a small
// per-kind minimum, so the overflow doubles from a few items: hooks that
// rotate through one runtime (a plugin's decodeRequest, then its
// buildSubmitRequest) mispredict by a few nodes, and a large first chunk
// wasted more than the extra allocation of a later one costs. Chunks are
// capped per kind (12 to 32 KiB) unless a single request is larger.
const (
	minChunkMaps     = 4  // 192 B
	minChunkArrays   = 4  // 256 B
	minChunkValues   = 16 // 256 B
	minChunkStrings  = 6  // 288 B
	maxChunkMaps     = 256
	maxChunkArrays   = 256
	maxChunkValues   = 2048
	maxChunkStrings  = 512
	maxHostHintDecay = 2 // an idle period halves the hint
	hostStrBits      = 4
	hostStrSlots     = 1 << hostStrBits
	hostShapeSlots   = 8
)

// hostHeap returns the realm's heap, allocating it on first use.
func (r *Realm) hostHeap() *hostHeap {
	h := r.fromGo.heap
	if h == nil {
		h = &hostHeap{r: r}
		h.sentinel = Shape{proto: r.ObjectPrototype, key: hostSentinelKey, isDict: true}
		r.fromGo.heap = h
	}
	return h
}

// seal ends the period: its usage becomes the chunk hint (decaying rather
// than dropping when usage shrinks) and the realm lets go of its chunks.
// ReleaseCallData seals a period that materialized nothing too, whose root
// placeholders hold their Go values; its roots then are its usage.
func (h *hostHeap) seal() {
	if h.used != (hostCounts{}) {
		h.hint = hostCounts{
			maps:    max(h.used.maps, h.hint.maps/maxHostHintDecay),
			arrays:  max(h.used.arrays, h.hint.arrays/maxHostHintDecay),
			values:  max(h.used.values, h.hint.values/maxHostHintDecay),
			strings: max(h.used.strings, h.hint.strings/maxHostHintDecay),
		}
		h.used = hostCounts{}
	}
	h.maps, h.arrays, h.values, h.strings = nil, nil, nil, nil
	h.strs = [hostStrSlots]*String{}
	h.touched = false
}

// chunkCap sizes a new chunk that must hold need items.
func chunkCap(need, hint, used, least, limit int) int {
	c := hint - used
	if c <= 0 {
		c = max(-c, least)
	}
	return max(min(c, limit), need)
}

func (h *hostHeap) object() *Object {
	if len(h.maps) == cap(h.maps) {
		h.maps = make([]Object, 0, chunkCap(1, h.hint.maps, h.used.maps, minChunkMaps, maxChunkMaps))
	}
	n := len(h.maps)
	h.maps = h.maps[:n+1]
	h.used.maps++
	return &h.maps[n]
}

// rootObject returns storage for the root of a map: from the chunk when it
// has room or the hint predicts more maps this period, else on its own.
func (h *hostHeap) rootObject() *Object {
	if len(h.maps) == cap(h.maps) && h.hint.maps <= h.used.maps {
		h.used.maps++
		return new(Object)
	}
	return h.object()
}

// rootArray is rootObject for the root of a slice.
func (h *hostHeap) rootArray() *arrayObject {
	if len(h.arrays) == cap(h.arrays) && h.hint.arrays <= h.used.arrays {
		h.used.arrays++
		return new(arrayObject)
	}
	return h.array()
}

func (h *hostHeap) array() *arrayObject {
	if len(h.arrays) == cap(h.arrays) {
		h.arrays = make([]arrayObject, 0, chunkCap(1, h.hint.arrays, h.used.arrays, minChunkArrays, maxChunkArrays))
	}
	n := len(h.arrays)
	h.arrays = h.arrays[:n+1]
	h.used.arrays++
	return &h.arrays[n]
}

// valueSlice returns n zero values whose capacity ends at n, so an append
// by the object that owns them reallocates instead of overwriting a neighbour.
func (h *hostHeap) valueSlice(n int) []Value {
	start := len(h.values)
	if start+n > cap(h.values) {
		h.values = make([]Value, 0, chunkCap(n, h.hint.values, h.used.values, minChunkValues, maxChunkValues))
		start = 0
	}
	h.values = h.values[:start+n]
	h.used.values += n
	return h.values[start : start+n : start+n]
}

// strSlot is the strs index of the non-empty g, a Fibonacci hash of its
// length and its first, middle and last bytes. It depends on the content
// alone, never on where the linker or the heap put g, so which strings
// evict each other, and with that the chunk usage, is the same in every
// build and process; a hit is still the same Go string (sameGoString).
func strSlot(g string) int {
	n := len(g)
	k := uint64(n) ^ uint64(g[0])<<8 ^ uint64(g[n>>1])<<16 ^ uint64(g[n-1])<<24
	return int(k * 0x9E3779B97F4A7C15 >> (64 - hostStrBits))
}

// str is FromHostString with a short ASCII String's header carved from a
// chunk; a Go string already converted this period yields the same String.
// Any other is a lazy string, charged as decoded (accountLazy), as its
// conversion was.
func (h *hostHeap) str(g string) *String {
	if len(g) == 0 {
		return emptyString
	}
	slot := strSlot(g)
	if s := h.strs[slot]; s != nil && sameGoString(s.s, g) {
		return s
	}
	var s *String
	if len(g) < jsonPlainMin && isASCII(g) {
		if len(h.strings) == cap(h.strings) {
			h.strings = make([]String, 0, chunkCap(1, h.hint.strings, h.used.strings, minChunkStrings, maxChunkStrings))
			h.strs = [hostStrSlots]*String{} // keep no old chunk alive
		}
		n := len(h.strings)
		h.strings = h.strings[:n+1]
		h.used.strings++
		s = &h.strings[n]
		*s = String{s: g, n: int32(len(g)), kind: strASCII, flags: strHost}
	} else {
		s = newHostLazyString(g)
		// A substring shares none of it, as one of a carved string
		// (shareRoot): the host owns the text.
		s.flags |= strHost
		h.r.accountLazy(s)
	}
	h.strs[slot] = s
	return s
}

// --- placeholders -----------------------------------------------------------------

// arrayShape returns the sentinel of the heap's array placeholders,
// allocating it with the first.
func (h *hostHeap) arrayShape() *Shape {
	if h.arraySentinel == nil {
		h.arraySentinel = &hostArraySentinel{Shape{proto: h.r.ArrayPrototype, key: hostSentinelKey, isDict: true, slot: 1}, h}
	}
	return &h.arraySentinel.shape
}

// mapNode makes o (zeroed) a placeholder for the non-empty map src.
func (h *hostHeap) mapNode(o *Object, k payloadKind, src any) *Object {
	o.shape = &h.sentinel
	o.class = ClassObject
	o.flags = flagExtensible | flagDict | flagHasLazy | flagHostNode
	o.setPayloadKind(k, src)
	return o
}

// sliceNode makes a (zeroed) a placeholder for the non-empty slice src of
// length n and type kind.
func (h *hostHeap) sliceNode(a *arrayObject, src any, kind uint8, n int) *Object {
	o := a.initInline()
	o.shape = h.arrayShape()
	o.class = ClassArray
	o.flags = flagExtensible | flagDict | flagHasLazy | flagHostNode
	o.setArrayLen(uint32(n))
	o.setHostSliceKind(kind)
	o.slots = boxedSliceOf(src).slots()
	return o
}

// hostRoot converts a FromGo argument that is a native container: a placeholder
// for a non-empty one, an ordinary empty object or array otherwise, null for
// a nil map. It reports false for any other value.
func (r *Realm) hostRoot(v any) (Value, bool) {
	n, slice, kind := 0, uint8(0), kindHostMap
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return Null(), true
		}
		n = len(x)
	case []any:
		n, slice = len(x), hostSliceAny
	case map[string]string:
		if x == nil {
			return Null(), true
		}
		n, kind = len(x), kindHostStrings
	case []string:
		n, slice = len(x), hostSliceString
	case map[string][]string:
		if x == nil {
			return Null(), true
		}
		n, kind = len(x), kindHostLists
	case []map[string]any:
		n, slice = len(x), hostSliceMaps
	default:
		return Value{}, false
	}
	if n == 0 {
		if slice != 0 {
			return ObjectValue(r.NewArrayFromSlice(nil)), true
		}
		return ObjectValue(r.NewObject()), true
	}
	h := r.hostHeap()
	if h.touched && r.callDepth == 0 {
		h.seal()
	}
	used := h.used
	var root *Object
	if slice != 0 {
		root = h.sliceNode(h.rootArray(), v, slice, n)
	} else {
		root = h.mapNode(h.rootObject(), kind, v)
	}
	h.chargeSince(used)
	return ObjectValue(root), true
}

// child converts a value found inside a materializing container.
func (h *hostHeap) child(v any) (Value, error) {
	switch x := v.(type) {
	case string:
		return StringValue(h.str(x)), nil
	case map[string]any:
		return h.mapChild(x), nil
	case []any:
		return h.sliceChild(v, hostSliceAny, len(x), x == nil), nil
	case float64:
		return NumberValue(x), nil
	case bool:
		return Bool(x), nil
	case nil:
		return Null(), nil
	case map[string]string:
		if x == nil {
			return Null(), nil
		}
		if len(x) == 0 {
			return h.emptyObject(), nil
		}
		return ObjectValue(h.mapNode(h.object(), kindHostStrings, v)), nil
	case map[string][]string:
		if x == nil {
			return Null(), nil
		}
		if len(x) == 0 {
			return h.emptyObject(), nil
		}
		return ObjectValue(h.mapNode(h.object(), kindHostLists, v)), nil
	case []string:
		return h.sliceChild(v, hostSliceString, len(x), x == nil), nil
	case []map[string]any:
		return h.sliceChild(v, hostSliceMaps, len(x), x == nil), nil
	}
	return h.r.fromGoOther(v, h)
}

// mapChild converts a map[string]any child; boxing the map (a pointer) into
// the placeholder's internal allocates nothing.
func (h *hostHeap) mapChild(m map[string]any) Value {
	if m == nil {
		return Null()
	}
	if len(m) == 0 {
		return h.emptyObject()
	}
	return ObjectValue(h.mapNode(h.object(), kindHostMap, m))
}

// sliceChild converts a slice child already boxed in v.
func (h *hostHeap) sliceChild(v any, kind uint8, n int, isNil bool) Value {
	a := h.array()
	if n == 0 {
		o := h.r.initArray(a, nil, 0)
		if isNil {
			o.setHostSliceKind(hostSliceNil)
		}
		return ObjectValue(o)
	}
	return ObjectValue(h.sliceNode(a, v, kind, n))
}

func (h *hostHeap) emptyObject() Value {
	return ObjectValue(initObject(h.object(), ClassObject, h.r.plainRoot))
}

// stringArray converts a []string value of a map[string][]string eagerly:
// boxing the slice for a placeholder would cost an allocation per entry.
// A nil slice keeps hostSliceNil so hostStringsMatch distinguishes it from
// an explicit [] or mutated array.
func (h *hostHeap) stringArray(list []string) Value {
	items := h.valueSlice(len(list))
	for i, s := range list {
		items[i] = StringValue(h.str(s))
	}
	o := h.r.initArray(h.array(), items, uint32(len(items)))
	if list == nil {
		o.setHostSliceKind(hostSliceNil)
	}
	return ObjectValue(o)
}

// cellOf is the property a converted child becomes: a data property, or,
// when the child could not be converted (a Go type FromGo rejects), an
// accessor whose getter throws the conversion error. Eager conversion failed
// the whole FromGo instead; lazily the error surfaces where the value is read.
func (h *hostHeap) cellOf(v Value, err error) propCell {
	if err == nil {
		return propCell{value: v, attrs: attrDefault}
	}
	get := h.r.NewNativeFunction(AtomEmpty, 0, func(r *Realm, _ Value, _ []Value) (Value, error) {
		switch err.(type) {
		case *Exception, *InterruptedError:
			return Undefined(), err
		}
		return Undefined(), r.TypeError("%s", err.Error())
	})
	return propCell{value: accessorValue(&Accessor{Get: get}), attrs: attrEnumerable | attrConfigurable | attrAccessor}
}

// --- materialization ----------------------------------------------------------------

// materializeHost materializes o if it is a host placeholder and reports
// whether it was one.
func (o *Object) materializeHost() bool {
	if o.flags&flagHasLazy == 0 || o.shape.key != hostSentinelKey {
		return false
	}
	hostHeapOf(o.shape).materialize(o)
	return true
}

// resolveHost prepares a host placeholder for a lookup of key. It reports
// false, leaving o unmaterialized, when key cannot be one of its properties
// (a symbol, or a non-index string on an array: Go containers have neither);
// otherwise o is materialized (or was not a placeholder) and the caller looks
// key up as usual.
func (o *Object) resolveHost(key PropertyKey) bool {
	if o.shape.key != hostSentinelKey {
		return true
	}
	if key.IsSymbol() || (o.class == ClassArray && !key.IsIndex()) {
		return false
	}
	hostHeapOf(o.shape).materialize(o)
	return true
}

// HostValue returns the Go map or slice o was converted from by FromGo when
// JavaScript has not modified o (see the file comment), and for an unread
// json.RawMessage a new RawMessage with its text; ok is false for every
// other object (including expanded nested RawMessage nodes, whose rawState
// lets their parent container verify identity).
func (o *Object) HostValue() (v any, ok bool) {
	if o.flags&flagHostNode == 0 || o.pkind == kindRawState || o.pkind == kindRawChild {
		return nil, false
	}
	// A placeholder is unchanged: no call of hostUnchanged for it.
	if o.shape.key != hostSentinelKey && !o.hostUnchanged(0) {
		return nil, false
	}
	src := o.hostSrc()
	if t, ok := src.(rawText); ok {
		return json.RawMessage(t), true // a copy, which the host may keep and change
	}
	return src, true
}

// hostSrc is the Go value of the host node o; nil for an array node whose
// slots JavaScript replaced by adding a named property, or for an expanded
// RawMessage state node.
func (o *Object) hostSrc() any {
	if o.class == ClassArray {
		b, ok := boxedSliceIn(o.slots)
		if !ok {
			return nil
		}
		return b.slice(o.hostSliceKind())
	}
	switch o.pkind {
	case kindHostMapSnap:
		return (*hostMapSnap)(o.extPayload()).src
	case kindRawState, kindRawChild:
		return nil
	}
	return o.payload()
}

// hostMapAndSnap returns the underlying Go map and any captured RawMessage
// byte snapshot map for o.
func (o *Object) hostMapAndSnap() (any, map[string]string) {
	if o.pkind == kindHostMapSnap {
		s := (*hostMapSnap)(o.extPayload())
		return s.src, s.raw
	}
	return o.payload(), nil
}

// materialize converts one level of the placeholder o in place.
func (h *hostHeap) materialize(o *Object) {
	used := h.used
	o.flags &^= flagDict | flagHasLazy | flagHostNode
	h.touched = true
	keepHost := true
	if o.class == ClassArray {
		keepHost = h.materializeArray(o)
	} else {
		switch m := o.payload().(type) {
		case map[string]any:
			rawSnap := materializeMap(h, o, m, &h.anyPairs, hostConvAny{})
			if len(rawSnap) > 0 {
				o.setPayloadKind(kindHostMapSnap, &hostMapSnap{src: m, raw: rawSnap})
			}
		case map[string]string:
			materializeMap(h, o, m, &h.strPairs, hostConvString{})
		case map[string][]string:
			materializeMap(h, o, m, &h.listPairs, hostConvList{})
		case rawText: // a json.RawMessage (hostraw.go)
			keepHost = h.materializeRaw(o)
		}
	}
	if keepHost {
		o.flags |= flagHostNode
	}
	h.r.bumpEpoch(o)
	h.chargeSince(used)
}

// chargeSince charges the storage the heap handed out since its usage was
// used to the realm's memory limit: the objects, arrays, values and
// strings of the chunks, by what a conversion takes, not by chunk.
func (h *hostHeap) chargeSince(used hostCounts) {
	if h.r.mem() == nil {
		return
	}
	d := h.used
	n := (d.maps-used.maps)*int(unsafe.Sizeof(Object{})) + (d.arrays-used.arrays)*int(unsafe.Sizeof(arrayObject{})) +
		(d.values-used.values)*valueSize + (d.strings-used.strings)*stringHeaderSize
	if n > 0 {
		h.r.chargeMany(n, memObject, d.maps-used.maps+d.arrays-used.arrays)
	}
}

func (h *hostHeap) materializeArray(o *Object) bool {
	if o.Proto() == h.r.ArrayPrototype {
		o.shape = h.r.arrayShape()
	} else {
		o.shape = h.r.rootShapeFor(o.Proto())
	}
	switch x := o.hostSrc().(type) {
	case []any:
		items := h.valueSlice(len(x))
		o.setElems(items)
		var rawSnap map[uint32]string
		for i, e := range x {
			var (
				v   Value
				err error
			)
			if raw, ok := e.(json.RawMessage); ok {
				if raw == nil {
					v = Null()
					if rawSnap == nil {
						rawSnap = make(map[uint32]string)
					}
					rawSnap[uint32(i)] = ""
				} else {
					s := string(raw)
					v, err = h.r.fromRawJSONString(s, h)
					if err == nil {
						if !isRawTracked(v) {
							if rawSnap == nil {
								rawSnap = make(map[uint32]string)
							}
							rawSnap[uint32(i)] = s
						}
					}
				}
			} else {
				v, err = h.child(e)
			}
			if err != nil {
				items[i] = Hole()
				o.sparseMap()[uint32(i)] = h.cellOf(v, err)
				continue
			}
			items[i] = v
		}
		if len(rawSnap) > 0 {
			o.setPayloadKind(kindHostSliceSnap, &hostSliceSnap{raw: rawSnap})
		}
		return true
	case []map[string]any:
		items := h.valueSlice(len(x))
		for i, m := range x {
			items[i] = h.mapChild(m)
		}
		o.setElems(items)
		return true
	case []string:
		items := h.valueSlice(len(x))
		for i, s := range x {
			items[i] = StringValue(h.str(s))
		}
		o.setElems(items)
		return true
	default: // a json.RawMessage
		return h.materializeRaw(o)
	}
}

// hostConv converts one map value; the zero-size implementations keep
// materializeMap generic over the map's value type.
type hostConv[V any] interface {
	conv(h *hostHeap, v V) (Value, error)
}

type (
	hostConvAny    struct{}
	hostConvString struct{}
	hostConvList   struct{}
)

func (hostConvAny) conv(h *hostHeap, v any) (Value, error) { return h.child(v) }

func (hostConvString) conv(h *hostHeap, v string) (Value, error) {
	return StringValue(h.str(v)), nil
}

func (hostConvList) conv(h *hostHeap, v []string) (Value, error) { return h.stringArray(v), nil }

// isRawTracked reports whether v already carries its own immutable raw JSON
// text copy (an unread placeholder or a nested kindRawState node).
func isRawTracked(v Value) bool {
	if _, ok := unreadRawText(v); ok {
		return true
	}
	return v.IsObject() && v.AsObject().flags&flagHostNode != 0 && v.AsObject().pkind == kindRawState
}

// convCapture converts v and, when v is a non-tracked json.RawMessage,
// records its single copied JSON string (or "" for nil) in *snap under k.
func convCapture[V any, C hostConv[V]](h *hostHeap, c C, k string, v V, snap *map[string]string) (Value, error) {
	if raw, ok := any(v).(json.RawMessage); ok {
		if raw == nil {
			if *snap == nil {
				*snap = make(map[string]string)
			}
			(*snap)[k] = ""
			return Null(), nil
		}
		s := string(raw)
		val, err := h.r.fromRawJSONString(s, h)
		if err == nil && !isRawTracked(val) {
			if *snap == nil {
				*snap = make(map[string]string)
			}
			(*snap)[k] = s
		}
		return val, err
	}
	return c.conv(h, v)
}

// materializeMap lays out the entries of m as eager conversion did: named
// keys sorted under the cached host shape (replayed onto the object's root
// if its prototype was changed while it was a placeholder) or, past
// maxShapeProps, in a dictionary, canonical array indices as elements.
func materializeMap[V any, C hostConv[V]](h *hostHeap, o *Object, m map[string]V, scratch *[]hostPair[V], c C) map[string]string {
	var rawSnap map[string]string
	r := h.r
	pairs := (*scratch)[:0]
	if cap(pairs) < len(m) {
		pairs = make([]hostPair[V], 0, max(len(m), initialPairs))
	}
	var ways *[2]*hostShapeEntry
	var e *hostShapeEntry
	if len(m) > 0 && len(m) <= maxShapeProps {
		ways = &h.shapes[len(m)%hostShapeSlots]
		pairs, e = predictPairs(ways, m, pairs)
	}
	named := pairs
	var hash uint64
	if e == nil {
		for k, v := range m {
			pairs = append(pairs, hostPair[V]{k, v})
		}
		orderPairs(pairs)
		named = pairs
		hash = uint64(14695981039346656037)
		for i := range pairs {
			k := pairs[i].k
			if _, ok := parseArrayIndex(k); ok {
				named = pairs[:i]
				break
			}
			for j := range len(k) {
				hash = (hash ^ uint64(k[j])) * 1099511628211
			}
			hash = (hash ^ 0xFF) * 1099511628211
		}
	}
	root := r.rootShapeFor(o.Proto())
	o.shape = root
	if len(named) > maxShapeProps {
		// Past what a shape holds: a dictionary from the start.
		d := o.ensureDict()
		d.entries = make([]dictEntry, len(named))
		for i := range named {
			d.entries[i] = dictEntry{key: StringKey(r.InternGoString(named[i].k)), cell: h.cellOf(convCapture(h, c, named[i].k, named[i].v, &rawSnap))}
		}
		// dropShadowed: keys that decode to one atom (shadowHostKeys).
		r.charge(len(named)*int(unsafe.Sizeof(dictEntry{})) + d.dropShadowed())
		o.shape, o.slots = r.dictShapeFor(root.proto), nil
		o.flags |= flagDict
		r.bumpEpoch(o)
	} else if len(named) > 0 {
		slots := h.valueSlice(len(named))
		for i := range named {
			v, err := convCapture(h, c, named[i].k, named[i].v, &rawSnap)
			if err != nil {
				// The all-data host shape cannot describe the throwing
				// accessor: lay the object out key by key instead.
				for j := range i {
					o.addHostNamed(r, named[j].k, propCell{value: slots[j], attrs: attrDefault})
				}
				o.addHostNamed(r, named[i].k, h.cellOf(v, err))
				for j := i + 1; j < len(named); j++ {
					o.addHostNamed(r, named[j].k, h.cellOf(convCapture(h, c, named[j].k, named[j].v, &rawSnap)))
				}
				slots = nil
				break
			}
			slots[i] = v
		}
		if slots != nil {
			if e == nil {
				e = hostShapeFor(h, hash, named)
				if ways != nil && len(named) == len(pairs) {
					ways[0], ways[1] = e, ways[0]
				}
			}
			shape := e.shape
			if root != r.plainRoot {
				shape = shape.rebase(r, root)
			}
			o.shape, o.slots = shape, slots
		}
	}
	for _, p := range pairs[len(named):] {
		idx, _ := parseArrayIndex(p.k)
		o.addIndex(r, idx, h.cellOf(convCapture(h, c, p.k, p.v, &rawSnap)))
	}
	clear(pairs)
	*scratch = trimScratch(pairs)
	return rawSnap
}

// addHostNamed adds the entry k of a Go map laid out key by key. A key that
// decodes to the atom of an earlier one replaces it (shadowHostKeys).
func (o *Object) addHostNamed(r *Realm, k string, c propCell) {
	key := StringKey(r.InternGoString(k))
	if key.String().kind != strASCII {
		if _, _, ok := o.lookupNamed(key); ok {
			o.removeNamed(r, key)
		}
	}
	o.addNamed(r, key, c)
}

// predictPairs fills pairs with the entries of m in the key order of the
// predicted entry that lists exactly m's keys, moving it to the front, and
// returns it; without one it returns pairs empty and a nil entry.
func predictPairs[V any](ways *[2]*hostShapeEntry, m map[string]V, pairs []hostPair[V]) ([]hostPair[V], *hostShapeEntry) {
next:
	for w, e := range ways {
		if e == nil || len(e.keys) != len(m) {
			continue
		}
		pairs = pairs[:len(m)]
		for i, k := range e.keys {
			v, ok := m[k]
			if !ok {
				continue next
			}
			pairs[i] = hostPair[V]{k, v}
		}
		if w != 0 {
			ways[0], ways[1] = e, ways[0]
		}
		return pairs, e
	}
	clear(pairs)
	return pairs[:0], nil
}

// --- export ------------------------------------------------------------------------

// maxHostVerifyDepth bounds how deep hostUnchanged follows materialized
// children; below it a node counts as modified, which only costs a snapshot
// export. The bound also keeps a verification that fails deep down from being
// repeated for every level of the export that follows it.
const maxHostVerifyDepth = 64

// hostUnchanged reports whether the host node o still holds exactly what
// materialization made of its Go value, down through its materialized
// children (a placeholder holds nothing yet, so it is unchanged). Only what
// Export reads is compared: own enumerable string-keyed data properties of a
// map node (their count, keys and values) and the length and elements of a
// slice node; attributes that do not change the export (writable,
// configurable, extensible, the prototype) are ignored. A value counts as
// what materialization made of a Go value when it converts to it again
// without allocating: an equal string or number, the same object, or, for a
// container, the node of that very Go value (same data pointer), itself
// unchanged. Values Export would read through a getter, or that come from a
// host hook or a Go function, make the node modified.
func (o *Object) hostUnchanged(depth int) bool {
	if o.pkind == kindRawState || o.pkind == kindRawChild {
		return false
	}
	if o.shape.key == hostSentinelKey {
		return true
	}
	if depth >= maxHostVerifyDepth {
		return false
	}
	if o.class == ClassArray {
		return o.hostSliceUnchanged(depth)
	}
	return o.hostMapUnchanged(depth)
}

func (o *Object) hostMapUnchanged(depth int) bool {
	src, rawSnap := o.hostMapAndSnap()
	// Canonical array-index keys live in the elements (or the sparse map).
	var sparse map[uint32]propCell
	if o.dictTable() != nil {
		sparse = o.dictTable().sparse
	}
	indices := len(sparse)
	for _, v := range o.elems() {
		if !v.IsHole() {
			indices++
		}
	}
	if o.flags&flagDict == 0 {
		props := o.shape.Props()
		if len(props)+indices != hostLen(src) {
			return false
		}
		for i := range props {
			if !hostPropMatches(src, rawSnap, props[i].key, props[i].attrs, o.slots[i]) {
				return false
			}
		}
		for _, v := range o.slots {
			if !hostChildUnchanged(v, depth) {
				return false
			}
		}
	} else {
		d := o.dictTable()
		if d == nil || d.namedCount()+indices != hostLen(src) {
			return false
		}
		for i := range d.entries {
			e := &d.entries[i]
			if e.live() && !hostPropMatches(src, rawSnap, e.key, e.cell.attrs, e.cell.value) {
				return false
			}
		}
		for i := range d.entries {
			if e := &d.entries[i]; e.live() && !hostChildUnchanged(e.cell.value, depth) {
				return false
			}
		}
	}
	if indices == 0 {
		return true
	}
	var buf [10]byte
	attrs := o.elementAttrs()
	for i, v := range o.elems() {
		if !v.IsHole() && (!hostEntryMatches(src, rawSnap, string(strconv.AppendUint(buf[:0], uint64(i), 10)), attrs, v) || !hostChildUnchanged(v, depth)) {
			return false
		}
	}
	for i, c := range sparse {
		if !hostEntryMatches(src, rawSnap, string(strconv.AppendUint(buf[:0], uint64(i), 10)), c.attrs, c.value) || !hostChildUnchanged(c.value, depth) {
			return false
		}
	}
	return true
}

func (o *Object) hostSliceUnchanged(depth int) bool {
	src := o.hostSrc()
	n := hostLen(src)
	if src == nil || o.arrayLen() != uint32(n) || o.elemLen() != n || (o.dictTable() != nil && len(o.dictTable().sparse) != 0) {
		return false
	}
	var rawSnap map[uint32]string
	if o.pkind == kindHostSliceSnap {
		rawSnap = (*hostSliceSnap)(o.extPayload()).raw
	}
	items := o.elems()
	switch x := src.(type) {
	case []any:
		for i, e := range x {
			snap, hasSnap := "", false
			if rawSnap != nil {
				snap, hasSnap = rawSnap[uint32(i)]
			}
			if !hostValueMatches(items[i], e, snap, hasSnap) {
				return false
			}
		}
	case []string:
		for i, s := range x {
			if !items[i].IsString() || !hostStringEquals(items[i].AsString(), s) {
				return false
			}
		}
	case []map[string]any:
		for i, m := range x {
			if !hostValueMatches(items[i], m, "", false) {
				return false
			}
		}
	}
	for _, v := range items {
		if !hostChildUnchanged(v, depth) {
			return false
		}
	}
	return true
}

// hostPropMatches compares one own property of a map node with the entry of
// src under the same key; the caller has checked that the counts agree, so
// matching every property matches the key sets too.
func hostPropMatches(src any, rawSnap map[string]string, key PropertyKey, attrs uint8, v Value) bool {
	return key.IsString() && hostEntryMatches(src, rawSnap, key.GoString(), attrs, v)
}

// hostEntryMatches compares the own property k (with attributes attrs and
// value v) with the entry of src under k.
func hostEntryMatches(src any, rawSnap map[string]string, k string, attrs uint8, v Value) bool {
	if attrs&(attrEnumerable|attrAccessor) != attrEnumerable {
		return false
	}
	switch m := src.(type) {
	case map[string]any:
		e, ok := m[k]
		if !ok {
			return false
		}
		snap, hasSnap := "", false
		if rawSnap != nil {
			snap, hasSnap = rawSnap[k]
		}
		return hostValueMatches(v, e, snap, hasSnap)
	case map[string]string:
		s, ok := m[k]
		return ok && v.IsString() && hostStringEquals(v.AsString(), s)
	case map[string][]string:
		list, ok := m[k]
		return ok && hostStringsMatch(v, list)
	}
	return false
}

// hostValueMatches reports whether v is what materialization makes of the Go
// value e (a child container only by identity; hostChildUnchanged checks the
// child's own state).
func hostValueMatches(v Value, e any, snap string, hasSnap bool) bool {
	switch x := e.(type) {
	case string:
		return v.IsString() && hostStringEquals(v.AsString(), x)
	case float64:
		return v == NumberValue(x)
	case bool:
		return v == Bool(x)
	case nil:
		return v.IsNull()
	case map[string]any:
		return hostContainerMatches(v, e, len(x), x == nil, false)
	case map[string]string:
		return hostContainerMatches(v, e, len(x), x == nil, false)
	case map[string][]string:
		return hostContainerMatches(v, e, len(x), x == nil, false)
	case []any:
		if x == nil {
			return hostNilSliceMatches(v)
		}
		return hostContainerMatches(v, e, len(x), false, true)
	case []string:
		if x == nil {
			return hostNilSliceMatches(v)
		}
		return hostContainerMatches(v, e, len(x), false, true)
	case []map[string]any:
		if x == nil {
			return hostNilSliceMatches(v)
		}
		return hostContainerMatches(v, e, len(x), false, true)
	case json.RawMessage:
		return hostRawMatches(v, x, snap, hasSnap)
	}
	want, ok, err := scalarFromGo(e)
	return ok && err == nil && v == want
}

// hostNilSliceMatches reports whether v is still the empty array materialized
// from a nil Go slice (distinct from a JS `[]` assignment).
func hostNilSliceMatches(v Value) bool {
	if !v.IsObject() {
		return false
	}
	c := v.AsObject()
	if c.flags&flagHostNode != 0 || c.hostSliceKind() != hostSliceNil {
		return false
	}
	if c.elemLen() != 0 || c.dictTable() != nil && len(c.dictTable().sparse) != 0 {
		return false
	}
	return c.class == ClassArray && c.arrayLen() == 0
}

// hostRawMatches reports whether v still matches an untouched json.RawMessage
// entry whose copied bytes equal x verbatim (detecting equal-length valid
// buffer reuse, including numeric values that round to the same float64).
func hostRawMatches(v Value, x json.RawMessage, snap string, hasSnap bool) bool {
	if t, ok := unreadRawText(v); ok {
		return x != nil && bytes.Equal(rawBytes(t), x)
	}
	if v.IsObject() {
		c := v.AsObject()
		if c.flags&flagHostNode != 0 && c.pkind == kindRawState {
			rs := (*rawState)(c.extPayload())
			return rs != nil && !rs.dirty && x != nil && bytes.Equal(rawBytes(rs.text), x)
		}
	}
	if hasSnap {
		if x == nil {
			return snap == "" && v.IsNull()
		}
		if snap == "" || !bytes.Equal(rawBytes(rawText(snap)), x) {
			return false
		}
		i := jsonSkipSpace(snap, 0)
		if i >= len(snap) {
			return false
		}
		switch snap[i] {
		case '{', '[':
			n, ok := jsonCheck(snap, i)
			return ok && n == 0 && hostContainerMatches(v, nil, 0, false, snap[i] == '[')
		case 'n':
			return v.IsNull()
		case 't':
			return v == Bool(true)
		case 'f':
			return v == Bool(false)
		case '"':
			return v.IsString()
		default:
			return v.IsNumber()
		}
	}
	return false
}

// hostContainerMatches matches a child container: null for a nil map, an
// empty object or array for an empty one (converted to an ordinary object),
// the node of e itself otherwise.
func hostContainerMatches(v Value, e any, n int, isNil, isArray bool) bool {
	if isNil {
		return v.IsNull()
	}
	if !v.IsObject() {
		return false
	}
	c := v.AsObject()
	if n != 0 {
		return c.flags&flagHostNode != 0 && sameEface(c.hostSrc(), e)
	}
	// Elements, dense or sparse, are a change; a dictProps without sparse
	// elements is not one by itself (dictionary mode is checked below): an
	// empty object that became a prototype or a WeakMap key has one (its
	// root, its weak entries) and still matches.
	if c.elemLen() != 0 || c.dictTable() != nil && len(c.dictTable().sparse) != 0 {
		return false
	}
	if isArray {
		return c.class == ClassArray && c.arrayLen() == 0 && c.hostSliceKind() != hostSliceNil
	}
	return c.class == ClassObject && c.flags&flagDict == 0 && c.shape.count == 0
}

// hostChildUnchanged is hostUnchanged for a matched child value.
func hostChildUnchanged(v Value, depth int) bool {
	if !v.IsObject() {
		return true
	}
	c := v.AsObject()
	if c.pkind == kindRawState || c.pkind == kindRawChild {
		return c.flags&flagHostNode != 0 && !(*rawState)(c.extPayload()).dirty
	}
	return c.flags&flagHostNode == 0 || c.hostUnchanged(depth+1)
}

// hostStringsMatch matches the eagerly converted array of a
// map[string][]string entry, distinguishing nil slices from empty slices.
func hostStringsMatch(v Value, list []string) bool {
	if list == nil {
		return hostNilSliceMatches(v)
	}
	if !v.IsObject() {
		return false
	}
	a := v.AsObject()
	if a.hostSliceKind() == hostSliceNil {
		return false
	}
	if a.class != ClassArray || a.arrayLen() != uint32(len(list)) || a.elemLen() != len(list) || (a.dictTable() != nil && len(a.dictTable().sparse) != 0) {
		return false
	}
	for i, s := range list {
		if !a.elems()[i].IsString() || !hostStringEquals(a.elems()[i].AsString(), s) {
			return false
		}
	}
	return true
}

// hostLen is the length of a host container value.
func hostLen(src any) int {
	switch x := src.(type) {
	case map[string]any:
		return len(x)
	case map[string]string:
		return len(x)
	case map[string][]string:
		return len(x)
	case []any:
		return len(x)
	case []string:
		return len(x)
	case []map[string]any:
		return len(x)
	}
	return -1
}

// hostStringEquals is EqualsGoString without the allocation of a UTF-16
// string's Go form; like it, it is false for a g that is not valid UTF-8
// (materialization replaced its bad bytes). A lazy string whose source is
// valid UTF-8 compares the source.
func hostStringEquals(s *String, g string) bool {
	if src, ok := s.sourceUTF8(); ok {
		return src == g
	}
	f := s
	if s.needsFlat() {
		f = s.flat(new(String))
	}
	if f.kind == strASCII {
		return f.s == g
	}
	u, i := f.units(), 0
	for _, c := range g {
		if c < 0x10000 {
			if i >= len(u) || u[i] != uint16(c) {
				return false
			}
			i++
			continue
		}
		hi, lo := utf16.EncodeRune(c)
		if i+1 >= len(u) || u[i] != uint16(hi) || u[i+1] != uint16(lo) {
			return false
		}
		i += 2
	}
	return i == len(u) && utf8.ValidString(g)
}
