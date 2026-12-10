package engine

// DeleteGlobal removes a host realm's global binding, including a pending lazy
// binding or a non-configurable intrinsic. It does not mutate shared intrinsics
// and must be called on the realm's owner goroutine, before running user code.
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

// GlobalBindings snapshots named global availability without resolving lazy
// properties or invoking accessors. Pending bindings count as available;
// initialized null/undefined values do not. Call it on the realm owner goroutine.
func (r *Realm) GlobalBindings() map[string]bool {
	g := r.Global
	bindings := make(map[string]bool)
	for _, key := range g.appendNamedKeys(nil, true) {
		value, attrs, _ := g.lookupNamed(key)
		bindings[key.String().GoString()] = attrs&attrAccessor != 0 || !value.IsUndefined() && !value.IsNull()
	}
	for i, key := range coldGlobalKeys {
		if r.coldGlobals&(1<<i) != 0 {
			bindings[key.String().GoString()] = true
		}
	}
	if pending, ok := extDataOk(g, kindLazyProps); ok {
		for _, property := range pending.defs {
			if property.pending() && property.key.IsString() {
				bindings[property.key.String().GoString()] = true
			}
		}
	}
	return bindings
}
