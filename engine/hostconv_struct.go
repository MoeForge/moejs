package engine

import (
	"reflect"
	"sync"
	"unicode/utf8"
)

// String-only document structs otherwise encode and parse their entire text on
// every FromGo call. Cache a conservative field plan and snapshot their strings
// directly; all other types keep the JSON round trip and its method semantics.
type hostStringField struct {
	name      string
	index     int
	omitEmpty bool
}

type hostStringStruct struct {
	fields []hostStringField
	ok     bool
}

var hostStringStructs sync.Map // reflect.Type -> *hostStringStruct

func hostStringStructOf(t reflect.Type) *hostStringStruct {
	if cached, ok := hostStringStructs.Load(t); ok {
		return cached.(*hostStringStruct)
	}
	plan := planHostStringStruct(t)
	actual, _ := hostStringStructs.LoadOrStore(t, plan)
	return actual.(*hostStringStruct)
}

func planHostStringStruct(t reflect.Type) *hostStringStruct {
	plan := &hostStringStruct{}
	byName, _ := jsonStructFields(t)
	if byName == nil {
		return plan
	}
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() || sf.Tag.Get("json") == "-" {
			continue
		}
		name, opts, _ := cutTag(sf.Tag.Get("json"))
		if name == "" {
			name = sf.Name
		}
		if index, ok := byName[name]; !ok || index != i {
			continue
		}
		ft := sf.Type
		pt := reflect.PointerTo(ft)
		if ft.Kind() != reflect.String || ft.Implements(fromGoMarshalerType) || ft.Implements(fromGoTextMarshalerType) || pt.Implements(fromGoMarshalerType) || pt.Implements(fromGoTextMarshalerType) || !utf8.ValidString(name) {
			return plan
		}
		omit := false
		for opts != "" {
			var option string
			option, opts, _ = cutTag(opts)
			switch option {
			case "":
			case "omitempty":
				omit = true
			default:
				return plan
			}
		}
		plan.fields = append(plan.fields, hostStringField{name: name, index: i, omitEmpty: omit})
	}
	plan.ok = true
	return plan
}

func (r *Realm) fromGoStringStruct(rv reflect.Value) (Value, bool) {
	plan := hostStringStructOf(rv.Type())
	if !plan.ok {
		return Undefined(), false
	}
	// Like parseQuiet, construction keeps the result only in Go until it
	// returns. Delay heap measurements so partially built objects stay counted.
	if m := r.mem(); m != nil {
		m.holding++
		defer func() { m.holding-- }()
	}
	n := len(plan.fields)
	for _, field := range plan.fields {
		if field.omitEmpty && rv.Field(field.index).Len() == 0 {
			n--
		}
	}
	o := r.NewObjectCap(n)
	for _, field := range plan.fields {
		text := rv.Field(field.index).String()
		if field.omitEmpty && text == "" {
			continue
		}
		s := FromHostString(text)
		if s.isLazy() {
			// No host container or JSON text root accounts for these source
			// bytes. Retaining them must count even before lazy decoding.
			r.charge(len(text))
			r.accountLazy(s)
		} else {
			r.chargeGoString(s)
		}
		o.DefineOwnDataFast(r, r.KeyFromGoString(field.name), StringValue(s), attrDefault)
	}
	return ObjectValue(o), true
}
