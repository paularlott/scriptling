package toolspec

import (
	"encoding/json"
	"math"

	"github.com/paularlott/mcp/toolmetadata"
)

// ParamTypes maps each declared parameter's name to its type string, for
// TypedToolArgs. A nil or empty list gives a nil map.
func ParamTypes(declared []toolmetadata.ToolParameter) map[string]string {
	if len(declared) == 0 {
		return nil
	}
	types := make(map[string]string, len(declared))
	for _, p := range declared {
		types[p.Name] = p.Type
	}
	return types
}

// TypedToolArgs returns a copy of a tool call's JSON arguments with each one
// converted to its declared type, the way a script expects to receive it:
// an integer parameter as an int (JSON decodes every number as a float64, so
// 7 would otherwise arrive as 7.0), a number parameter as a float (2 is 2.0),
// and arrays of either element by element. Arguments without a declared
// numeric type, and anything nested inside them, are converted as Python's
// json module would (whole numbers become ints, see PythonStyleJSONNumbers).
// The server has already validated the arguments against the schema, so a
// value that doesn't fit its type is passed through unchanged.
func TypedToolArgs(args map[string]any, types map[string]string) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		switch types[k] {
		case "int", "integer":
			out[k] = jsonInt(v)
		case "float", "number":
			out[k] = jsonFloat(v)
		case "array:int", "array:integer":
			out[k] = mapJSONList(v, jsonInt)
		case "array:float", "array:number":
			out[k] = mapJSONList(v, jsonFloat)
		default:
			out[k] = PythonStyleJSONNumbers(v)
		}
	}
	return out
}

// jsonInt converts a JSON-decoded whole number to int64.
func jsonInt(v any) any {
	switch t := v.(type) {
	case float64:
		if t == math.Trunc(t) && t >= math.MinInt64 && t < math.MaxInt64 {
			return int64(t)
		}
		return t
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		if f, err := t.Float64(); err == nil {
			return jsonInt(f)
		}
		return v
	case int:
		return int64(t)
	default:
		return v
	}
}

// jsonFloat converts a JSON-decoded number to float64.
func jsonFloat(v any) any {
	switch t := v.(type) {
	case float64:
		return t
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return f
		}
		return v
	case int:
		return float64(t)
	case int64:
		return float64(t)
	default:
		return v
	}
}

// mapJSONList applies conv to every element of a JSON array, returning a new
// slice; a value that isn't an array is passed through.
func mapJSONList(v any, conv func(any) any) any {
	list, ok := v.([]any)
	if !ok {
		return PythonStyleJSONNumbers(v)
	}
	out := make([]any, len(list))
	for i, elem := range list {
		out[i] = conv(elem)
	}
	return out
}

// PythonStyleJSONNumbers converts JSON-decoded values in place the way
// Python's json module presents them: whole numbers become integers, the
// rest stay floats, recursively through maps and slices. Go's encoding/json
// decodes every number as float64, so tool arguments like {"n": 21} would
// otherwise reach script functions as floats (n * 2 == 42.0).
func PythonStyleJSONNumbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, elem := range t {
			t[k] = PythonStyleJSONNumbers(elem)
		}
		return t
	case []any:
		for i, elem := range t {
			t[i] = PythonStyleJSONNumbers(elem)
		}
		return t
	case float64:
		if t == float64(int64(t)) {
			return int64(t)
		}
		return t
	default:
		return v
	}
}
