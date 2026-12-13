package engine

import "math/bits"

// DeleteGlobal removes a host realm's global binding, including a pending lazy
// binding or a non-configurable intrinsic. It does not mutate shared intrinsics
// and must be called on the realm's owner goroutine, before running user code.
//
// Caveats:
//   - Bare references to undefined, NaN, and Infinity are constant-folded by
//     the compiler, so deleting them only affects dynamic lookups (such as
//     globalThis.NaN or "NaN" in globalThis).
//   - Global lexical declarations (let, const, class in globalLex) are
//     unaffected.
//   - Deleting more than 8 already-materialized (eager) globals transitions
//     the global object from shape mode to dictionary mode.
func (r *Realm) DeleteGlobal(name string) {
	if r.buildingShared {
		panic("engine: cannot delete a global from the shared template")
	}
	g := r.Global
	g.mustBeMutable()
	key := r.KeyFromGoString(name)
	if i := r.coldGlobalIndex(key); i >= 0 {
		r.coldGlobals &^= 1 << i
		if i >= firstLateGlobal {
			r.shapeState().deletedColdGlobals |= 1 << i
		}
	}
	if lp, ok := extDataOk(g, kindLazyProps); ok {
		if i := lp.find(key); i >= 0 {
			lp.defs[i].init, lp.defs[i].batch = nil, nil
			if lp.index != nil {
				delete(lp.index, key)
			}
			if !lp.anyPending() {
				clear(lp.defs)
				lp.defs, lp.index = lp.defs[:0], nil
			}
		}
	}
	if g.flags&flagHasLazy != 0 && r.coldGlobals == 0 {
		if lp, ok := extDataOk(g, kindLazyProps); !ok || (lp.install == nil && !lp.anyPending()) {
			g.flags &^= flagHasLazy
			g.clearPayload()
		}
	}
	if key.IsIndex() {
		if _, ok := g.lookupIndex(key.Index()); !ok {
			return
		}
		g.removeIndex(r, key.Index())
		return
	}
	if _, _, ok := g.lookupNamed(key); !ok {
		return
	}
	g.removeNamed(r, key)
}

// lookupExistingKey returns the PropertyKey for name if it is a canonical array
// index or its string atom already exists in the static, per-realm, or
// process-wide intern tables, without mutating any table.
func (r *Realm) lookupExistingKey(name string) (PropertyKey, bool) {
	if i, ok := parseArrayIndex(name); ok {
		return IndexKey(i), true
	}
	if a, ok := staticAtoms[name]; ok {
		return StringKey(a), true
	}
	if a, ok := r.internCacheASCII[name]; ok {
		return StringKey(a), true
	}
	if isASCII(name) {
		if a := globalInternASCII.lookup(name); a != nil {
			return StringKey(a), true
		}
		return PropertyKey{}, false
	}
	var buf [64]uint16
	u := appendUTF16(buf[:0], name)
	if a := globalInternUTF16.lookupUnits(u, globalInternUTF16.hashUnits(u)); a != nil {
		return StringKey(a), true
	}
	return PropertyKey{}, false
}

// HasGlobal reports whether the realm's global object has an own binding for
// name, including pending cold built-ins and host lazy properties, without
// triggering lazy initializers or invoking accessors. Call it on the realm's
// owner goroutine.
func (r *Realm) HasGlobal(name string) bool {
	key, ok := r.lookupExistingKey(name)
	if !ok {
		return false
	}
	g := r.Global
	if key.IsIndex() {
		if _, ok := g.lookupIndex(key.Index()); ok {
			return true
		}
		if lp, ok := extDataOk(g, kindLazyProps); ok && lp.find(key) >= 0 {
			return true
		}
		return false
	}
	if r.coldGlobalIndex(key) >= 0 {
		return true
	}
	if _, _, ok := g.lookupNamed(key); ok {
		return true
	}
	if lp, ok := extDataOk(g, kindLazyProps); ok && lp.find(key) >= 0 {
		return true
	}
	return false
}

// GlobalNames returns the names of the realm's own global bindings (index keys,
// materialized string keys, pending cold built-ins, and pending host lazy
// properties) without triggering lazy initializers or invoking accessors.
// Symbol and private keys are excluded. Call it on the realm's owner goroutine.
func (r *Realm) GlobalNames() []string {
	g := r.Global
	n := bits.OnesCount32(r.coldGlobals)
	if g.flags&flagDict == 0 {
		n += int(g.shape.count)
	} else {
		n += g.dictTable().namedCount()
	}
	hasIndex := g.elemLen() > 0 || (g.dictTable() != nil && len(g.dictTable().sparse) > 0)
	if hasIndex {
		n += g.elemLen()
		if g.dictTable() != nil {
			n += len(g.dictTable().sparse)
		}
	}
	lp, hasLazy := extDataOk(g, kindLazyProps)
	if hasLazy {
		n += len(lp.defs)
	}
	names := make([]string, 0, n)
	if hasIndex {
		for _, key := range g.appendIndexKeys(nil) {
			names = append(names, key.GoString())
		}
	}
	if g.flags&flagDict == 0 {
		for _, p := range g.shape.Props() {
			if p.key.IsString() && !p.key.IsPrivate() {
				names = append(names, p.key.String().GoString())
			}
		}
	} else {
		for i := range g.dictTable().entries {
			e := &g.dictTable().entries[i]
			if e.live() && e.key.IsString() && !e.key.IsPrivate() {
				names = append(names, e.key.String().GoString())
			}
		}
	}
	for i, key := range coldGlobalKeys {
		if r.coldGlobals&(1<<i) != 0 {
			names = append(names, key.String().GoString())
		}
	}
	if hasLazy {
		for i := range lp.defs {
			d := &lp.defs[i]
			if !d.pending() || d.key.IsSymbol() || d.key.IsPrivate() {
				continue
			}
			if d.key.IsIndex() {
				if _, ok := g.lookupIndex(d.key.Index()); ok {
					continue
				}
				names = append(names, d.key.GoString())
				continue
			}
			if r.coldGlobalIndex(d.key) >= 0 {
				continue
			}
			if _, _, ok := g.lookupNamed(d.key); ok {
				continue
			}
			names = append(names, d.key.String().GoString())
		}
	}
	return names
}
