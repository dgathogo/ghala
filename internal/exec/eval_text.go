package exec

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/prql"
)

// evalTextArgs evaluates a text function's arguments and coerces each to a
// string. null is true when any argument is NULL: the text functions are
// null-propagating and yield NULL.
func evalTextArgs(c *prql.Call, ctx *EvalContext, want int) (args []string, null bool, err error) {
	if len(c.Args) != want {
		return nil, false, fmt.Errorf("%s expects %d arguments, got %d", c.Func, want, len(c.Args))
	}
	args = make([]string, want)
	for i, a := range c.Args {
		v, err := Eval(a.Value, ctx)
		if err != nil {
			return nil, false, err
		}
		if isNullValue(v) {
			return nil, true, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, false, fmt.Errorf("%s expects text arguments, got %T", c.Func, v)
		}
		args[i] = s
	}
	return args, false, nil
}

// evalTextUnary applies a one-argument string transform.
func evalTextUnary(c *prql.Call, ctx *EvalContext, f func(string) string) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	return f(args[0]), nil
}

// evalTextLength returns the number of Unicode code points in its argument,
// matching SQLite's `length()` on text.
func evalTextLength(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	return int64(utf8.RuneCountInString(args[0])), nil
}

// evalTextPredicate applies a two-argument string predicate. PRQL orders the
// arguments pattern-first, column-last (`text.contains sub col`), so the column
// is args[1] and the pattern is args[0]; f is called as f(col, pattern).
func evalTextPredicate(c *prql.Call, ctx *EvalContext, f func(col, pattern string) bool) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 2)
	if err != nil || null {
		return nil, err
	}
	return f(args[1], args[0]), nil
}

// evalTextReplace implements `text.replace before after col`, replacing every
// occurrence of before with after in col.
func evalTextReplace(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 3)
	if err != nil || null {
		return nil, err
	}
	return strings.ReplaceAll(args[2], args[0], args[1]), nil
}

// evalTextSearch implements `text.search "needle"`: true when any text column of
// the current row contains the needle, case-insensitively. Only varchar columns
// decode to a Go string, so a string-valued cell identifies a text column.
func evalTextSearch(c *prql.Call, ctx *EvalContext) (any, error) {
	args, null, err := evalTextArgs(c, ctx, 1)
	if err != nil || null {
		return nil, err
	}
	if ctx.Tuple == nil {
		return nil, errors.New("text.search requires an active row")
	}
	needle := strings.ToLower(args[0])
	for _, v := range ctx.Tuple.Values {
		if s, ok := v.(string); ok && strings.Contains(strings.ToLower(s), needle) {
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
