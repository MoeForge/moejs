//go:build moejs_jit && (amd64 || arm64)

package engine

import "unsafe"

// jitRegExpSubject is initRegExpSubject's native-matcher case for a flat,
// non-empty ASCII subject, inlined at the call sites whose sub is a fresh
// zero reSubject in the caller's frame: it stores only the fields that
// are not zero, straight into that frame, and reports false (sub
// untouched) for every other case, which initRegExpSubject then makes.
//
// Why: a reSubject literal of more than four fields is copied from a
// 112-byte rodata template through a stack temporary, and that copy's
// store-forwarding cost RegExp 2-3 % of its cycles (in mispredicts, at
// equal instructions) whenever the JIT's files moved the template into a
// bad phase mod 64 (initRegExpSubject). The zero-then-
// fields rewrite there removed the template but added ~0.9 % instructions
// (a call, wbZero and the field stores into *sub); here the caller's
// zero sub needs neither the clearing nor the call. Only callers that
// declared sub just before may use it.
func jitRegExpSubject(sub *reSubject, s *String, c *compiledRegExp) bool {
	fp := c.fast.Load()
	if s.kind != strASCII || s.n == 0 || fp == nil || fp.nat == nil || int(s.n) > fp.nat.maxLen {
		return false
	}
	sub.s = s
	sub.text = unsafe.Slice(unsafe.StringData(s.s), len(s.s)) // asciiBytes, inlined within budget
	sub.ascii = true
	sub.unicode = c.flags.unicode
	sub.nat = true
	return true
}
