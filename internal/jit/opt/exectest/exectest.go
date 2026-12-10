// Package exectest runs D-tier regions in a test session: executable
// memory, an entry trampoline shaped like the engine's (frames on the
// Go stack, a context block, a returning stub for exits) and a model of
// the engine's objects with the DefaultLayout offsets. The real engine
// session is in engine/jit_session.go; this one exists so that the opt package's
// tests can execute regions without the engine.
package exectest

import (
	"errors"
	"unsafe"

	"github.com/MoeForge/moejs/internal/jit/execmem"
)

// Value is the engine's Value layout.
type Value struct {
	Ptr  unsafe.Pointer
	Bits uint64
}

// Object is the engine's 48-byte object header.
type Object struct {
	Shape *Shape
	Slots []Value
	Class uint8
	Flags uint8
	Pkind uint8
	Bits  uint8
	Aux   uint32
	Ext   unsafe.Pointer
}

// Shape is enough of the engine's Shape for the inline-cache guard and
// the allocation sites (the property count at 40).
type Shape struct {
	Parent *Shape
	Proto  *Object
	Key    [2]uintptr
	Slot   uint32
	Attrs  [4]uint8
	Count  uint32
	_      uint32
}

// ICEntry is the engine's inline-cache entry.
type ICEntry struct {
	Shape *Shape
	Epoch uint32
	Loc   uint32
}

// ArrayObject is an inline-elements object: header then elemStore.
type ArrayObject struct {
	Obj  Object
	P    *Value
	N, C uint32
}

// DataView and ArrayBuffer mirror the engine's typed array payload.
type ArrayBuffer struct {
	Data     []byte
	Max      int
	Detached bool
}

type TypedArrayObject struct {
	Obj    Object
	Buf    *Object
	Data   *ArrayBuffer
	Offset int
	Length int
	Kind   uint8
}

// Env is the engine's environment: a header Value (parent in the pointer
// word, n in bits) followed by the slots.
type Env struct {
	Parent *Env
	N      int
	Slots  [8]Value
}

// Ctx is the session context the regions read; the offsets below are
// what Conv names.
type Ctx struct {
	Exit    uint64  // 0: the exit word (pc | flags) written by a side exit
	Stub    uintptr // 8: address of the exit stub
	Fuel    int64   // 16
	WBFlag  uintptr // 24: &runtime.writeBarrier.enabled
	Epoch   uint32  // 32
	_       uint32
	ICTable uintptr    // 40: &ic[0]
	ICBase  uintptr    // 48: icBase*16
	Env     *Env       // 56
	Base    uintptr    // 64: frames base at entry (the trampoline)
	Scratch [16]uint64 // 72
	// The direct-call words (opt.CallConv) and the allocation pool
	// (opt.Conv.Pool).
	ReturnPC uintptr // 200
	CallWord uint64  // 208
	Pool     uintptr // 216: &pool[0]
	PoolIdx  uint64  // 224
	PoolLen  uint64  // 232
	LastRet  uintptr // 240: a test callee's copy of ReturnPC
	LastCall uint64  // 248: a test callee's copy of CallWord
	Temp     uint64  // 256: a test callee's temporary
	PoolOK   uint8   // 264: the pool may be used (opt.Conv.PoolOK)
	_        [7]uint8
	Plain    *Shape  // 272: the plain root shape (opt.Conv.PlainRoot)
	Global   *Object // 280: the global object (opt.Conv.Global)
	// The inlining words (opt.InlineConv): the running realm and the
	// address of its call depth.
	Realm     uintptr // 288
	DepthAddr *int32  // 296
	Depth     int32   // 304: the call depth DepthAddr points at by default
	_         int32
	Rec       *Rec // 312: the running frame's record (opt.ThisConv)
}

// Rec is the engine's frame record as a region reads it: the frame's this
// at OffRecThis.
type Rec struct {
	_    [2]uintptr
	This Value // 16
}

// Offsets of the Ctx fields, for Conv.
const (
	OffExit    = 0
	OffStub    = 8
	OffFuel    = 16
	OffWBFlag  = 24
	OffEpoch   = 32
	OffICTable = 40
	OffICBase  = 48
	OffEnv     = 56
	OffBase    = 64
	OffScratch = 72
	NScratch   = 16
	OffRetPC   = 200
	OffCallW   = 208
	OffPool    = 216
	OffPoolIdx = 224
	OffPoolLen = 232
	OffLastRet = 240
	OffLastCW  = 248
	OffTemp    = 256
	OffPoolOK  = 264
	OffPlain   = 272
	OffGlobal  = 280
	OffRealm   = 288
	OffDepth   = 296
	OffRec     = 312
	OffRecThis = 16
)

// FuncObject is a function object as the D tier sees one: the object
// header, then the identity word it compares with Site.Callee and the
// word holding the compiled entry (opt.CallConv.Identity and Entry).
type FuncObject struct {
	Obj      Object
	Identity unsafe.Pointer // 48
	Entry    uintptr        // 56
	Env      *Env           // 64
	_        [2]uintptr
	Realm    uintptr // 88
	_        [2]uintptr
	ICBase   uint32 // 112
	_        uint32
}

// Offsets in FuncObject.
const (
	OffIdentity = 48
	OffEntry    = 56
	OffFEnv     = 64
	OffFRealm   = 88
	OffFICBase  = 112
	// ICUnbound is the IC base of a function whose caches are unbound.
	ICUnbound = 0xFFFFFFFF
)

