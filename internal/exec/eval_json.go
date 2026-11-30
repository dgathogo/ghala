package exec

import (
	"fmt"

	"github.com/dgathogo/zenithdb/internal/jsonb"
	"github.com/dgathogo/zenithdb/internal/prql"
)

// evalJSONGet implements `json.get path doc`: extracts the value at path from
// a JSONB (or JSON text) document and returns a native Go scalar or JSON string.
// Missing keys, out-of-range array elements, and container mismatches yield NULL.
func evalJSONGet(c *prql.Call, ctx *EvalContext) (any, error) {
	if len(c.Args) != 2 {
		return nil, fmt.Errorf("json.get expects 2 arguments, got %d", len(c.Args))
	}
	pathVal, err := Eval(c.Args[0].Value, ctx)
	if err != nil {
		return nil, err
	}
	if pathVal == nil {
		return nil, nil
	}
	path, ok := pathVal.(string)
	if !ok {
		return nil, fmt.Errorf("%w: json.get path expected string, got %T", ErrTypeMismatch, pathVal)
	}
	docVal, err := Eval(c.Args[1].Value, ctx)
	if err != nil {
		return nil, err
	}
	if docVal == nil {
		return nil, nil
	}
	var raw []byte
	switch v := docVal.(type) {
	case []byte:
		raw = v
	case string:
		raw, err = jsonb.Encode([]byte(v))
		if err != nil {
			return nil, fmt.Errorf("%w: json.get document: %w", ErrTypeMismatch, err)
		}
	default:
		return nil, fmt.Errorf("%w: json.get document expected json/text, got %T", ErrTypeMismatch, docVal)
	}
	leaf, err := jsonb.GetPath(raw, path)
	if err != nil || leaf == nil {
		return nil, err
	}
	return jsonb.DecodeScalar(leaf)
}
