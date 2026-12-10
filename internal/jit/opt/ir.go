package opt

import (
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moejs/bytecode"
)

// Type is the representation of an IR value.
type Type uint8

const (
	TUnknown Type = iota
	// TAny is a boxed Value that lives in the frame slot of the register it
	// defines: it never occupies a machine register.
	TAny
	TInt32  // an int32 in a general register
	TDouble // a float64 in a floating-point register
	TBool   // 0 or 1 in a general register
	TObject // the pointer word of an object Value, in a general register
	TPtr    // a raw address (an element base) in a general register; never a JS value
	TNone   // an instruction with no result
)

func (t Type) String() string {
	return [...]string{"unknown", "any", "int32", "double", "bool", "object", "ptr", "none"}[t]
}

// isNumber reports whether t is an unboxed number.
func (t Type) isNumber() bool { return t == TInt32 || t == TDouble }

// inGPR reports whether a value of type t occupies a general register.
func (t Type) inGPR() bool { return t == TInt32 || t == TBool || t == TObject || t == TPtr }

// IROp is an IR instruction kind.
type IROp uint8

const (
	// Values.
	OpParam     IROp = iota // a block parameter; Args are the incoming values, one per predecessor
	OpConstI                // int32 Imm
	OpConstD                // double Bits
	OpConstBox              // a boxed scalar with Bits (undefined, null, true, false)
	OpLoadSlot              // the boxed Value of frame register Reg at region entry (TAny)
	OpUnboxI                // Args[0] (TAny, slot Reg) as an exact int32; exits when it is not one
	OpUnboxD                // Args[0] as a number; exits when it is not one
	OpUnboxObj              // Args[0] as an object; exits otherwise
	OpUnboxBool             // Args[0] as a boolean; exits otherwise
	OpBoxI                  // store Args[0] (int32) boxed into slot Reg; result TAny
	OpBoxD                  // store Args[0] (double) boxed into slot Reg
	OpBoxObj                // store Args[0] (object) into slot Reg
	OpBoxBool               // store Args[0] (bool) into slot Reg
	OpCopySlot              // copy the 16 bytes of slot Args[0].Reg into slot Reg (a Move of TAny)
	OpStoreBox              // store Args[0] (TAny constant box) into slot Reg

	OpI2D       // int32 to double
	OpD2I       // double to int32 with ToInt32 semantics; exits for |x| >= 2^63 (the baseline takes those)
	OpD2IX      // double to int32, exact: exits unless the double is an int32 other than -0
	OpAddI      // int32 add; exits on overflow
	OpSubI      // int32 subtract; exits on overflow
	OpMulI      // int32 multiply; exits on overflow and on a -0 result
	OpModI      // int32 remainder; exits unless the dividend is >= 0 and the divisor > 0
	OpNegI      // int32 negate; exits on 0 (the result is -0) and on the minimum
	OpAnd       // int32 bitwise
	OpOr        //
	OpXor       //
	OpShl       // int32 shift left by Args[1] & 31
	OpShr       // arithmetic shift right
	OpUShr      // logical shift right; the result is an int32 when Imm == 1 (exits on a result >= 2^31), else a double
	OpNot       // int32 bitwise not
	OpAddD      // double arithmetic
	OpSubD      //
	OpMulD      //
	OpDivD      //
	OpNegD      //
	OpCmpI      // int32 compare, Cond; result TBool
	OpCmpD      // double compare (false when unordered), Cond
	OpCmpObj    // object identity, Cond is CondEq or CondNe
	OpCmpBoxK   // slot Args[0] (TAny) compared with the boxed constant Bits by identity (null, undefined); Cond
	OpNotB      // boolean not
	OpIsNullish // slot Args[0] (TAny) is null or undefined; result TBool
	OpIsUndef   // slot Args[0] is undefined

	// Arrays and typed arrays. ElemBase and ElemLen take an object and
	// guard that it is an Array with inline elements (dense); the base
	// is the address of element 0, the length the element count.
	OpElemBase
	OpElemLen
	OpLoadElemI    // Args: base, index; the element as an exact int32 (exits on a hole or another value)
	OpLoadElemD    // the element as a number
	OpLoadElemBox  // the element, boxed, into slot Reg (TAny); exits on a hole
	OpLoadElemObj  // the element as an object (exits on a hole or another value)
	OpStoreElemI   // Args: base, index, value: store the int32 boxed; exits on a hole or when the old value is a pointer and the barrier is on
	OpStoreElemD   // store the double boxed
	OpStoreElemBox // store slot Args[2] (TAny): exits while the barrier is on
	OpArrayLen     // Args[0] object: its length (aux) as int32; exits unless an array
	OpTABase       // Args[0] object: the address of element 0 of a typed array of kind Imm; exits otherwise (detached, resized, another kind)
	OpTALen        // its element count
	OpLoadTA       // Args: base, index; kind Imm; result TInt32 (Int8..Int32, Uint8, Uint16) or TDouble (Uint32, Float32, Float64)
	OpStoreTA      // Args: base, index, value (TInt32 for the integer kinds, TDouble for the float kinds)

	// Properties through inline caches. ICIndex is in Imm, the holder
	// depth in Bits (0..2) or icDepthAny.
	OpICGuard     // Args[0] object: exits unless the inline cache entry Imm hits the object's shape and the epoch; result TPtr: the holder's slots base
	OpLoadPropI   // Args[0]: a holder slots base; slot in Bits: exact int32 (exits otherwise)
	OpLoadPropD   // as a number
	OpLoadPropObj // as an object
	OpLoadPropBox // boxed into slot Reg
	OpStorePropI  // Args[0] holder base, Args[1] value: store boxed (exits when the old value is a pointer and the barrier is on)
	OpStorePropD
	OpStorePropObj // exits while the barrier is on
	OpStorePropBox // Args[1] is a TAny slot

	// OpGlobal is the realm's global object (Conv.Global), TObject.
	OpGlobal
	// OpThisObj is the frame's this as an object (Conv.This; exits on
	// another value), OpThisBox the frame's this, boxed, into slot Reg.
	OpThisObj
	OpThisBox

	// Environments. Env is the frame's environment pointer (Conv.Env).
	OpEnv      // the current environment object at depth Imm (TPtr)
	OpLoadEnvI // Args[0] env, slot Imm: exact int32
	OpLoadEnvD
	OpLoadEnvObj
	OpLoadEnvBox // into slot Reg
	OpStoreEnvI  // Args: env, value
	OpStoreEnvD
	OpStoreEnvObj
	OpStoreEnvBox

	// Control.
	OpJump   // to Block.succ[0]
	OpBranch // Args[0] TBool: true to succ[0], false to succ[1]
	OpExit   // leave to the baseline at PC with Reason; Writes lists the slots to store first
	OpFuel   // decrement the fuel; exits (reason fuel) at PC when it runs out
	OpRet    // return Args[0] (a function region); unsupported in a loop region

	// Calls (CallConv). OpCall calls the function in Args[0] (the
	// callee register's value, TAny or TObject) directly when it is the
	// one the site saw (Bits: Site.Callee), exiting before the call
	// otherwise; Imm is the argument count, Cond 1 for a call with an
	// undefined this; Writes are the values it boxes into their slots
	// before the jump; the result goes to slot Reg (TAny).
	OpCall
	// OpReload is the typed value of register Reg reloaded from its slot
	// after a call, which boxed it there: no guard.
	OpReload
	// OpClobber is the slot of register Reg after a call wrote over it
	// (the registers from R[A+2] up): TAny, no code.
	OpClobber

	// Allocation (Conv.Pool). OpNewLit takes an object from the pool and
	// gives it the shape of the inline cache entry Imm, which must have
	// len(Args) properties, and the values Args (typed, or TAny slots) as
	// its slots: NewObjectLit. OpNewObj takes one with the plain root
	// shape and no properties: NewObject. Both exit before any effect
	// while the barrier is on, the pool may not be used or is empty, or
	// the entry's shape is not the literal's. Result TObject.
	OpNewLit
	OpNewObj

	// Inlining (inline.go). OpCalleeGuard checks that Args[0] (the callee
	// register's value) is a function object of the template Bits (of
	// any template with Bits 0), of the running realm, with the call
	// depth below the limit less Imm>>8 and, with Imm bit 0, its inline
	// caches bound; its result is the function object (TObject). With Imm
	// bit 1 (a dispatched callee) Args[0] is the result of a guard of Bits
	// 0 and the template is known: only the inline caches are checked.
	// OpICBase is the address of the inline-cache entries of the function
	// object Args[0] (TPtr): the IC accesses of an inlined callee take it
	// as their last argument. OpCalleeIs (TBool) is whether the function
	// object Args[0] (a guard's result) is a closure of the template Bits:
	// a polymorphic Call's dispatch, consumed by the branch that follows.
	OpCalleeGuard
	OpICBase
	OpCalleeIs

	// OpGuardSlotK checks an entry constant (build.go, constantsAt): it
	// exits (ExitEntryConst) unless slot Reg holds the number whose boxed
	// bits are Bits. Under Options.CheckConsts a mismatch traps instead:
	// the bytecode's analysis was wrong. No result.
	OpGuardSlotK
)

