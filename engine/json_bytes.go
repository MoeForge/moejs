package engine

import (
	"strings"
	"unicode/utf8"
	"unsafe"
)

// JSONParseBytes borrows b only while parsing. Numbers and syntax never
// leave the parser. Interning an ASCII key clones a new atom's bytes and
// uses the atom's own string as the cache key (internASCII). All other
// strings, including non-ASCII and escaped keys, go through keepPlain or
// keepLazy before they can reach a value, the short cache or a decoder.
func (r *Realm) JSONParseBytes(b []byte) (Value, error) {
	if r.mem() != nil {
		if err := r.CheckInterrupt(); err != nil {
			return Undefined(), err
		}
	}
	src := unsafe.String(unsafe.SliceData(b), len(b))
	p := jsonParser{r: r, knownUTF8: true, mode: jsonCopy}
	v, err := p.parseText(src, nil)
	if p.copies != nil {
		p.copies.medium.finish()
		p.copies.largeText.finish()
	}
	if r.interrupted() {
		return Undefined(), r.interruptError()
	}
	return v, err
}

// position reports byte offsets in the UTF-8 text JSONParseGoString
// would parse. Each invalid byte expands to a three-byte U+FFFD. Only
// syntax errors need to inspect the preceding text.
func (p *jsonParser) position(i int) int {
	if p.mode&jsonCopy != 0 {
		return repairedLen(p.src[:i])
	}
	return i
}

func repairedLen(src string) int {
	n := len(src)
	for i, c := range src {
		if c == utf8.RuneError {
			if _, size := utf8.DecodeRuneInString(src[i:]); size == 1 {
				n += 2
			}
		}
	}
	return n
}

// Large keys are outside the bounded intern caches. On a miss the atom
// will own a copy even though no parsed string value needs these bytes.
func (p *jsonParser) longKey(name string) (PropertyKey, *Shape, error) {
	if a := staticAtoms[name]; a != nil {
		return StringKey(a), nil, nil
	}
	if a := globalInternASCII.lookup(name); a != nil {
		return StringKey(a), nil, nil
	}
	p.r.chargeString(len(name))
	if err := p.r.CheckInterrupt(); err != nil {
		return PropertyKey{}, nil, err
	}
	return StringKey(globalASCIIAtom(name)), nil, nil
}

// A large document can repeat long strings (tool output or the same
// image in several fields). Bound the cache independently of the number
// of literals. Use separate slots for long strings so short names in
// between do not evict them. Only owned, immutable values enter it.
type jsonCopies struct {
	small     [128]*String
	large     [64]*String
	medium    jsonBuffer
	largeText jsonBuffer
}

func (p *jsonParser) copySlot(text string) **String {
	if p.copies == nil {
		p.copies = new(jsonCopies)
		p.r.charge(int(unsafe.Sizeof(jsonCopies{})))
	}
	n := len(text)
	if n > jsonPackMax {
		return &p.copies.large[n%len(p.copies.large)]
	}
	return &p.copies.small[strHash64(text[:min(n, 16)])%128]
}

// Pack medium literals and short lazy sources into bounded chunks. A
// plain short literal already fits beside its String (newASCIIBuf).
// Larger strings keep independent storage, so retaining a small field
// never pins a large one. A chunk has one share root for MeasureLive.
const (
	jsonPackMax = 512
	jsonChunk   = 4096
)

type jsonBuffer struct {
	root *String
	buf  []byte
}

func (p *jsonParser) pack(text string) (string, *String) {
	c, size := &p.copies.medium, jsonChunk
	if len(text) > jsonPackMax {
		// Keep kilobyte-sized bodies out of the small values' chunks.
		// Near the end, allocate at most the remaining source length.
		c = &p.copies.largeText
		size = min(64<<10, len(p.src)-p.pos+len(text))
	}
	if cap(c.buf)-len(c.buf) < len(text) {
		c.finish()
		p.r.charge(stringHeaderSize + size)
		c.root = &String{kind: strASCII}
		c.buf = make([]byte, 0, size)
	}
	start := len(c.buf)
	c.buf = append(c.buf, text...)
	// Only the unused tail can still be written. The root's view of
	// the whole allocation waits for finish, before the parse returns.
	return bytesToString(c.buf[start:]), c.root
}

