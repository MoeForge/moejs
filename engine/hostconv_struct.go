package engine

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
)

// Plain-scalar structs (and non-nil pointers to them) otherwise encode to JSON
// and parse back on every FromGo call. Cache a conservative field plan per
// struct type and build the ordinary object snapshot directly, sharing
// immutable Go string contents; all other types keep the JSON round trip and
// its method semantics.

var (
	fromGoJSONNumberType = reflect.TypeFor[json.Number]()
	fromGoIsZeroerType   = reflect.TypeFor[interface{ IsZero() bool }]()
)

type hostScalarKind uint8

const (
	hostScalarString hostScalarKind = iota
	hostScalarBool
	hostScalarInt
	hostScalarUint
	hostScalarFloat
)

type hostStructField struct {
	name      string
	index     int   // direct field index when path == nil
	path      []int // multi-step index path for promoted embedded value struct fields
	kind      hostScalarKind
	omitEmpty bool
	omitZero  bool
	isIndex   bool
	idx       uint32 // precomputed canonical array index when isIndex is true
}

type hostStructPlan struct {
	fields     []hostStructField
	ok         bool
	noExported bool // true when t.NumField() > 0 && !jsonHasFields(t, 0)
	hasOmit    bool
	hasFloat   bool
	namedCount int // number of non-index fields in fields
}

var hostStructPlans sync.Map // reflect.Type -> *hostStructPlan

func hostStructPlanOf(t reflect.Type) *hostStructPlan {
	if cached, ok := hostStructPlans.Load(t); ok {
		return cached.(*hostStructPlan)
	}
	return loadHostStructPlan(t)
}

//go:noinline
func loadHostStructPlan(t reflect.Type) *hostStructPlan {
	plan := planHostStruct(t)
	actual, _ := hostStructPlans.LoadOrStore(t, plan)
	return actual.(*hostStructPlan)
}

func hostScalarKindOf(k reflect.Kind) (hostScalarKind, bool) {
	switch k {
	case reflect.String:
		return hostScalarString, true
	case reflect.Bool:
		return hostScalarBool, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return hostScalarInt, true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return hostScalarUint, true
	case reflect.Float64:
		return hostScalarFloat, true
	default:
		// Reject float32 (json.Marshal writes shortest float32 decimal, e.g.
		// float32(0.1) -> "0.1" -> float64(0.1), not float64(float32(0.1)))
		// and all non-scalar kinds.
		return 0, false
	}
}