var irOpNames = [...]string{
	OpParam: "param", OpConstI: "consti", OpConstD: "constd", OpConstBox: "constbox", OpLoadSlot: "loadslot",
	OpUnboxI: "unboxi", OpUnboxD: "unboxd", OpUnboxObj: "unboxobj", OpUnboxBool: "unboxbool",
	OpBoxI: "boxi", OpBoxD: "boxd", OpBoxObj: "boxobj", OpBoxBool: "boxbool", OpCopySlot: "copyslot", OpStoreBox: "storebox",
	OpI2D: "i2d", OpD2I: "d2i", OpD2IX: "d2ix", OpAddI: "addi", OpSubI: "subi", OpMulI: "muli", OpModI: "modi", OpNegI: "negi",
	OpAnd: "and", OpOr: "or", OpXor: "xor", OpShl: "shl", OpShr: "shr", OpUShr: "ushr", OpNot: "not",
	OpAddD: "addd", OpSubD: "subd", OpMulD: "muld", OpDivD: "divd", OpNegD: "negd",
	OpCmpI: "cmpi", OpCmpD: "cmpd", OpCmpObj: "cmpobj", OpCmpBoxK: "cmpboxk", OpNotB: "notb", OpIsNullish: "isnullish", OpIsUndef: "isundef",
	OpElemBase: "elembase", OpElemLen: "elemlen", OpLoadElemI: "loadelemi", OpLoadElemD: "loadelemd", OpLoadElemBox: "loadelembox", OpLoadElemObj: "loadelemobj",
	OpStoreElemI: "storeelemi", OpStoreElemD: "storeelemd", OpStoreElemBox: "storeelembox", OpArrayLen: "arraylen",
	OpTABase: "tabase", OpTALen: "talen", OpLoadTA: "loadta", OpStoreTA: "storeta",
	OpICGuard: "icguard", OpLoadPropI: "loadpropi", OpLoadPropD: "loadpropd", OpLoadPropObj: "loadpropobj", OpLoadPropBox: "loadpropbox",
	OpStorePropI: "storepropi", OpStorePropD: "storepropd", OpStorePropObj: "storepropobj", OpStorePropBox: "storepropbox",
	OpGlobal: "global", OpThisObj: "thisobj", OpThisBox: "thisbox", OpEnv: "env", OpLoadEnvI: "loadenvi", OpLoadEnvD: "loadenvd", OpLoadEnvObj: "loadenvobj", OpLoadEnvBox: "loadenvbox",
	OpStoreEnvI: "storeenvi", OpStoreEnvD: "storeenvd", OpStoreEnvObj: "storeenvobj", OpStoreEnvBox: "storeenvbox",
	OpJump: "jump", OpBranch: "branch", OpExit: "exit", OpFuel: "fuel", OpRet: "ret",
	OpCall: "call", OpReload: "reload", OpClobber: "clobber", OpNewLit: "newlit", OpNewObj: "newobj",
	OpCalleeGuard: "calleeguard", OpICBase: "icbase", OpCalleeIs: "calleeis", OpGuardSlotK: "guardslotk",
}

