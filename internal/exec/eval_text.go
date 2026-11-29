package exec

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// evalTextArg1 evaluates a one-argument text function without heap-allocating a slice.
func evalTextArg1(c *prql.Call, ctx *EvalContext) (arg0 string, null bool, err error) {
	if len(c.Args) != 1 {
		return "", false, fmt.Errorf("%s expects 1 argument, got %d", c.Func, len(c.Args))
	}
	v, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return "", false, err
	}
	if isNullValue(v) {
		return "", true, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v)
	}
	return s, false, nil
}

// evalTextArg2 evaluates a two-argument text function without heap-allocating a slice.
func evalTextArg2(c *prql.Call, ctx *EvalContext) (arg0, arg1 string, null bool, err error) {
	if len(c.Args) != 2 {
		return "", "", false, fmt.Errorf("%s expects 2 arguments, got %d", c.Func, len(c.Args))
	}
	v0, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return "", "", false, err
	}
	if isNullValue(v0) {
		return "", "", true, nil
	}
	s0, ok := v0.(string)
	if !ok {
		return "", "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v0)
	}
	v1, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return "", "", false, err
	}
	if isNullValue(v1) {
		return "", "", true, nil
	}
	s1, ok := v1.(string)
	if !ok {
		return "", "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v1)
	}
	return s0, s1, false, nil
}

