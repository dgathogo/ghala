package sema

// FuncKind classifies a stdlib function by where it may appear.
type FuncKind uint8

const (
	// FuncTransform is a relation-valued function: a transform (`filter`,
	// `select`, …) or a relation producer (`from`). `from_text`/`from_csv` are
	// the sources accepted by `create table … from_csv/from_text`.
	FuncTransform FuncKind = iota
	// FuncAggregate summarizes a column into a scalar, or — used outside
	// `aggregate` — a window over the relation.
	FuncAggregate
	// FuncScalar is an ordinary scalar function.
	FuncScalar
)

// Func is a stdlib function known to the front-end. The registry records which
// names are stdlib functions and what kind they are; whether the engine can
// execute one is decided by the lowering switches, whose defaults report
// unimplemented. Functions Ghala does not implement are registered too, so
// they are rejected with a targeted "not implemented" error rather than
// "unknown function".
type Func struct {
	// Name is the canonical, fully-qualified name (`std.from`, `std.math.round`).
	Name string
	// Kind is where the function may appear.
	Kind FuncKind
}

// stdlib is the registry of every PRQL stdlib function. Each function is keyed
// by both its bare and its `std.`-qualified name, so a bare name resolves
// through the implicit `std` namespace and lookup is a single map access.
var stdlib = buildStdlib()

func buildStdlib() map[string]Func {
	m := make(map[string]Func, 128)
	add := func(kind FuncKind, names ...string) {
		for _, n := range names {
			f := Func{Name: "std." + n, Kind: kind}
			m[n] = f
			m[f.Name] = f
		}
	}

	// Relational transforms.
	add(FuncTransform,
		"from", "select", "filter", "derive", "sort", "take", "join",
		"aggregate", "group", "window", "append", "remove", "intersect", "loop",
		"search", "from_text", "from_csv")

	// Aggregate and window functions.
	add(FuncAggregate,
		"min", "max", "sum", "average", "stddev", "all", "any", "concat_array",
		"count", "count_distinct",
		"lag", "lead", "first", "last", "rank", "rank_dense", "row_number")

	// Scalar functions.
	add(FuncScalar, "in")
	add(FuncScalar,
		"as",
		// Operator implementations, callable as functions (`std.and`).
		"mul", "div_i", "div_f", "mod", "add", "sub",
		"eq", "ne", "gt", "lt", "gte", "lte",
		"and", "or", "coalesce", "regex_search", "neg", "not",
		// Tuple functions.
		"tuple_reduce", "tuple_map", "tuple_zip", "tuple_uniq", "tuple_reverse")

	// math module.
	add(FuncScalar,
		"math.abs", "math.floor", "math.ceil", "math.pi", "math.exp", "math.ln",
		"math.log10", "math.log", "math.sqrt", "math.degrees", "math.radians",
		"math.cos", "math.acos", "math.sin", "math.asin", "math.tan", "math.atan",
		"math.pow", "math.round")

	// text module.
	add(FuncScalar,
		"text.lower", "text.upper", "text.ltrim", "text.rtrim", "text.trim",
		"text.length", "text.extract", "text.replace", "text.starts_with",
		"text.contains", "text.ends_with", "text.search")

	// date module.
	add(FuncScalar, "date.now", "date.to_text", "date.diff", "date.trunc")

	// json module.
	add(FuncScalar, "json.get")

	// PRQL compiler.
	add(FuncScalar, "prql.version")

	return m
}

// lookupFunc resolves a function name against the registry. It reports false for
// an unknown name.
func lookupFunc(name string) (Func, bool) {
	f, ok := stdlib[name]
	return f, ok
}

// nullaryFuncs are the stdlib scalar functions that take no arguments. They are
// written bare (`date.now`), so the parser yields a field access rather than a
// call; sema resolves the bare name as a zero-argument call.
var nullaryFuncs = map[string]bool{
	"date.now":         true,
	"std.date.now":     true,
	"math.pi":          true,
	"std.math.pi":      true,
	"prql.version":     true,
	"std.prql.version": true,
}