func (op IROp) String() string {
	if int(op) < len(irOpNames) && irOpNames[op] != "" {
		return irOpNames[op]
	}
	return fmt.Sprintf("irop(%d)", op)
}

// Cond is a comparison condition.
type Cond uint8

const (
	CondEq Cond = iota
	CondNe
	CondLt
	CondLe
	CondGt
	CondGe
)

func (c Cond) String() string { return [...]string{"eq", "ne", "lt", "le", "gt", "ge"}[c] }

// negate returns the condition that holds when c does not, for int32
// compares (not for doubles, where NaN makes both false).
func (c Cond) negate() Cond { return [...]Cond{CondNe, CondEq, CondGe, CondGt, CondLe, CondLt}[c] }

const icDepthAny = 0xFF

// Value is an IR instruction and the value it defines.
type Value struct {
	ID    int
	Op    IROp
	Type  Type
	Args  []*Value
	Block *Block
	// Reg is the frame register the value defines (-1 when none): a
	// TAny value lives in that slot; a typed value is written back there
	// at an exit when it is the register's current definition.
	Reg int
	// PC is the bytecode pc of the instruction the value was built from,
	// and the baseline pc a guard of this value exits to.
	PC int
	// Imm and Bits are the immediate operands (see the ops).
	Imm  int32
	Bits uint64
	Cond Cond
	// Reason of an OpExit, or of the guard the value carries.
	Reason Reason
	// Entry marks an exit (or a guard) of the region's entry block: the
	// baseline must resume without re-entering the region.
	Entry bool
	// Writes lists, for OpExit and for every guarded value, the
	// register-resident values to box into their frame slots before
	// leaving: pairs of (register, value).
	Writes []writeBack
	// constWrites are the write-backs fixupWrites dropped because the
	// value is an entry constant its own slot holds: Options.CheckConsts
	// checks them at the exit.
	constWrites []writeBack
	// Guarded reports that the instruction may exit.
	Guarded bool
	// entryConst marks a constant the region's entry knows a register to
	// hold (the bytecode's reaching definitions): its slot needs no
	// write-back.
	entryConst bool
	// trunc marks an int32 load of a boxed number whose uses all apply
	// ToInt32 (truncateLoads): it converts any number as ToInt32 does
	// instead of exiting unless the number is an exact int32.
	trunc bool
	// replaces is, for an OpReload, the value of the register before the
	// call (not a use: it is dead after the call).
	replaces *Value
	// prop is, for an OpICGuard, the property it is for: the builder's
	// number of the name (builder.propName, 1 up), 0 when unknown.
	// mergeRegion merges the guards of one property of one object.
	prop int32
	// cold is, for an OpExit of ExitCold, the inlined template whose
	// instruction it leaves at (Exit.Callee).
	cold *bytecode.Function

	// Register allocation.
	uses     int
	interval interval
	loc      location
}