func planHostStruct(t reflect.Type) *hostStructPlan {
	plan := &hostStructPlan{}
	if t.NumField() > 0 && !jsonHasFields(t, 0) {
		plan.noExported = true
		return plan
	}
	// Reject if t or *t implements json.Marshaler / encoding.TextMarshaler.
	// Checking *t also covers named pointer types (type P *S) where P has no
	// methods itself, while json.Marshal invokes (*S)'s methods after deref.
	pt := reflect.PointerTo(t)
	if t.Implements(fromGoMarshalerType) || t.Implements(fromGoTextMarshalerType) ||
		pt.Implements(fromGoMarshalerType) || pt.Implements(fromGoTextMarshalerType) {
		return plan
	}

	type candField struct {
		name      string
		index     []int
		typ       reflect.Type
		tagged    bool
		omitEmpty bool
		omitZero  bool
	}
	type embedLevel struct {
		typ   reflect.Type
		index []int
	}

	var cands []candField
	var level []embedLevel
	next := []embedLevel{{typ: t}}
	count := map[reflect.Type]int{}
	visited := map[reflect.Type]bool{}

	for len(next) > 0 {
		level, next = next, level[:0]
		nextCount := map[reflect.Type]int{}
		for _, e := range level {
			if visited[e.typ] {
				continue
			}
			visited[e.typ] = true
			depth := len(e.index)
			for i := range e.typ.NumField() {
				sf := e.typ.Field(i)
				if sf.Anonymous {
					et := sf.Type
					if et.Kind() == reflect.Pointer {
						et = et.Elem()
					}
					if !sf.IsExported() && et.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, opts, _ := cutTag(tag)
				if name != "" && (!jsonValidTag(name) || !utf8.ValidString(name)) {
					return plan
				}
				omitEmpty, omitZero := false, false
				for rest := opts; rest != ""; {
					var opt string
					opt, rest, _ = cutTag(rest)
					switch opt {
					case "":
					case "omitempty":
						omitEmpty = true
					case "omitzero":
						omitZero = true
					default:
						// Reject ",string" and unknown/future tag options.
						return plan
					}
				}

				idx := make([]int, depth+1)
				copy(idx, e.index)
				idx[depth] = i

				ft := sf.Type
				if sf.Anonymous && name == "" {
					if ft.Kind() == reflect.Pointer {
						// Reject pointer-embedded structs to avoid nil embedded
						// pointer dereferencing and method subtlety.
						return plan
					}
					if ft.Kind() == reflect.Struct {
						if opts != "" {
							return plan
						}
						fpt := reflect.PointerTo(ft)
						if ft.Implements(fromGoMarshalerType) || ft.Implements(fromGoTextMarshalerType) ||
							fpt.Implements(fromGoMarshalerType) || fpt.Implements(fromGoTextMarshalerType) {
							return plan
						}
						nextCount[ft]++
						if nextCount[ft] == 1 {
							next = append(next, embedLevel{typ: ft, index: idx})
						}
						continue
					}
				}

				tagged := name != ""
				if !tagged {
					name = sf.Name
					if !utf8.ValidString(name) {
						return plan
					}
				}
				f := candField{
					name:      name,
					index:     idx,
					typ:       ft,
					tagged:    tagged,
					omitEmpty: omitEmpty,
					omitZero:  omitZero,
				}
				cands = append(cands, f)
				if count[e.typ] > 1 {
					// Same embedded struct appeared multiple times at this level:
					// duplicate so conflict resolution cancels its fields.
					cands = append(cands, f)
				}
			}
		}
		count = nextCount
	}

	// Resolve field conflicts identically to encoding/json and moego/json:
	// shallowest depth wins; at equal depth a single tagged field wins;
	// otherwise all colliding fields cancel out.
	slices.SortStableFunc(cands, func(a, b candField) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		if len(a.index) != len(b.index) {
			return len(a.index) - len(b.index)
		}
		if a.tagged != b.tagged {
			if a.tagged {
				return -1
			}
			return 1
		}
		return slices.Compare(a.index, b.index)
	})
	out := cands[:0]
	for i := 0; i < len(cands); {
		j := i + 1
		for j < len(cands) && cands[j].name == cands[i].name {
			j++
		}
		if j-i == 1 || len(cands[i].index) != len(cands[i+1].index) || cands[i].tagged != cands[i+1].tagged {
			out = append(out, cands[i])
		}
		i = j
	}
	slices.SortStableFunc(out, func(a, b candField) int { return slices.Compare(a.index, b.index) })

	fields := make([]hostStructField, 0, len(out))
	for _, f := range out {
		ft := f.typ
		fpt := reflect.PointerTo(ft)
		if ft == fromGoJSONNumberType ||
			ft.Implements(fromGoMarshalerType) || ft.Implements(fromGoTextMarshalerType) ||
			fpt.Implements(fromGoMarshalerType) || fpt.Implements(fromGoTextMarshalerType) {
			return plan
		}
		if f.omitZero && (ft.Implements(fromGoIsZeroerType) || fpt.Implements(fromGoIsZeroerType)) {
			return plan
		}
		kind, ok := hostScalarKindOf(ft.Kind())
		if !ok {
			return plan
		}
		hf := hostStructField{
			name:      f.name,
			kind:      kind,
			omitEmpty: f.omitEmpty,
			omitZero:  f.omitZero,
		}
		if len(f.index) == 1 {
			hf.index = f.index[0]
		} else {
			hf.path = f.index
		}
		if idx, isIdx := parseArrayIndex(f.name); isIdx {
			hf.isIndex = true
			hf.idx = idx
		} else {
			plan.namedCount++
		}
		if f.omitEmpty || f.omitZero {
			plan.hasOmit = true
		}
		if kind == hostScalarFloat {
			plan.hasFloat = true
		}
		fields = append(fields, hf)
	}
	plan.fields = fields
	plan.ok = true
	return plan
}

