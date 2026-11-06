package sema

import "github.com/dgathogo/zenithdb/internal/prql/ir"

// Env is a compilation environment: the `let` bindings visible to the
// statements lowered against it. A caller driving a multi-statement script
// creates one Env and passes it to every LowerStatementEnv call, so a binding
// declared by one statement resolves in the ones that follow.
//
// A binding is either a scalar expression (`let min_id = 2`) or a relation
// (`let adults = (from users | filter id > 1)`). It is compile-time only; the
// engine never executes a binding.
type Env struct {
	scalars   map[string]ir.Expr
	relations map[string]*ir.Pipeline
}

// NewEnv returns an empty compilation environment.
func NewEnv() *Env {
	return &Env{
		scalars:   make(map[string]ir.Expr),
		relations: make(map[string]*ir.Pipeline),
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

// bindScalar records a scalar binding.
func (e *Env) bindScalar(name string, v ir.Expr) {
	e.scalars[name] = v
}

// bindRelation records a relation binding.
func (e *Env) bindRelation(name string, p *ir.Pipeline) {
	e.relations[name] = p
}
