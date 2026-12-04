package scriptling

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling/stdlib"
)

// TestEnumMixinRejected: a str, int or float mixin is accepted only before
// an Enum base (or int before Flag); other bases, and a second ordinary
// base, are the multiple-inheritance error. tests/test_scripts/
// enum_mixin_test.py covers the accepted forms.
func TestEnumMixinRejected(t *testing.T) {
	for _, src := range []string{
		"class Foo:\n    pass\nclass X(str, Foo):\n    pass\n",
		"import enum\nclass B(enum.Enum):\n    pass\nclass X(str, B):\n    A = 'a'\n",
		"import enum\nclass X(int, enum.IntEnum):\n    A = 1\n",
		"import enum\nclass X(str, enum.StrEnum):\n    A = 'a'\n",
		"import enum\nclass X(str, enum.Flag):\n    A = 1\n",
		"import enum\nclass X(float, enum.IntFlag):\n    A = 1\n",
		"class A:\n    pass\nclass B:\n    pass\nclass X(A, B):\n    pass\n",
		"import enum\nclass X(str, int):\n    pass\n",
		"import enum\nclass X(str, enum.Enum, int):\n    pass\n",
	} {
		p := New()
		stdlib.RegisterAll(p)
		_, err := p.Eval(src)
		if err == nil || !strings.Contains(err.Error(), "multiple inheritance is not supported") {
			t.Errorf("%q: got %v, want the multiple inheritance error", src, err)
		}
	}
}
