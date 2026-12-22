package sema

import (
	"maps"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/syntax"
)

// Env is a compilation environment: the `let` bindings visible to the
// statements lowered against it. A caller driving a multi-statement script
// creates one Env and passes it to every LowerStatementEnv call, so a binding
// declared by one statement resolves in the ones that follow.
//
// A binding is a scalar expression (`let min_id = 2`), a relation
// (`let adults = (from users | filter id > 1)`), or a user-defined function
// (`let double = x -> x * 2`). It is compile-time only; the engine never
// executes a binding.
type Env struct {
	scalars   map[string]ir.Expr
	relations map[string]*ir.Pipeline
	funcs     map[string]*userFunc
}

// userFunc is a user-defined function binding. The body is kept unresolved so
// its free identifiers bind against the caller's scope at each call site (PRQL
// functions are macros with late binding, not closures).
type userFunc struct {
	params []string
	body   syntax.Expr
}

// NewEnv returns an empty compilation environment.
func NewEnv() *Env {
	return &Env{
		scalars:   make(map[string]ir.Expr),
		relations: make(map[string]*ir.Pipeline),
		funcs:     make(map[string]*userFunc),
	}
}

// scalar returns the scalar expression bound to name, if any.
func (e *Env) scalar(name string) (ir.Expr, bool) {
	if e == nil {
		return nil, false
	}
	v, ok := e.scalars[name]
	return v, ok
}

// relation returns the relation bound to name, if any.
func (e *Env) relation(name string) (*ir.Pipeline, bool) {
	if e == nil {
		return nil, false
	}
	v, ok := e.relations[name]
	return v, ok
}

// lookupUserFunc returns the user-defined function bound to name, if any.
func (e *Env) lookupUserFunc(name string) (*userFunc, bool) {
	if e == nil {
		return nil, false
	}
	v, ok := e.funcs[name]
	return v, ok
}

// bindFunc records a user-defined function binding, clearing any prior scalar
// or relation binding of the same name.
func (e *Env) bindFunc(name string, f *userFunc) {
	delete(e.scalars, name)
	delete(e.relations, name)
	e.funcs[name] = f
}

// bindScalar records a scalar binding, clearing any prior function or relation
// binding of the same name.
func (e *Env) bindScalar(name string, v ir.Expr) {
	delete(e.funcs, name)
	delete(e.relations, name)
	e.scalars[name] = v
}

// bindRelation records a relation binding, clearing any prior function or
// scalar binding of the same name.
func (e *Env) bindRelation(name string, p *ir.Pipeline) {
	delete(e.funcs, name)
	delete(e.scalars, name)
	e.relations[name] = p
}

// Clone returns a shallow copy of e with independent binding maps.
func (e *Env) Clone() *Env {
	if e == nil {
		return NewEnv()
	}
	scalars := maps.Clone(e.scalars)
	if scalars == nil {
		scalars = make(map[string]ir.Expr)
	}
	relations := maps.Clone(e.relations)
	if relations == nil {
		relations = make(map[string]*ir.Pipeline)
	}
	funcs := maps.Clone(e.funcs)
	if funcs == nil {
		funcs = make(map[string]*userFunc)
	}
	return &Env{
		scalars:   scalars,
		relations: relations,
		funcs:     funcs,
	}
}
