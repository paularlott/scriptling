package scriptling_test

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/runtime"
	"github.com/paularlott/scriptling/stdlib"
)

// A class built in Go (struct.Struct) is shared by every interpreter in the
// process, so a script must not be able to change it: if it could, one
// interpreter would hijack another's calls (and race on the method map).
func TestGoClassImmutableAcrossInterpreters(t *testing.T) {
	newInterp := func() *scriptling.Scriptling {
		p := scriptling.New()
		stdlib.RegisterAll(p)
		runtime.RegisterFutures(p)
		return p
	}
	a, b := newInterp(), newInterp()

	for _, src := range []string{
		"import struct\nstruct.Struct.pack = lambda self, *a: b'hijacked'",
		"import struct\ndel struct.Struct.pack",
		"import concurrent.futures as cf\ntype(cf.wait([])).x = 1",
		"import collections\ncollections.OrderedDict.x = 1",
	} {
		_, err := a.Eval(src)
		if err == nil || !strings.Contains(err.Error(), "immutable type") {
			t.Fatalf("%q: err = %v, want an immutable type TypeError", src, err)
		}
	}

	res, err := b.Eval("import struct\nstruct.Struct('<i').pack(1234) == struct.pack('<i', 1234)")
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := res.AsBool(); !ok {
		t.Fatal("struct.Struct.pack was changed by another interpreter")
	}

	// Classes a script defines, including subclasses of Go classes and of
	// dict, namedtuples and their instances, stay mutable.
	if _, err := a.Eval(`
import struct, collections
class S(struct.Struct):
    pass
class D(dict):
    pass
S.pack = lambda self, *a: b'mine'
D.x = 1
del D.x
P = collections.namedtuple("P", "x y")
P.extra = 2
s = S('<i')
s.y = 3
assert S('<i').pack(1) == b'mine' and P.extra == 2 and s.y == 3
`); err != nil {
		t.Fatal(err)
	}
}
