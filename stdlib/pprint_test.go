package stdlib_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/paularlott/scriptling/internal/scripttest"
)

type pprintGoldenCase struct {
	Name string `json:"name"`
	Code string `json:"code"`
	Want string `json:"want"`
}

// Every case in testdata/pprint/cases.py formats exactly as CPython 3.15's
// pprint does. Regenerate golden.json with testdata/pprint/gen.py.
func TestPprintMatchesCPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/pprint/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []pprintGoldenCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 50 {
		t.Fatalf("golden data has only %d cases", len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			p := newStdlibOnly()
			if _, err := p.Eval("import pprint, re\n" + c.Code); err != nil {
				t.Fatalf("eval: %v\ncode:\n%s", err, c.Code)
			}
			s, objErr := p.GetVarAsString("out")
			if objErr != nil {
				t.Fatalf("out: %v", objErr)
			}
			if s != c.Want {
				t.Errorf("code:\n%s\ngot:\n%s\nwant:\n%s", c.Code, s, c.Want)
			}
		})
	}
}

// pprint() with no stream writes to the script's standard output, and the
// recursion marker carries the same id() a script sees.
func TestPprintStdoutAndRecursionID(t *testing.T) {
	p := newStdlibOnly()
	p.EnableOutputCapture()
	scripttest.Eval(t, p, "import pprint\npprint.pprint({'b': 1, 'a': [1, 2]})\npprint.pp({'b': 1, 'a': 2})")
	if got, want := p.GetOutput(), "{'a': [1, 2], 'b': 1}\n{'b': 1, 'a': 2}\n"; got != want {
		t.Errorf("output %q, want %q", got, want)
	}
	if got := scripttest.EvalString(t, p, "x = [1]\nx.append(x)\nstr(pprint.saferepr(x) == '[1, <Recursion on list with id=%d>]' % id(x))"); got != "True" {
		t.Errorf("recursion id does not match id(): %s", got)
	}
}

// A value whose formatted text is far larger than itself (one list shared
// many times over) stops at the output limit instead of building the text.
func TestPprintOutputLimit(t *testing.T) {
	p := newStdlibOnly()
	p.SetMaxValueBytes(1 << 20)
	_, err := p.Eval("import pprint\nx = ['a' * 50] * 20\nfor _ in range(6):\n    x = [x] * 20\npprint.pformat(x)")
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want an output-too-large MemoryError", err)
	}
	_, err = p.Eval("import pprint\nx = ['a' * 50] * 20\nfor _ in range(6):\n    x = [x] * 20\npprint.saferepr(x)")
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("saferepr err = %v, want an output-too-large MemoryError", err)
	}
}

func TestPprintArgumentErrors(t *testing.T) {
	p := newStdlibOnly()
	for _, src := range []string{
		"pprint.pformat()",
		"pprint.pformat(1, bogus=2)",
		"pprint.pformat(1, 2, 3, 4, 5)",
		"pprint.pformat(1, indent='x')",
		"pprint.pprint(1, stream=5)",
	} {
		if _, err := p.Eval("import pprint\n" + src); err == nil {
			t.Errorf("%s: no error", src)
		}
	}
}

// Formatting a value whose text is exponentially larger than itself stops at
// the call's deadline when no size limit is set.
func TestPprintHonoursDeadline(t *testing.T) {
	expectDeadline(t, "import pprint\nx = ['a' * 50] * 30\nfor _ in range(8):\n    x = [x] * 30\npprint.pformat(x)\n")
	expectDeadline(t, "import pprint\nx = ['a' * 50] * 30\nfor _ in range(8):\n    x = [x] * 30\npprint.saferepr(x)\n")
}
