package sema

// FuncKind classifies a stdlib function by where it may appear.
type FuncKind uint8

const (
	// FuncTransform is a relation-valued function: a transform (`filter`,
	// `select`, …) or a relation producer (`from`, `from_text`, `read_csv`).
	FuncTransform FuncKind = iota
	// FuncAggregate summarizes a column into a scalar, or — used outside
	// `aggregate` — a window over the relation.
	FuncAggregate
	// FuncScalar is an ordinary scalar function.
	FuncScalar
)

// Func is a stdlib function known to the front-end. Functions ZenithDB does not
// implement are registered too, so they are rejected with a targeted "not
// implemented" error rather than "unknown function".
type Func struct {
	// Name is the canonical, fully-qualified name (`std.from`, `std.math.round`).
	Name string
	// Kind is where the function may appear.
	Kind FuncKind
	// Implemented reports whether the engine can execute the function.
	Implemented bool
}

// stdlib is the registry of every PRQL stdlib function. Each function is keyed
// by both its bare and its `std.`-qualified name, so a bare name resolves
// through the implicit `std` namespace and lookup is a single map access.
var stdlib = buildStdlib()

func buildStdlib() map[string]Func {
	m := make(map[string]Func, 128)
	add := func(kind FuncKind, implemented bool, names ...string) {
		for _, n := range names {
			f := Func{Name: "std." + n, Kind: kind, Implemented: implemented}
			m[n] = f
			m[f.Name] = f
		}
	}

	// Relational transforms.
	add(FuncTransform, true,
		"from", "select", "filter", "derive", "sort", "take", "join")
	add(FuncTransform, false,
		"aggregate", "group", "window", "append", "remove", "intersect", "loop",
		"from_text", "read_parquet", "read_csv", "read_json")

	// Aggregate and window functions.
	add(FuncAggregate, false,
		"min", "max", "sum", "average", "stddev", "all", "any", "concat_array",
		"count", "count_distinct",
		"lag", "lead", "first", "last", "rank", "rank_dense", "row_number")

	// Scalar functions.
	add(FuncScalar, true, "in")
	add(FuncScalar, false,
		"as",
		// Operator implementations, callable as functions (`std.and`).
		"mul", "div_i", "div_f", "mod", "add", "sub",
		"eq", "ne", "gt", "lt", "gte", "lte",
		"and", "or", "coalesce", "regex_search", "neg", "not",
		// Tuple functions.
		"tuple_reduce", "tuple_map", "tuple_zip", "tuple_uniq", "tuple_reverse")

	// math module.
	add(FuncScalar, false,
		"math.abs", "math.floor", "math.ceil", "math.pi", "math.exp", "math.ln",
		"math.log10", "math.log", "math.sqrt", "math.degrees", "math.radians",
		"math.cos", "math.acos", "math.sin", "math.asin", "math.tan", "math.atan",
		"math.pow", "math.round")

	// text module.
	add(FuncScalar, false,
		"text.lower", "text.upper", "text.ltrim", "text.rtrim", "text.trim",
		"text.length", "text.extract", "text.replace", "text.starts_with",
		"text.contains", "text.ends_with")

	// date module.
	add(FuncScalar, false, "date.now", "date.to_text", "date.diff", "date.trunc")

	// PRQL compiler.
	add(FuncScalar, false, "prql.version")

	return m
}

// lookupFunc resolves a function name against the registry. It reports false for
// an unknown name.
func lookupFunc(name string) (Func, bool) {
	f, ok := stdlib[name]
	return f, ok
}