func hostStructFieldValue(rv reflect.Value, f *hostStructField) reflect.Value {
	if f.path == nil {
		return rv.Field(f.index)
	}
	return rv.FieldByIndex(f.path)
}

func hostScalarIsZero(rv reflect.Value, f *hostStructField) bool {
	fv := hostStructFieldValue(rv, f)
	switch f.kind {
	case hostScalarString:
		return fv.Len() == 0
	case hostScalarBool:
		return !fv.Bool()
	case hostScalarInt:
		return fv.Int() == 0
	case hostScalarUint:
		return fv.Uint() == 0
	default:
		return fv.Float() == 0
	}
}

func (r *Realm) fromGoScalarStruct(rv reflect.Value, plan *hostStructPlan) (Value, bool) {
	fields := plan.fields
	if len(fields) == 0 {
		return ObjectValue(r.NewObject()), true
	}

	active := len(fields)
	named := plan.namedCount
	var omitMask uint64

	if plan.hasOmit || plan.hasFloat {
		for i := range fields {
			f := &fields[i]
			if f.kind == hostScalarFloat {
				fv := hostStructFieldValue(rv, f).Float()
				if math.IsNaN(fv) || math.IsInf(fv, 0) {
					return Undefined(), false
				}
				if fv == 0 {
					if f.omitZero && !f.omitEmpty && math.Signbit(fv) {
						return Undefined(), false
					}
					if f.omitEmpty || f.omitZero {
						active--
						if !f.isIndex {
							named--
						}
						if i < 64 {
							omitMask |= 1 << i
						}
					}
				}
				continue
			}
			if (f.omitEmpty || f.omitZero) && hostScalarIsZero(rv, f) {
				active--
				if !f.isIndex {
					named--
				}
				if i < 64 {
					omitMask |= 1 << i
				}
			}
		}
		if active == 0 {
			return ObjectValue(r.NewObject()), true
		}
	}

	// Like parseQuiet, construction keeps the result only in Go until it
	// returns. Delay heap measurements so partially built objects stay counted.
	m := r.mem()
	if m != nil {
		m.holding++
	}
	var o *Object
	if named == 0 {
		o = r.NewObject()
	} else {
		o = r.NewObjectCap(min(named, maxShapeProps))
	}
	for i := range fields {
		if i < 64 && omitMask&(1<<i) != 0 {
			continue
		}
		f := &fields[i]
		fv := hostStructFieldValue(rv, f)
		var val Value
		switch f.kind {
		case hostScalarString:
			text := fv.String()
			if i >= 64 && (f.omitEmpty || f.omitZero) && text == "" {
				continue
			}
			if text == "" {
				val = StringValue(emptyString)
			} else {
				s := FromHostString(text)
				if s.isLazy() {
					// An ASCII lazy string shares text as its units (lazyDecodedSize
					// covers only the decoded header), so charge text's bytes to match
					// memlive.go. A wide lazy string decodes to UTF-16, whose full
					// 2*s.n storage accountLazy already charges.
					if !s.lazyWide() {
						r.charge(len(text))
					}
					r.accountLazy(s)
				} else {
					r.chargeGoString(s)
				}
				val = StringValue(s)
			}
		case hostScalarBool:
			b := fv.Bool()
			if i >= 64 && (f.omitEmpty || f.omitZero) && !b {
				continue
			}
			val = Bool(b)
		case hostScalarInt:
			n := fv.Int()
			if i >= 64 && (f.omitEmpty || f.omitZero) && n == 0 {
				continue
			}
			val = Int64Value(n)
		case hostScalarUint:
			u := fv.Uint()
			if i >= 64 && (f.omitEmpty || f.omitZero) && u == 0 {
				continue
			}
			val = NumberValue(float64(u))
		case hostScalarFloat:
			fl := fv.Float()
			if i >= 64 && (f.omitEmpty || f.omitZero) && fl == 0 {
				continue
			}
			val = NumberValue(fl)
		}
		var k PropertyKey
		if f.isIndex {
			k = IndexKey(f.idx)
		} else {
			k = StringKey(r.InternGoString(f.name))
		}
		o.DefineOwnDataFast(r, k, val, attrDefault)
	}
	if m != nil {
		m.holding--
	}
	return ObjectValue(o), true
}
