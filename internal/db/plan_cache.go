package db

import (
	"container/list"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/stmt"
)

type constantFolder struct{}

func (constantFolder) FoldConst(expr ir.Expr) (record.Value, bool, error) {
	return eval.FoldConstant(expr)
}

type planCacheKey struct {
	schemaEpoch uint64
	query       string
}

type planCacheEntry struct {
	key       planCacheKey
	compiled  *exec.CompiledPlan
	dml       *stmt.CompiledDML
	paramSpec stmtParamSpec
}

type planCache struct {
	mu       sync.Mutex
	capacity int
	ll       *list.List
	items    map[planCacheKey]*list.Element
	hits     uint64
	misses   uint64
}

func newPlanCache(capacity int) *planCache {
	if capacity <= 0 {
		return &planCache{capacity: 0}
	}
	return &planCache{
		capacity: capacity,
		ll:       list.New(),
		items:    make(map[planCacheKey]*list.Element, min(capacity, 64)),
	}
}

func (c *planCache) get(epoch uint64, query string) (*exec.CompiledPlan, stmtParamSpec, bool) {
	cp, _, spec, ok := c.getEntry(epoch, query)
	if !ok || cp == nil {
		return nil, stmtParamSpec{}, false
	}
	return cp, spec, true
}

func (c *planCache) getEntry(
	epoch uint64,
	query string,
) (*exec.CompiledPlan, *stmt.CompiledDML, stmtParamSpec, bool) {
	if c == nil || c.capacity <= 0 {
		return nil, nil, stmtParamSpec{}, false
	}
	key := planCacheKey{schemaEpoch: epoch, query: query}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		c.hits++
		ent := elem.Value.(*planCacheEntry)
		return ent.compiled, ent.dml, ent.paramSpec, true
	}
	return nil, nil, stmtParamSpec{}, false
}

func (c *planCache) peek(epoch uint64, query string) bool {
	if c == nil || c.capacity <= 0 {
		return false
	}
	key := planCacheKey{schemaEpoch: epoch, query: query}
	c.mu.Lock()
	_, ok := c.items[key]
	c.mu.Unlock()
	return ok
}

func (c *planCache) reset() {
	if c == nil || c.capacity <= 0 {
		return
	}
	c.mu.Lock()
	c.ll.Init()
	clear(c.items)
	c.mu.Unlock()
}

func (c *planCache) recordMiss() {
	if c == nil || c.capacity <= 0 {
		return
	}
	c.mu.Lock()
	c.misses++
	c.mu.Unlock()
}

func (c *planCache) put(epoch uint64, query string, compiled *exec.CompiledPlan, spec stmtParamSpec) {
	if c == nil || c.capacity <= 0 || compiled == nil {
		return
	}
	c.putEntry(epoch, query, compiled, nil, spec)
}

func (c *planCache) putDML(epoch uint64, query string, dml *stmt.CompiledDML, spec stmtParamSpec) {
	if c == nil || c.capacity <= 0 || dml == nil {
		return
	}
	c.putEntry(epoch, query, nil, dml, spec)
}

func (c *planCache) putEntry(
	epoch uint64,
	query string,
	compiled *exec.CompiledPlan,
	dml *stmt.CompiledDML,
	spec stmtParamSpec,
) {
	key := planCacheKey{schemaEpoch: epoch, query: query}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		ent := elem.Value.(*planCacheEntry)
		ent.compiled = compiled
		ent.dml = dml
		ent.paramSpec = spec
		return
	}
	if c.ll.Len() >= c.capacity {
		oldest := c.ll.Back()
		if oldest != nil {
			c.ll.Remove(oldest)
			delete(c.items, oldest.Value.(*planCacheEntry).key)
		}
	}
	elem := c.ll.PushFront(&planCacheEntry{
		key:       key,
		compiled:  compiled,
		dml:       dml,
		paramSpec: spec,
	})
	c.items[key] = elem
}

