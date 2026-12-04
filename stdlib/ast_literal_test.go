package stdlib_test

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/stdlib"
)

// pyCase is a script whose last expression is compared with want: its
// Inspect() form, which is repr() except that a str shows without quotes.
type pyCase struct {
	name, script, want string
}

func runPyCases(t *testing.T, newInterp func() *scriptling.Scriptling, prelude string, cases []pyCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newInterp()
			result, err := p.Eval(prelude + "\n" + c.script)
			if err != nil {
				t.Fatalf("eval: %v\nscript:\n%s", err, c.script)
			}
			if got := result.Inspect(); got != c.want {
				t.Fatalf("got  %s\nwant %s\nscript:\n%s", got, c.want, c.script)
			}
		})
	}
}

// pyErr returns a script fragment evaluating to "Type: message" for the
// exception expr raises, or "no error".
func pyErr(expr string) string {
	return "try:\n    " + expr + "\n    r = 'no error'\nexcept Exception as e:\n    r = type(e).__name__ + ': ' + str(e)\nr"
}

func TestASTLiteralEvalValues(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import ast", []pyCase{
		{"dict", `ast.literal_eval("{'a': [1, 2.5, -3], 'b': (True, None)}")`, "{'a': [1, 2.5, -3], 'b': (True, None)}"},
		{"set", `ast.literal_eval("{1, 2, 2}")`, "{1, 2}"},
		{"empty set", `ast.literal_eval("set()")`, "set()"},
		{"empties", `[ast.literal_eval("()"), ast.literal_eval("[]"), ast.literal_eval("{}")]`, "[(), [], {}]"},
		{"bare tuple", `ast.literal_eval("1, 'two'")`, "(1, 'two')"},
		{"bytes", `ast.literal_eval("b'\\x00ab'")`, `b'\x00ab'`},
		{"string concat", `ast.literal_eval("'a' 'b'")`, "ab"},
		{"unary", `[ast.literal_eval("-0.5"), ast.literal_eval("+7"), ast.literal_eval("-(3)")]`, "[-0.5, 7, -3]"},
		{"hex and underscores", `[ast.literal_eval("0x1F"), ast.literal_eval("1_000")]`, "[31, 1000]"},
		{"whitespace", `ast.literal_eval("  \t[1,\n 2]\n  ")`, "[1, 2]"},
		{"leading newline", `ast.literal_eval("\n  42")`, "42"},
		{"bytes argument", `ast.literal_eval(b"[1]")`, "[1]"},
		{"keyword argument", `ast.literal_eval(node_or_string="None")`, "None"},
		{"nested", `ast.literal_eval("[[[[1]]], {'k': {'j': (1,)}}]")`, "[[[[1]]], {'k': {'j': (1,)}}]"},
		{"duplicate dict key", `ast.literal_eval("{1: 'a', 1: 'b'}")`, "{1: 'b'}"},
		{"min int", `[ast.literal_eval("-9223372036854775808"), ast.literal_eval(" - 0x8000_0000_0000_0000 ")]`, "[-9223372036854775808, -9223372036854775808]"},
		{"ellipsis", `[ast.literal_eval("..."), ast.literal_eval("... # stub"), ast.literal_eval("[..., (...,)]"), ast.literal_eval("...") is ...]`, "[Ellipsis, Ellipsis, [Ellipsis, (Ellipsis,)], True]"},
	})
}

