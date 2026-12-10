package jitdiff

import (
	"strings"
)

// Minimize shrinks src while fails(src) holds: it removes whole blocks (a
// line that opens a brace through the line that closes it), then single
// lines, then chunks of lines by halves (ddmin), until no removal keeps
// the failure, or calls run out (budget, default 2000). fails must say
// false for a program that does not compile, so removals that break the
// syntax are refused.
func Minimize(src string, fails func(string) bool, budget int) string {
	if budget <= 0 {
		budget = 2000
	}
	lines := strings.Split(strings.TrimRight(src, "\n"), "\n")
	calls := 0
	try := func(cand []string) bool {
		if calls >= budget {
			return false
		}
		calls++
		return fails(strings.Join(cand, "\n") + "\n")
	}
	for changed := true; changed && calls < budget; {
		changed = false
		// Blocks, outermost first.
		for i := 0; i < len(lines) && calls < budget; i++ {
			if !strings.HasSuffix(strings.TrimSpace(lines[i]), "{") {
				continue
			}
			j := closing(lines, i)
			if j < 0 {
				continue
			}
			cand := append(append([]string{}, lines[:i]...), lines[j+1:]...)
			if try(cand) {
				lines, changed = cand, true
				i--
			}
		}
		// Chunks, halving.
		for n := len(lines) / 2; n >= 1 && calls < budget; n /= 2 {
			for i := 0; i+n <= len(lines) && calls < budget; {
				cand := append(append([]string{}, lines[:i]...), lines[i+n:]...)
				if try(cand) {
					lines, changed = cand, true
				} else {
					i += n
				}
			}
		}
		// Expressions: a literal for each parenthesized operand, line by line.
		for i := 0; i < len(lines) && calls < budget; i++ {
			for _, simpler := range simplifications(lines[i]) {
				cand := append([]string{}, lines...)
				cand[i] = simpler
				if try(cand) {
					lines, changed = cand, true
					break
				}
			}
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// closing returns the line that closes the brace line i opens, by counting
// braces outside strings, or -1.
func closing(lines []string, i int) int {
	depth := 0
	for j := i; j < len(lines); j++ {
		depth += braceDelta(lines[j])
		if depth <= 0 {
			if j == i {
				return -1
			}
			return j
		}
	}
	return -1
}

func braceDelta(s string) int {
	d := 0
	var quote byte
	for k := 0; k < len(s); k++ {
		c := s[k]
		switch {
		case quote != 0:
			if c == '\\' {
				k++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '{':
			d++
		case c == '}':
			d--
		}
	}
	return d
}

// simplifications returns versions of line with one parenthesized group
// replaced by 0, or one call of a plain function (f(...), not o.m(...),
// and not a declaration f(...) {) replaced by 0 or by its first argument,
// so that the function's declaration can go too (out(dump(main())) becomes
// out(main()), and dump goes); in the order the groups close, innermost
// first.
func simplifications(line string) []string {
	var out []string
	var stack []int
	var quote byte
	for k := 0; k < len(line); k++ {
		c := line[k]
		switch {
		case quote != 0:
			if c == '\\' {
				k++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(':
			stack = append(stack, k)
		case c == ')':
			if len(stack) == 0 {
				continue
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			// A call's arguments are not an operand; the call of a
			// plain function is.
			if open > 0 && isIdentByte(line[open-1]) {
				st := open
				for st > 0 && isIdentByte(line[st-1]) {
					st--
				}
				decl := strings.HasPrefix(strings.TrimLeft(line[k+1:], " "), "{") ||
					strings.HasSuffix(strings.TrimRight(line[:st], " "), "function")
				if line[open-1] != ']' && (st == 0 || line[st-1] != '.') && !keyword(line[st:open]) && !decl {
					out = append(out, line[:st]+"0"+line[k+1:])
					if a := firstArg(line[open+1 : k]); a != "" {
						out = append(out, line[:st]+a+line[k+1:])
					}
				}
				continue
			}
			if k-open > 4 {
				out = append(out, line[:open]+"0"+line[k+1:])
			}
		}
		if len(out) > 16 {
			break
		}
	}
	return out
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == ']'
}

// keyword reports whether w is a keyword that a parenthesis follows (if,
// for, while, switch, catch, function, return, typeof...), which the
// call simplification must not take for a function's name.
func keyword(w string) bool {
	switch w {
	case "if", "for", "while", "switch", "catch", "function", "return", "typeof", "new", "await", "yield",
		"void", "delete", "in", "of", "do", "else", "case", "throw", "with", "super", "async":
		return true
	}
	return w == "" || w[0] >= '0' && w[0] <= '9'
}

// firstArg returns the first argument of an argument list (the text
// between a call's parentheses) when it is not empty: up to the first
// comma outside brackets and strings.
func firstArg(args string) string {
	depth := 0
	var quote byte
	for k := 0; k < len(args); k++ {
		c := args[k]
		switch {
		case quote != 0:
			if c == '\\' {
				k++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			return strings.TrimSpace(args[:k])
		}
	}
	return strings.TrimSpace(args)
}