func (c *planCache) stats() (hits, misses uint64, entries int) {
	if c == nil {
		return 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, len(c.items)
}

type stmtParamSpec struct {
	maxIndex int
	names    []string
	hasNamed bool
}

func (s *stmtParamSpec) record(idx int, name string) error {
	if idx <= 0 {
		return nil
	}
	if idx > prql.MaxParamIndex {
		return fmt.Errorf("%w: parameter index $%d exceeds maximum %d", ErrInvalidArgument, idx, prql.MaxParamIndex)
	}
	if idx > s.maxIndex {
		s.maxIndex = idx
		if len(s.names) <= idx {
			if cap(s.names) > idx {
				s.names = s.names[:idx+1]
			} else {
				newCap := max(idx+1, max(8, cap(s.names)*2))
				grown := make([]string, idx+1, newCap)
				copy(grown, s.names)
				s.names = grown
			}
		}
	}
	if name != "" && !isAllASCIIDigits(name) {
		s.hasNamed = true
	}
	if s.names[idx] == "" && name != "" {
		s.names[idx] = name
	}
	return nil
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func collectStmtParams(s ir.Statement) (stmtParamSpec, error) {
	var spec stmtParamSpec
	var err error
	switch v := s.(type) {
	case *ir.PipelineStmt:
		err = collectPipelineParams(v.Pipeline, &spec)
	case *ir.InsertStmt:
		err = collectPipelineParams(v.Source, &spec)
		for _, row := range v.Rows {
			if err != nil {
				break
			}
			for _, ex := range row {
				if err = collectExprParams(ex, &spec); err != nil {
					break
				}
			}
		}
		if err == nil && v.Conflict != nil {
			for _, a := range v.Conflict.Assignments {
				if err = collectExprParams(a.Value, &spec); err != nil {
					break
				}
			}
			if err == nil {
				err = collectExprParams(v.Conflict.Filter, &spec)
			}
		}
		if err == nil {
			for _, a := range v.Returning {
				if err = collectExprParams(a.Value, &spec); err != nil {
					break
				}
			}
		}
	case *ir.UpdateStmt:
		err = collectPipelineParams(v.Pipeline, &spec)
		if err == nil {
			for _, a := range v.Assignments {
				if err = collectExprParams(a.Value, &spec); err != nil {
					break
				}
			}
		}
		if err == nil {
			for _, a := range v.Returning {
				if err = collectExprParams(a.Value, &spec); err != nil {
					break
				}
			}
		}
	case *ir.DeleteStmt:
		err = collectPipelineParams(v.Pipeline, &spec)
		if err == nil {
			for _, a := range v.Returning {
				if err = collectExprParams(a.Value, &spec); err != nil {
					break
				}
			}
		}
	case *ir.AdminStmt:
		if v.ParamIndex > 0 {
			err = spec.record(v.ParamIndex, v.ParamName)
		}
	}
	return spec, err
}

func collectPipelineParams(p *ir.Pipeline, spec *stmtParamSpec) error {
	if p == nil {
		return nil
	}
	if p.Relation != nil {
		for _, row := range p.Relation.Rows {
			for _, ex := range row {
				if err := collectExprParams(ex, spec); err != nil {
					return err
				}
			}
		}
	}
	if err := collectPipelineParams(p.Subquery, spec); err != nil {
		return err
	}
	for _, tr := range p.Transforms {
		switch t := tr.(type) {
		case *ir.Filter:
			if err := collectExprParams(t.Predicate, spec); err != nil {
				return err
			}
		case *ir.Select:
			for _, f := range t.Fields {
				if err := collectExprParams(f, spec); err != nil {
					return err
				}
			}
		case *ir.Derive:
			for _, a := range t.Assignments {
				if err := collectExprParams(a.Value, spec); err != nil {
					return err
				}
			}
		case *ir.Sort:
			for _, sf := range t.Fields {
				if err := collectExprParams(sf.Expr, spec); err != nil {
					return err
				}
			}
		case *ir.Take:
			if err := collectExprParams(t.Start, spec); err != nil {
				return err
			}
			if err := collectExprParams(t.End, spec); err != nil {
				return err
			}
		case *ir.Join:
			if err := collectPipelineParams(t.Relation, spec); err != nil {
				return err
			}
			if err := collectExprParams(t.On, spec); err != nil {
				return err
			}
		case *ir.Aggregate:
			for _, a := range t.Assignments {
				if err := collectExprParams(a.Value, spec); err != nil {
					return err
				}
			}
		case *ir.Group:
			for _, k := range t.Keys {
				if err := collectExprParams(k.Value, spec); err != nil {
					return err
				}
			}
			switch b := t.Body.(type) {
			case *ir.Aggregate:
				for _, a := range b.Assignments {
					if err := collectExprParams(a.Value, spec); err != nil {
						return err
					}
				}
			case *ir.Window:
				for _, a := range b.Assignments {
					if err := collectExprParams(a.Value, spec); err != nil {
						return err
					}
				}
				for _, sf := range b.Order {
					if err := collectExprParams(sf.Expr, spec); err != nil {
						return err
					}
				}
			}
		case *ir.SetOp:
			if err := collectPipelineParams(t.Relation, spec); err != nil {
				return err
			}
		case *ir.Window:
			for _, a := range t.Assignments {
				if err := collectExprParams(a.Value, spec); err != nil {
					return err
				}
			}
			for _, sf := range t.Order {
				if err := collectExprParams(sf.Expr, spec); err != nil {
					return err
				}
			}
		case *ir.SearchTransform:
			if err := collectExprParams(t.Query, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectExprParams(e ir.Expr, spec *stmtParamSpec) error {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.Param:
		return spec.record(ex.Index, ex.Name)
	case *ir.Unary:
		return collectExprParams(ex.Expr, spec)
	case *ir.Binary:
		if err := collectExprParams(ex.Left, spec); err != nil {
			return err
		}
		return collectExprParams(ex.Right, spec)
	case *ir.IsNull:
		return collectExprParams(ex.Expr, spec)
	case *ir.Call:
		for _, a := range ex.Args {
			if err := collectExprParams(a.Value, spec); err != nil {
				return err
			}
		}
	case *ir.FString:
		for _, part := range ex.Parts {
			if err := collectExprParams(part.Expr, spec); err != nil {
				return err
			}
		}
	case *ir.Array:
		for _, item := range ex.Items {
			if err := collectExprParams(item, spec); err != nil {
				return err
			}
		}
	case *ir.Tuple:
		for _, f := range ex.Fields {
			if err := collectExprParams(f.Value, spec); err != nil {
				return err
			}
		}
	case *ir.Range:
		if err := collectExprParams(ex.Start, spec); err != nil {
			return err
		}
		return collectExprParams(ex.End, spec)
	case *ir.Case:
		for _, br := range ex.Branches {
			if err := collectExprParams(br.Condition, spec); err != nil {
				return err
			}
			if err := collectExprParams(br.Value, spec); err != nil {
				return err
			}
		}
	}
	return nil
}

type parsedArgs struct {
	isNamed    bool
	positional eval.Params
	named      map[string]record.Value
}

func parseArgs(args []any) (parsedArgs, error) {
	var buf [8]record.Value
	return parseArgsInto(args, &buf)
}

func parseArgsInto(args []any, buf *[8]record.Value) (parsedArgs, error) {
	if len(args) == 0 {
		return parsedArgs{}, nil
	}
	hasNamed := false
	hasPos := false
	for _, arg := range args {
		if _, ok := arg.(NamedParam); ok {
			hasNamed = true
		} else {
			hasPos = true
		}
	}
	if hasNamed && hasPos {
		return parsedArgs{}, fmt.Errorf("%w: cannot mix positional and NamedParam arguments", ErrInvalidArgument)
	}
	if hasNamed {
		named := make(map[string]record.Value, len(args))
		for _, arg := range args {
			np := arg.(NamedParam)
			name := strings.TrimPrefix(np.Name, "$")
			if name == "" {
				return parsedArgs{}, fmt.Errorf("%w: empty NamedParam name", ErrInvalidArgument)
			}
			if _, dup := named[name]; dup {
				return parsedArgs{}, fmt.Errorf("%w: duplicate NamedParam %q", ErrInvalidArgument, name)
			}
			val, err := toRecordValue(np.Value)
			if err != nil {
				return parsedArgs{}, err
			}
			named[name] = val
		}
		return parsedArgs{isNamed: true, named: named}, nil
	}

	var pos eval.Params
	if len(args) <= len(buf) {
		pos = buf[:len(args)]
	} else {
		pos = make(eval.Params, len(args))
	}
	for i, arg := range args {
		val, err := toRecordValue(arg)
		if err != nil {
			return parsedArgs{}, err
		}
		pos[i] = val
	}
	return parsedArgs{positional: pos}, nil
}

func bindStmtParams(spec stmtParamSpec, pa parsedArgs, allowUnusedNamed bool) (eval.Params, error) {
	if !pa.isNamed {
		if spec.maxIndex > len(pa.positional) {
			return nil, fmt.Errorf(
				"%w: query requires %d parameters, got %d",
				ErrInvalidArgument,
				spec.maxIndex,
				len(pa.positional),
			)
		}
		return pa.positional, nil
	}
	if spec.maxIndex == 0 {
		if !allowUnusedNamed && len(pa.named) > 0 {
			return nil, fmt.Errorf(
				"%w: unexpected named parameter(s) for statement without parameters",
				ErrInvalidArgument,
			)
		}
		return nil, nil
	}

	params := make(eval.Params, spec.maxIndex)
	used := make(map[string]bool, len(pa.named))
	for idx := 1; idx <= spec.maxIndex; idx++ {
		var name string
		if idx < len(spec.names) {
			name = spec.names[idx]
		}
		if name == "" {
			if spec.maxIndex == 1 && len(pa.named) == 1 {
				for k, v := range pa.named {
					params[0] = v
					used[k] = true
				}
				continue
			}
			return nil, fmt.Errorf(
				"%w: named arguments cannot bind unnamed positional parameter $%d",
				ErrInvalidArgument,
				idx,
			)
		}
		val, ok := pa.named[name]
		if !ok {
			return nil, fmt.Errorf("%w: missing NamedParam %q", ErrInvalidArgument, name)
		}
		params[idx-1] = val
		used[name] = true
	}
	if !allowUnusedNamed {
		if err := validateNamedArgsUsed(pa, used); err != nil {
			return nil, err
		}
	}
	return params, nil
}

func toRecordValue(v any) (record.Value, error) {
	switch x := v.(type) {
	case nil:
		return record.NullValue(), nil
	case bool:
		return record.BoolValue(x), nil
	case int:
		return record.IntValue(int64(x)), nil
	case int64:
		return record.IntValue(x), nil
	case float64:
		return record.FloatValue(x), nil
	case string:
		if !utf8.ValidString(x) {
			return record.Value{}, fmt.Errorf("%w: invalid UTF-8 string parameter", ErrInvalidArgument)
		}
		return record.TextValue(x), nil
	case []byte:
		return record.BlobValue(x), nil
	case time.Time:
		utc := x.UTC()
		val, err := record.TimestampValue(utc.Unix(), uint32(utc.Nanosecond()))
		if err != nil {
			return record.Value{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		return val, nil
	case record.Value:
		if x.IsToast() {
			return record.Value{}, fmt.Errorf("%w: TOAST parameter value is not supported", ErrInvalidArgument)
		}
		if x.Type() == record.TypeText && !utf8.ValidString(x.Text()) {
			return record.Value{}, fmt.Errorf("%w: invalid UTF-8 text parameter", ErrInvalidArgument)
		}
		return x.Clone(), nil
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported parameter type %T", ErrInvalidArgument, v)
	}
}

func precheckMultiStmtNamedArgs(query string, pa parsedArgs, hasPriorLets bool) error {
	if !pa.isNamed || hasPriorLets || len(pa.named) == 0 {
		return nil
	}
	inQuery, hasPos, err := prql.CollectQueryParamTokens(query)
	if err != nil {
		return NormalizeQueryError(err, query)
	}
	if hasPos && len(pa.named) == 1 {
		return nil
	}
	return validateNamedArgsUsed(pa, inQuery)
}

func validateNamedArgsUsed(pa parsedArgs, used map[string]bool) error {
	if !pa.isNamed || len(pa.named) == 0 {
		return nil
	}
	keys := make([]string, 0, len(pa.named))
	for k := range pa.named {
		if !used[k] {
			keys = append(keys, k)
		}
	}
	if len(keys) > 0 {
		slices.Sort(keys)
		return fmt.Errorf("%w: unknown NamedParam %q", ErrInvalidArgument, keys[0])
	}
	return nil
}

func clonePRQLCols(cols []ir.Column) []ir.Column {
	if len(cols) == 0 {
		return nil
	}
	out := make([]ir.Column, len(cols))
	for i, c := range cols {
		c.Segments = slices.Clone(c.Segments)
		c.Fields = clonePRQLCols(c.Fields)
		out[i] = c
	}
	return out
}