// evalTextArg3 evaluates a three-argument text function without heap-allocating a slice.
func evalTextArg3(c *prql.Call, ctx *EvalContext) (arg0, arg1, arg2 string, null bool, err error) {
	if len(c.Args) != 3 {
		return "", "", "", false, fmt.Errorf("%s expects 3 arguments, got %d", c.Func, len(c.Args))
	}
	v0, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return "", "", "", false, err
	}
	if isNullValue(v0) {
		return "", "", "", true, nil
	}
	s0, ok := v0.(string)
	if !ok {
		return "", "", "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v0)
	}
	v1, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return "", "", "", false, err
	}
	if isNullValue(v1) {
		return "", "", "", true, nil
	}
	s1, ok := v1.(string)
	if !ok {
		return "", "", "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v1)
	}
	v2, err := Eval(c.Args[2].Value, ctx)
	if err != nil {
		return "", "", "", false, err
	}
	if isNullValue(v2) {
		return "", "", "", true, nil
	}
	s2, ok := v2.(string)
	if !ok {
		return "", "", "", false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v2)
	}
	return s0, s1, s2, false, nil
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// containsFoldASCII reports whether s contains lowerNeedle (already ASCII-lowercased),
// using pure ASCII case folding with zero allocations. Both strings must be pure ASCII.
func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		if toLowerASCII(s[i]) != first {
			continue
		}
		matched := true
		for j := 1; j < n; j++ {
			if toLowerASCII(s[i+j]) != lowerNeedle[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// containsFold reports whether s contains lowerNeedle (already lowercased via
// strings.ToLower), case-insensitively. Pure-ASCII inputs take a zero-allocation
// fast path; non-ASCII inputs fall back to strings.ToLower for full Unicode parity.
func containsFold(s, lowerNeedle string) bool {
	if lowerNeedle == "" {
		return true
	}
	if len(s) < len(lowerNeedle) && isASCII(s) {
		return false
	}
	if isASCII(s) && isASCII(lowerNeedle) {
		return containsFoldASCII(s, lowerNeedle)
	}
	return strings.Contains(strings.ToLower(s), lowerNeedle)
}

// containsFoldAnyCase reports whether s contains needle, case-insensitively.
// Pure-ASCII inputs take a zero-allocation fast path.
func containsFoldAnyCase(s, needle string) bool {
	if needle == "" {
		return true
	}
	if isASCII(s) && isASCII(needle) {
		n := len(needle)
		if len(s) < n {
			return false
		}
		first := toLowerASCII(needle[0])
		limit := len(s) - n
		for i := 0; i <= limit; i++ {
			if toLowerASCII(s[i]) != first {
				continue
			}
			matched := true
			for j := 1; j < n; j++ {
				if toLowerASCII(s[i+j]) != toLowerASCII(needle[j]) {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
		return false
	}
	return strings.Contains(strings.ToLower(s), strings.ToLower(needle))
}

// evalTextUnary applies a one-argument string transform.
func evalTextUnary(c *prql.Call, ctx *EvalContext, f func(string) string) (any, error) {
	arg0, null, err := evalTextArg1(c, ctx)
	if err != nil || null {
		return nil, err
	}
	return f(arg0), nil
}

// evalTextLength returns the number of Unicode code points in its argument,
// matching SQLite's `length()` on text.
func evalTextLength(c *prql.Call, ctx *EvalContext) (any, error) {
	arg0, null, err := evalTextArg1(c, ctx)
	if err != nil || null {
		return nil, err
	}
	return int64(utf8.RuneCountInString(arg0)), nil
}

// evalTextPredicate applies a two-argument string predicate. PRQL orders the
// arguments pattern-first, column-last (`text.contains sub col`), so the column
// is arg1 and the pattern is arg0; f is called as f(col, pattern).
func evalTextPredicate(c *prql.Call, ctx *EvalContext, f func(col, pattern string) bool) (any, error) {
	arg0, arg1, null, err := evalTextArg2(c, ctx)
	if err != nil || null {
		return nil, err
	}
	return f(arg1, arg0), nil
}

// evalTextReplace implements `text.replace before after col`, replacing every
// occurrence of before with after in col.
func evalTextReplace(c *prql.Call, ctx *EvalContext) (any, error) {
	arg0, arg1, arg2, null, err := evalTextArg3(c, ctx)
	if err != nil || null {
		return nil, err
	}
	return strings.ReplaceAll(arg2, arg0, arg1), nil
}

// evalTextSearch implements `text.search "needle"`: true when any text column of
// the current row contains the needle, case-insensitively. Only varchar columns
// decode to a Go string, so a string-valued cell identifies a text column.
func evalTextSearch(c *prql.Call, ctx *EvalContext) (any, error) {
	arg0, null, err := evalTextArg1(c, ctx)
	if err != nil || null {
		return nil, err
	}
	if ctx.Tuple == nil {
		return nil, errors.New("text.search requires an active row")
	}
	needle := strings.ToLower(arg0)
	for _, v := range ctx.Tuple.Values {
		if s, ok := v.(string); ok && containsFold(s, needle) {
			return true, nil
		}
	}
	return false, nil
}

// evalTextExtract implements `text.extract idx len col`: the substring of col
// starting at the 1-based rune index idx with length len runes. An index past
// the end, or a non-positive length, yields the empty string.
func evalTextExtract(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 3 {
		return nil, fmt.Errorf("text.extract expects 3 arguments, got %d", len(c.Args))
	}
	idxV, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	lenV, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	colV, err := Eval(c.Args[2].Value, ctx)
	if err != nil {
		return nil, err
	}
	if isNullValue(idxV) || isNullValue(lenV) || isNullValue(colV) {
		return nil, nil
	}
	idx, ok := toInt64(idxV)
	if !ok {
		return nil, fmt.Errorf("text.extract expects an integer index, got %T", idxV)
	}
	length, ok := toInt64(lenV)
	if !ok {
		return nil, fmt.Errorf("text.extract expects an integer length, got %T", lenV)
	}
	col, ok := colV.(string)
	if !ok {
		return nil, fmt.Errorf("text.extract expects a text column, got %T", colV)
	}
	runes := []rune(col)
	start := max(idx-1, 0)
	if length <= 0 || start >= int64(len(runes)) {
		return "", nil
	}
	avail := int64(len(runes)) - start
	end := start + min(length, avail)
	return string(runes[start:end]), nil
}