// writeBack is one frame slot an exit stores.
type writeBack struct {
	Reg int
	Val *Value
}

// Block is a basic block.
type Block struct {
	ID    int
	PC    int // the bytecode pc the block starts at
	Vals  []*Value
	Preds []*Block
	Succs []*Block
	// Params are the block's parameters (phis), in Vals too.
	Params []*Value
	// Loop header and latch marks, and the depth in the loop nest.
	Header, Latch bool
	Depth         int
	loop          *irLoop // the innermost loop the block is in

	sealed     bool
	defs       map[int]*Value // the current definition of each register
	incomplete map[int]*Value
	order      int

	// Inlining (inline.go): inlCall is the pc of the Call plus one for a
	// block of an inlined callee (0 otherwise); joinTypes marks the blocks
	// of an inlined callee and the block after the call, whose parameters
	// take the join of their arguments' types (no guarded conversion on
	// their edges).
	inlCall   int
	joinTypes bool
}

// Func is the IR of one region.
type Func struct {
	Blocks []*Block
	Entry  *Block
	nextID int
	// scratchWords is how many context scratch words the allocation
	// spilled into.
	scratchWords int32
	// paramType gives a new parameter's type: the speculated type of its
	// register (the builder sets it).
	paramType func(reg int) Type
	loops     []*irLoop
	// readDepth is readVarRec's nesting (a bound on it: errSSAWalk).
	readDepth int
}