// SetPool installs the allocation pool and allows its use.
func (s *Session) SetPool(pool []*Object) {
	s.pool = pool
	s.Ctx.PoolIdx = 0
	s.Ctx.PoolLen = uint64(len(pool))
	s.Ctx.PoolOK = 1
	if len(pool) > 0 {
		s.Ctx.Pool = uintptr(unsafe.Pointer(&pool[0]))
	}
}

// PoolObjects makes n pool objects as the engine's refill would: plain,
// extensible, no shape, slots of length 0 and capacity slots.
func PoolObjects(n, slots int) []*Object {
	out := make([]*Object, n)
	for i := range out {
		out[i] = &Object{Flags: 1, Slots: make([]Value, 0, slots)}
	}
	return out
}

//go:linkname writeBarrier runtime.writeBarrier
var writeBarrier struct {
	enabled bool
	pad     [3]byte
	alignme uint64
}

// WBFlagAddr is the address of the runtime's write barrier flag.
// ExitStubAddr is the address of the exit stub, which returns the exit
// word the context holds (Ctx.Exit) to Run's caller.
func ExitStubAddr() uintptr { return exitStubAddr() }

func WBFlagAddr() uintptr { return uintptr(unsafe.Pointer(&writeBarrier.enabled)) }

// Code is executable memory.
type Code struct {
	blk *execmem.Block
}

// ErrUnavailable reports that executable memory could not be mapped.
var ErrUnavailable = errors.New("exectest: no executable memory")

// Exec maps code as executable and returns it.
func Exec(code []byte) (*Code, error) {
	if len(code) == 0 {
		return nil, ErrUnavailable
	}
	blk, err := execmem.Alloc(code)
	if err != nil {
		return nil, ErrUnavailable
	}
	return &Code{blk: blk}, nil
}

// Base is the address of the code.
func (c *Code) Base() uintptr { return c.blk.Addr() }

// Free unmaps the code.
func (c *Code) Free() { c.blk.Free() }

// FrameSlots is the frame array size of a test session.
const FrameSlots = 256

// Session runs regions.
type Session struct {
	Ctx    Ctx
	Frames [FrameSlots]Value
	IC     []ICEntry
	Rec    Rec // the frame's record, Ctx.Rec's
	pool   []*Object
}

// NewSession returns a session with the context filled in.
func NewSession() *Session {
	s := &Session{}
	s.Ctx.Stub = exitStubAddr()
	s.Ctx.WBFlag = WBFlagAddr()
	s.Ctx.Fuel = 1 << 20
	s.Ctx.Epoch = 1
	s.Ctx.Realm = 0x5ea1
	s.Ctx.DepthAddr = &s.Ctx.Depth
	s.Ctx.Rec = &s.Rec
	return s
}

// SetIC installs the inline-cache table.
func (s *Session) SetIC(ic []ICEntry) {
	s.IC = ic
	if len(ic) > 0 {
		s.Ctx.ICTable = uintptr(unsafe.Pointer(&ic[0]))
	}
}

// Run enters the region at entry (an address) with the frames as they
// are, and returns the exit word. The frames the code runs on are a copy
// on the goroutine stack (as the engine's sessions keep them, so that
// pointer stores into them need no write barrier); they are copied back
// into Frames after the exit.
//
//go:noinline
func (s *Session) Run(entry uintptr) uint64 {
	var frames [FrameSlots]Value
	frames = s.Frames
	w := enter(entry, &frames[0], &s.Ctx)
	s.Frames = frames
	return w
}

// The polymorphic inline caches (opt.PolyConv), as the engine keeps them:
// the realm's lazy state, its polyTable, the table's slots (open
// addressing on the site) and ways (the polyICs). A test sets Ctx.Realm to
// the address of a PolyRealm.
type PolyRealm struct {
	_    [2]uintptr
	Lazy *PolyLazy // 16
}

type PolyLazy struct {
	_    uintptr
	Poly *PolyTable // 8
}

type PolyTable struct {
	Slots []PolySlot // 0
	Ways  []PolyIC   // 24
}

type PolySlot struct{ Site, Way uint32 }

type PolyIC struct {
	W      [4]ICEntry // 0
	Hits   uint32     // 64
	Evicts uint32
	Mega   bool // 72
}

// Offsets of the polymorphic caches, for opt.PolyConv: those of the model
// above, on every GOARCH (the regions run on amd64 and arm64 only, where
// they are the engine's).
const (
	OffRealmLazy = int32(unsafe.Offsetof(PolyRealm{}.Lazy))
	OffLazyPoly  = int32(unsafe.Offsetof(PolyLazy{}.Poly))
	OffPolySlots = int32(unsafe.Offsetof(PolyTable{}.Slots))
	OffPolyWays  = int32(unsafe.Offsetof(PolyTable{}.Ways))
	PolySlotSize = int32(unsafe.Sizeof(PolySlot{}))
	OffSlotSite  = int32(unsafe.Offsetof(PolySlot{}.Site))
	OffSlotWay   = int32(unsafe.Offsetof(PolySlot{}.Way))
	PolyICSize   = int32(unsafe.Sizeof(PolyIC{}))
	PolyWays     = 4
	OffPolyW     = int32(unsafe.Offsetof(PolyIC{}.W))
	OffPolyHits  = int32(unsafe.Offsetof(PolyIC{}.Hits))
	OffPolyMega  = int32(unsafe.Offsetof(PolyIC{}.Mega))
)