func (c *jsonBuffer) finish() {
	if c.root != nil {
		c.root.s = bytesToString(c.buf[:cap(c.buf)])
	}
}

func (p *jsonParser) keepPlain(lit string) (*String, error) {
	r := p.r
	if p.mode&jsonCopy == 0 {
		r.chargeSlow(stringHeaderSize, memString)
		return &String{s: lit, n: int32(len(lit)), kind: strASCII, json: jsonPlain, right: r.lazy.mem.jsonText}, nil
	}
	if len(lit) == 1 {
		return singleCharStrings[lit[0]], nil
	}
	var slot **String
	if len(p.src) >= jsonPlainMin {
		slot = p.copySlot(lit)
		if s := *slot; s != nil && s.s == lit {
			return s, nil
		}
	}
	if slot != nil && len(lit) > smallASCIIMax && len(lit) <= jsonPackMax {
		text, root := p.pack(lit)
		r.chargeString(0)
		s := &String{s: text, n: int32(len(text)), kind: strASCII, json: jsonPlain, right: root}
		*slot = s
		return s, r.CheckInterrupt()
	}
	if p.mode&jsonLimited != 0 {
		r.chargeSlow(stringHeaderSize+len(lit), memString)
		if err := r.CheckInterrupt(); err != nil {
			return nil, err
		}
	}
	s, dst := newASCIIBuf(len(lit))
	copy(dst, lit)
	s.json = jsonPlain
	if slot != nil {
		*slot = s
	}
	return s, nil
}

// copyLazy checks raw bytes before giving them to the lazy decoder,
// which assumes well-formed UTF-8 even between escape sequences.
func (p *jsonParser) copyLazy(text string, mode lazyStringMode, saved int, wide bool) (*String, error) {
	var slot **String
	if len(p.src) >= jsonPlainMin {
		slot = p.copySlot(text)
		if s := *slot; s != nil && s.isLazy() && s.lazyMode() == mode && s.s == text {
			return s, nil
		}
	}
	size, n, valid := len(text), len(text), true
	if mode == lazyWTF8 || !isASCIILong(text) {
		wide = true
		if n, valid = utf8Units(text); !valid {
			size = repairedLen(text)
		}
	}
	var root *String
	if valid && slot != nil && size <= 8<<10 {
		text, root = p.pack(text)
	} else if p.mode&jsonLimited != 0 {
		p.r.chargeSlow(size, memBytes)
		if err := p.r.CheckInterrupt(); err != nil {
			return nil, err
		}
	}
	if !valid {
		var buf strings.Builder
		buf.Grow(size)
		for _, c := range text {
			buf.WriteRune(c)
		}
		text = buf.String()
		n = wtf8Units(text)
	} else if root == nil {
		text = strings.Clone(text)
	}
	s := newLazyStringSized(text, mode, root != nil, n-saved, wide)
	if root != nil {
		s.rootedData().root = root
	}
	p.r.accountLazy(s)
	if slot != nil {
		*slot = s
	}
	return s, p.r.CheckInterrupt()
}

// keepLazy is the slow path for either owned bytes or a memory limit.
// The ordinary string parser needs neither a copy nor a share root.
func (p *jsonParser) keepLazy(text string, mode lazyStringMode, saved int, wide bool, slot int) (*String, error) {
	var s *String
	if p.mode&jsonCopy != 0 {
		var err error
		s, err = p.copyLazy(text, mode, saved, wide)
		if err != nil {
			return nil, err
		}
	} else {
		n := len(text)
		if mode == lazyWTF8 {
			n = wtf8Units(text)
		} else {
			n, wide = jsonDecodedUnits(text, saved, wide)
		}
		s = p.r.lazyStringSized(text, mode, n, wide)
	}
	if mode == lazyWTF8 && p.knownUTF8 {
		s.lazyData().facts.Store(factUTF8Valid)
	}
	if slot >= 0 {
		p.short[slot] = s
	}
	return s, nil
}
