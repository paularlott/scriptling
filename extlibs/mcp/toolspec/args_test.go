package toolspec

import "testing"

func TestTypedToolArgs(t *testing.T) {
	got := TypedToolArgs(map[string]any{
		"i":     float64(7),
		"f":     float64(2),
		"ints":  []any{float64(1), float64(2)},
		"plain": map[string]any{"n": float64(21)},
	}, map[string]string{"i": "integer", "f": "number", "ints": "array:integer"})
	if v, ok := got["i"].(int64); !ok || v != 7 {
		t.Errorf("i = %#v", got["i"])
	}
	if v, ok := got["f"].(float64); !ok || v != 2 {
		t.Errorf("f = %#v", got["f"])
	}
	if list, ok := got["ints"].([]any); !ok || list[0] != int64(1) {
		t.Errorf("ints = %#v", got["ints"])
	}
	// Undeclared values are converted as Python's json module would.
	if m, ok := got["plain"].(map[string]any); !ok || m["n"] != int64(21) {
		t.Errorf("plain = %#v", got["plain"])
	}
}
