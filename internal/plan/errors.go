package plan

import "errors"

var (
	// ErrUnsupported indicates a query construct not yet supported by the planner.
	ErrUnsupported = errors.New("plan: unsupported query construct")
	// ErrInvalidPlan indicates a malformed pipeline or invalid planner arguments.
	ErrInvalidPlan = errors.New("plan: invalid query plan")
	// ErrCyclicPlan indicates a cycle in nested pipeline/subquery references.
	ErrCyclicPlan = errors.New("plan: cyclic query plan")
	// ErrNotFound indicates a referenced table or relation does not exist.
	ErrNotFound = errors.New("plan: object not found")
)