// literal_eval never evaluates: anything but a literal is ValueError, and
// nothing the text names is looked up or called.
func TestASTLiteralEvalRejectsNonLiterals(t *testing.T) {
	cases := map[string]string{
		"x":                     "Name",
		"__import__('os')":      "Call",
		"open('/etc/passwd')":   "Call",
		"set([1])":              "Call",
		"set(x=1)":              "Call",
		"1 + 2":                 "BinOp",
		"2 ** 1000":             "BinOp",
		"'a' * 10":              "BinOp",
		"1 < 2":                 "Compare",
		"True and False":        "BoolOp",
		"not 1":                 "UnaryOp",
		"~1":                    "UnaryOp",
		"--1":                   "UnaryOp",
		"-True":                 "UnaryOp",
		"-'a'":                  "UnaryOp",
		"a.b":                   "Attribute",
		"(1).real":              "Attribute",
		"[1][0]":                "Subscript",
		"[x for x in range(3)]": "ListComp",
		"{x: 1 for x in 'ab'}":  "DictComp",
		"{x for x in 'ab'}":     "SetComp",
		"lambda: 1":             "Lambda",
		"f'{1}'":                "JoinedStr",
		"1 if True else 2":      "IfExp",
		"[1, x]":                "Name",
		"{'a': f()}":            "Call",
		"(y := 1)":              "NamedExpr",
		"[*a]":                  "Starred",
		"{**a}":                 "Name",
		"print('side effect')":  "Call",
		"[1, 2, exit(1)]":       "Call",
		"{'k': __builtins__}":   "Name",
		"{(lambda: 0)(): 1}":    "Call",
		"(1, 2) + (3,)":         "BinOp",
		"globals()":             "Call",
		"{}.__class__":          "Attribute",
		"'%s' % 1":              "BinOp",
		"[1][0:1]":              "Subscript",
		"None.x":                "Attribute",
		"b'a' if 1 else None":   "IfExp",
	}
	p := newStdlibOnly()
	for src, node := range cases {
		p.SetVar("src", src)
		result, err := p.Eval("import ast\n" + pyErr("ast.literal_eval(src)"))
		if err != nil {
			t.Fatalf("%q: eval: %v", src, err)
		}
		want := "ValueError: malformed node or string: <ast." + node + " object>"
		if got, _ := result.AsString(); got != want {
			t.Errorf("literal_eval(%q) = %q, want %q", src, got, want)
		}
	}
}

func TestASTLiteralEvalErrors(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import ast", []pyCase{
		{"statement", pyErr(`ast.literal_eval("x = 1")`), "SyntaxError: invalid syntax: literal_eval takes a single expression"},
		{"two statements", pyErr(`ast.literal_eval("1; 2")`), "SyntaxError: invalid syntax: literal_eval takes a single expression"},
		{"bad syntax", pyErr(`ast.literal_eval("[1,")`) + ".startswith('SyntaxError')", "True"},
		{"empty", pyErr(`ast.literal_eval("")`) + ".startswith('SyntaxError')", "True"},
		{"Ellipsis name", pyErr(`ast.literal_eval("Ellipsis")`), "ValueError: malformed node or string: <ast.Name object>"},
		{"null byte", pyErr(`ast.literal_eval("1\x00")`), "SyntaxError: source code string cannot contain null bytes"},
		{"unhashable key", pyErr(`ast.literal_eval("{[1]: 2}")`) + ".startswith('TypeError')", "True"},
		{"unhashable member", pyErr(`ast.literal_eval("{[1]}")`) + ".startswith('TypeError')", "True"},
		{"unhashable in tuple key", pyErr(`ast.literal_eval("{(1, [2]): 3}")`), "TypeError: unhashable type: 'list'"},
		{"unhashable in tuple member", pyErr(`ast.literal_eval("{(1, (2, {})),}")`), "TypeError: unhashable type: 'dict'"},
		{"not a string", pyErr(`ast.literal_eval(5)`) + ".startswith('TypeError')", "True"},
		{"no argument", pyErr(`ast.literal_eval()`) + ".startswith('TypeError')", "True"},
	})
}

// Deeply nested input is a catchable error, never a stack overflow.
func TestASTLiteralEvalNestingLimit(t *testing.T) {
	p := newStdlibOnly()
	for _, n := range []int{150, 250, 5000, 200000} {
		p.SetVar("src", strings.Repeat("[", n)+strings.Repeat("]", n))
		result, err := p.Eval("import ast\n" + pyErr("ast.literal_eval(src)"))
		if err != nil {
			t.Fatalf("depth %d: eval: %v", n, err)
		}
		got, _ := result.AsString()
		if n <= 150 {
			if got != "no error" {
				t.Errorf("depth %d: %s", n, got)
			}
			continue
		}
		if !strings.HasPrefix(got, "SyntaxError") && !strings.HasPrefix(got, "ValueError") {
			t.Errorf("depth %d: want a SyntaxError or ValueError, got %s", n, got)
		}
	}
}

// The value limit applies to what literal_eval builds.
func TestASTLiteralEvalValueLimit(t *testing.T) {
	p := scriptling.New(scriptling.WithMaxValueBytes(4096))
	stdlib.RegisterAll(p)
	// 2000 elements need 2000 slots, far more than 4 KB.
	p.SetVar("src", "["+strings.Repeat("0,", 2000)+"]")
	result, err := p.Eval("import ast\n" + pyErr("ast.literal_eval(src)"))
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got, _ := result.AsString(); !strings.HasPrefix(got, "MemoryError") {
		t.Fatalf("want a MemoryError, got %s", got)
	}
}