func (f *Func) newBlock(pc int) *Block {
	b := &Block{ID: len(f.Blocks), PC: pc, defs: map[int]*Value{}, incomplete: map[int]*Value{}}
	f.Blocks = append(f.Blocks, b)
	return b
}

func (f *Func) newValue(b *Block, op IROp, t Type, args ...*Value) *Value {
	v := &Value{ID: f.nextID, Op: op, Type: t, Args: args, Block: b, Reg: -1, PC: -1}
	f.nextID++
	return v
}

// String prints the IR.
func (f *Func) String() string {
	var sb strings.Builder
	for _, b := range f.Blocks {
		fmt.Fprintf(&sb, "b%d (pc %d", b.ID, b.PC)
		if b.Header {
			sb.WriteString(", header")
		}
		if b.Latch {
			sb.WriteString(", latch")
		}
		sb.WriteString(") preds:")
		for _, p := range b.Preds {
			fmt.Fprintf(&sb, " b%d", p.ID)
		}
		sb.WriteString(" succs:")
		for _, s := range b.Succs {
			fmt.Fprintf(&sb, " b%d", s.ID)
		}
		sb.WriteString("\n")
		for _, v := range b.Vals {
			sb.WriteString("  ")
			sb.WriteString(v.String())
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func (v *Value) String() string {
	var sb strings.Builder
	if v.Type != TNone {
		fmt.Fprintf(&sb, "v%d:%s = ", v.ID, v.Type)
	}
	sb.WriteString(v.Op.String())
	for _, a := range v.Args {
		if a == nil {
			sb.WriteString(" nil")
		} else {
			fmt.Fprintf(&sb, " v%d", a.ID)
		}
	}
	switch v.Op {
	case OpConstI, OpLoadSlot, OpEnv, OpCall, OpNewLit, OpTABase, OpTALen, OpLoadTA, OpStoreTA, OpICGuard, OpCalleeGuard, OpShl, OpShr, OpUShr,
		OpLoadEnvI, OpLoadEnvD, OpLoadEnvObj, OpLoadEnvBox, OpStoreEnvI, OpStoreEnvD, OpStoreEnvObj, OpStoreEnvBox:
		fmt.Fprintf(&sb, " imm=%d", v.Imm)
	}
	switch v.Op {
	case OpConstD, OpConstBox, OpCmpBoxK, OpGuardSlotK, OpICGuard, OpCall, OpCalleeGuard, OpCalleeIs, OpLoadPropI, OpLoadPropD, OpLoadPropObj, OpLoadPropBox,
		OpStorePropI, OpStorePropD, OpStorePropObj, OpStorePropBox, OpStoreBox:
		fmt.Fprintf(&sb, " bits=%#x", v.Bits)
	}
	switch v.Op {
	case OpCmpI, OpCmpD, OpCmpObj, OpCmpBoxK:
		fmt.Fprintf(&sb, " %s", v.Cond)
	}
	if v.Op == OpICGuard && v.prop != 0 {
		fmt.Fprintf(&sb, " p%d", v.prop)
	}
	if v.Reg >= 0 {
		fmt.Fprintf(&sb, " r%d", v.Reg)
	}
	if v.trunc {
		sb.WriteString(" trunc")
	}
	switch v.loc.kind {
	case locGPR:
		fmt.Fprintf(&sb, " @g%d", v.loc.reg)
	case locFPR:
		fmt.Fprintf(&sb, " @x%d", v.loc.reg)
	case locScratch:
		fmt.Fprintf(&sb, " @s%d", v.loc.slot)
	}
	if v.Op == OpExit || v.Guarded {
		fmt.Fprintf(&sb, " pc=%d %s", v.PC, v.Reason)
		if v.Entry {
			sb.WriteString(" entry")
		}
		if len(v.Writes) > 0 {
			sb.WriteString(" writes[")
			for i, w := range v.Writes {
				if i > 0 {
					sb.WriteString(" ")
				}
				fmt.Fprintf(&sb, "r%d=v%d", w.Reg, w.Val.ID)
			}
			sb.WriteString("]")
		}
	}
	return sb.String()
}

// --- SSA construction (Braun et al., "Simple and Efficient Construction
// of Static Single Assignment Form"). Each block keeps the current
// definition of every register; reads of registers not defined in a block
// reach up through the predecessors, placing parameters at joins and at
// loop headers (whose back edges are not known until the block is sealed).

// writeVar records v as the current definition of reg in b.
func (f *Func) writeVar(b *Block, reg int, v *Value) {
	b.defs[reg] = v
}

// readVar returns the current definition of reg at the end of b, which
// entry supplies for registers no block defines.
func (f *Func) readVar(b *Block, reg int, entry func(reg int) *Value) *Value {
	if v, ok := b.defs[reg]; ok {
		return v
	}
	return f.readVarRec(b, reg, entry)
}

// readVarRec reads reg at the end of b, which does not define it. It
// goes up the chain of sealed blocks of one predecessor each (iteratively)
// to a definition, an unsealed block (a parameter to complete when it is
// sealed), the entry or a join (a parameter of the join's predecessors'
// definitions), and records the result in every block of the chain.
//
// A chain that comes back to a block of its own is a cycle the entry does
// not reach (build prunes unreachable blocks before sealing them), and a
// nesting of joins deeper than there are blocks is one too: either is a
// compiler bug, which panics (errSSAWalk) instead of overflowing the
// stack, so that it costs the loop its region (the engine recovers the
// panic; MOEJS_JIT_STRICT reports it), never the process.
func (f *Func) readVarRec(b *Block, reg int, entry func(reg int) *Value) *Value {
	start := b
	for steps := 0; b.sealed && len(b.Preds) == 1; steps++ {
		p := b.Preds[0]
		if v, ok := p.defs[reg]; ok {
			f.writeChain(start, p, reg, v)
			return v
		}
		if steps > len(f.Blocks) {
			panic(fmt.Errorf("%w: reading r%d at b%d walks a cycle of blocks of one predecessor", errSSAWalk, reg, start.ID))
		}
		b = p
	}
	var v *Value
	switch {
	case !b.sealed:
		v = f.newParam(b, reg)
		b.incomplete[reg] = v
	case len(b.Preds) == 0:
		v = entry(reg)
	default:
		if f.readDepth++; f.readDepth > len(f.Blocks)+8 {
			panic(fmt.Errorf("%w: reading r%d at b%d nests %d joins", errSSAWalk, reg, start.ID, f.readDepth))
		}
		v = f.newParam(b, reg)
		f.writeVar(b, reg, v)
		v = f.addParamOperands(v, reg, entry)
		f.readDepth--
	}
	f.writeVar(b, reg, v)
	f.writeChain(start, b, reg, v)
	return v
}

// writeChain records v as reg's definition in the blocks from b up the
// chain of single predecessors to stop, excluded.
func (f *Func) writeChain(b, stop *Block, reg int, v *Value) {
	for ; b != stop; b = b.Preds[0] {
		f.writeVar(b, reg, v)
	}
}

// errSSAWalk is the panic of a register read that walks a cycle of
// unreachable blocks or nests too deep (readVarRec).
var errSSAWalk = errors.New("jit/opt: SSA construction walks a cycle")

func (f *Func) newParam(b *Block, reg int) *Value {
	p := f.newValue(b, OpParam, TUnknown)
	if f.paramType != nil {
		p.Type = f.paramType(reg)
	}
	p.Reg = reg
	b.Params = append(b.Params, p)
	b.Vals = append([]*Value{p}, b.Vals...)
	return p
}

func (f *Func) addParamOperands(p *Value, reg int, entry func(reg int) *Value) *Value {
	for _, pred := range p.Block.Preds {
		p.Args = append(p.Args, f.readVar(pred, reg, entry))
	}
	if p.Block.joinTypes {
		t := TUnknown
		for _, a := range p.Args {
			if a != p {
				t = join(t, a.Type)
			}
		}
		if t == TUnknown || t == TNone || t == TPtr {
			t = TAny
		}
		p.Type = t
	}
	return f.tryRemoveTrivial(p)
}

// tryRemoveTrivial replaces a parameter whose operands are all the same
// value (or itself) by that value.
func (f *Func) tryRemoveTrivial(p *Value) *Value {
	var same *Value
	for _, a := range p.Args {
		if a == same || a == p {
			continue
		}
		if same != nil {
			return p
		}
		same = a
	}
	if same == nil {
		return p // unreachable or self-referential only: keep it
	}
	if same.Type != p.Type {
		return p // kept: the edge converts its argument to the parameter's type
	}
	f.replaceUses(p, same)
	return same
}

// replaceUses rewrites every use of old to nw and removes old.
func (f *Func) replaceUses(old, nw *Value) {
	var users []*Value
	for _, b := range f.Blocks {
		for _, v := range b.Vals {
			used := false
			for i, a := range v.Args {
				if a == old {
					v.Args[i] = nw
					used = true
				}
			}
			if used && v.Op == OpParam && v != old && v != nw {
				users = append(users, v)
			}
			for i := range v.Writes {
				if v.Writes[i].Val == old {
					v.Writes[i].Val = nw
				}
			}
			if v.replaces == old {
				v.replaces = nw
			}
		}
		for r, d := range b.defs {
			if d == old {
				b.defs[r] = nw
			}
		}
		b.Vals = removeValue(b.Vals, old)
		b.Params = removeValue(b.Params, old)
	}
	// A parameter that used old may have become trivial. Only a complete
	// one is retried: a parameter whose operands addParamOperands is still
	// reading (up the stack: reading one of them placed and simplified the
	// parameter being replaced) is not trivial for the operands it lacks;
	// dropping it there left its block's later reads with a value no block
	// defines.
	for _, p := range users {
		if len(p.Args) == len(p.Block.Preds) && hasValue(p.Block.Params, p) {
			f.tryRemoveTrivial(p)
		}
	}
}

func hasValue(vs []*Value, v *Value) bool {
	for _, x := range vs {
		if x == v {
			return true
		}
	}
	return false
}

func removeValue(vs []*Value, v *Value) []*Value {
	for i, x := range vs {
		if x == v {
			return append(vs[:i:i], vs[i+1:]...)
		}
	}
	return vs
}

// seal marks that every predecessor of b is known and completes its
// parameters.
func (f *Func) seal(b *Block, entry func(reg int) *Value) {
	if b.sealed {
		return
	}
	b.sealed = true
	for reg, p := range b.incomplete {
		f.addParamOperands(p, reg, entry)
	}
	b.incomplete = nil
}

func addEdge(from, to *Block) {
	from.Succs = append(from.Succs, to)
	to.Preds = append(to.Preds, from)
}

// pruneUnreachable drops the blocks the entry does not reach, with their
// edges into the blocks it does reach and those edges' parameter operands.
// Blocks are lowered in pc order, every one of them: a loop of the region
// whose header lowers as an exit (a for-in's ForInNext) leaves its body
// without a predecessor, while the body's own exits from the loop (a
// break) still join the code after it. Allocation and the emitter then
// never see code no path runs, nor values only it defines.
func (f *Func) pruneUnreachable() {
	reach := f.reachable()
	if len(reach) == len(f.Blocks) {
		return
	}
	kept := f.Blocks[:0]
	for _, blk := range f.Blocks {
		if !reach[blk] {
			continue
		}
		kept = append(kept, blk)
		n := 0
		for _, p := range blk.Preds {
			if reach[p] {
				n++
			}
		}
		if n == len(blk.Preds) {
			continue
		}
		for _, prm := range blk.Params {
			if len(prm.Args) != len(blk.Preds) {
				continue // verify reports it
			}
			args := make([]*Value, 0, n)
			for i, p := range blk.Preds {
				if reach[p] {
					args = append(args, prm.Args[i])
				}
			}
			prm.Args = args
		}
		preds := make([]*Block, 0, n)
		for _, p := range blk.Preds {
			if reach[p] {
				preds = append(preds, p)
			}
		}
		blk.Preds = preds
	}
	for i := len(kept); i < len(f.Blocks); i++ {
		f.Blocks[i] = nil
	}
	f.Blocks = kept
}

// reachable returns the blocks the entry reaches.
func (f *Func) reachable() map[*Block]bool {
	reach := map[*Block]bool{f.Entry: true}
	stack := []*Block{f.Entry}
	for len(stack) > 0 {
		blk := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, s := range blk.Succs {
			if !reach[s] {
				reach[s] = true
				stack = append(stack, s)
			}
		}
	}
	return reach
}

// verifyIR makes every compile verify its IR (the package's tests set it).
var verifyIR = false

// verify reports how f is not well formed: a block the entry does not
// reach, edges that do not match both ways, a parameter without one
// operand per predecessor, a value outside its block's list, an operand
// or a write-back of a value no block of f defines.
func (f *Func) verify() error {
	reach := f.reachable()
	in := map[*Block]bool{}
	defined := map[*Value]bool{}
	for _, blk := range f.Blocks {
		in[blk] = true
		for _, v := range blk.Vals {
			defined[v] = true
		}
	}
	if !in[f.Entry] {
		return fmt.Errorf("the entry b%d is not a block of the function", f.Entry.ID)
	}
	count := func(bs []*Block, x *Block) int {
		n := 0
		for _, b := range bs {
			if b == x {
				n++
			}
		}
		return n
	}
	for _, blk := range f.Blocks {
		if !reach[blk] {
			return fmt.Errorf("b%d (pc %d) is not reached from the entry", blk.ID, blk.PC)
		}
		for _, s := range blk.Succs {
			if !in[s] {
				return fmt.Errorf("b%d's successor b%d is not a block of the function", blk.ID, s.ID)
			}
			if count(blk.Succs, s) != count(s.Preds, blk) {
				return fmt.Errorf("the edge b%d -> b%d is not among b%d's predecessors", blk.ID, s.ID, s.ID)
			}
		}
		for _, p := range blk.Preds {
			if !in[p] {
				return fmt.Errorf("b%d's predecessor b%d is not a block of the function", blk.ID, p.ID)
			}
			if count(blk.Preds, p) != count(p.Succs, blk) {
				return fmt.Errorf("the edge b%d -> b%d is not among b%d's successors", p.ID, blk.ID, p.ID)
			}
		}
		for _, prm := range blk.Params {
			if prm.Block != blk || !defined[prm] {
				return fmt.Errorf("b%d's parameter v%d is not in its values", blk.ID, prm.ID)
			}
			if len(prm.Args) != len(blk.Preds) {
				return fmt.Errorf("b%d's parameter v%d has %d operands for %d predecessors", blk.ID, prm.ID, len(prm.Args), len(blk.Preds))
			}
		}
		for _, v := range blk.Vals {
			if v.Block != blk {
				return fmt.Errorf("v%d is in b%d's values but names b%d", v.ID, blk.ID, v.Block.ID)
			}
			for _, a := range v.Args {
				if a != nil && !defined[a] {
					return fmt.Errorf("v%d (%s) in b%d reads v%d, which no block defines", v.ID, v.Op, blk.ID, a.ID)
				}
			}
			for _, w := range v.Writes {
				if w.Val != nil && !defined[w.Val] {
					return fmt.Errorf("v%d (%s) in b%d writes back v%d (r%d), which no block defines", v.ID, v.Op, blk.ID, w.Val.ID, w.Reg)
				}
			}
		}
	}
	return nil
}

// mustVerify panics when f is not well formed (Options.Verify).
func (f *Func) mustVerify(when string) {
	if err := f.verify(); err != nil {
		panic(fmt.Sprintf("jit/opt: invalid IR (%s): %v\n%s", when, err, f))
	}
}
