package scriptling

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling/stdlib"
)

// runLines evaluates code, which prints lines, and returns the output.
func runLines(t *testing.T, code string) string {
	t.Helper()
	p := New()
	stdlib.RegisterAll(p)
	var out strings.Builder
	p.SetOutputWriter(&out)
	if _, err := p.Eval(code); err != nil {
		t.Fatalf("eval: %v\noutput so far:\n%s", err, out.String())
	}
	return out.String()
}

func TestDictSubclass(t *testing.T) {
	got := runLines(t, `
import json, copy
class Config(dict):
    def __getattr__(self, name):
        try:
            return self[name]
        except KeyError:
            raise AttributeError(name)
    def __setitem__(self, k, v):
        super().__setitem__(k.lower(), v)

c = Config({"A": 1}, b=2)
c["X"] = 9
print(c, c.x, len(c), "x" in c, isinstance(c, dict), type(c).__name__)
print(json.dumps(c), dict(c) == {"A": 1, "b": 2, "x": 9})
print(c == {"A": 1, "b": 2, "x": 9}, {"A": 1, "b": 2, "x": 9} == c)
def f(**kw): return sorted(kw)
print(f(**c), list(c), sorted(c.items()))
c.update({"Y": 1})
print("Y" in c)
c2 = copy.copy(c)
c2["new"] = 1
print("new" in c, "new" in c2, type(c2).__name__)

class Zero(dict):
    def __missing__(self, k):
        return 0
z = Zero()
z["a"] += 1
print(z, z["missing"], z.get("missing"))

class Plain(dict):
    pass
p = Plain(a=1)
p.attr = 5
print(p, p.attr, f"{p}")
d = {"k": 1}
d.update(Plain(z=3))
print(d)
`)
	want := `{'A': 1, 'b': 2, 'x': 9} 9 3 True True Config
{"A": 1, "b": 2, "x": 9} True
True True
['A', 'b', 'x'] ['A', 'b', 'x'] [('A', 1), ('b', 2), ('x', 9)]
True
False True Config
{'a': 1} 0 None
{'a': 1} 5 {'a': 1}
{'k': 1, 'z': 3}
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestListSubclass(t *testing.T) {
	got := runLines(t, `
import json
class Stack(list):
    def push(self, x):
        self.append(x)
    def __repr__(self):
        return "Stack(" + super().__repr__() + ")"

s = Stack([1, 2])
s.push(3)
s += [4]
print(s, s[1:3], s[-1], len(s), sum(s), sorted(s, reverse=True))
print(isinstance(s, list), type(s).__name__, s == [1, 2, 3, 4], [1, 2, 3, 4] == s)
del s[0]
s[0] = 20
del s[1:2]
print(s, list(reversed(s)), 4 in s, bool(Stack()), json.dumps(s), s + [5], s * 2)
print(", ".join(Stack(["a", "b"])), max(Stack([3, 7])), [x * 2 for x in Stack([1, 2])])
s *= 2
print(s, type(s).__name__)
`)
	want := `Stack([1, 2, 3, 4]) [2, 3] 4 4 10 [4, 3, 2, 1]
True Stack True True
Stack([20, 4]) [4, 20] True False [20, 4] [20, 4, 5] [20, 4, 20, 4]
a, b 7 [2, 4]
Stack([20, 4, 20, 4]) Stack
`
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestBuiltinSubclassLimits(t *testing.T) {
	// The items are held in an ordinary list, so the value-size limit
	// applies as it does to a list.
	p := New()
	p.SetMaxValueBytes(1 << 16)
	_, err := p.Eval(`
class L(list):
    pass
l = L([0])
for i in range(20):
    l += l
`)
	if err == nil || !strings.Contains(err.Error(), "MemoryError") && !strings.Contains(strings.ToLower(err.Error()), "too large") {
		t.Fatalf("growing a list subclass past the limit: got %v, want a MemoryError", err)
	}
}

func TestBuiltinSubclassAndBytearrayCopy(t *testing.T) {
	got := runLines(t, `
import copy
class L(list):
    pass
inner = [1]
l = L([inner, 2])
l.tag = "t"
s = copy.copy(l)
d = copy.deepcopy(l)
s.append(3)
d[0].append(9)
print(l, s, d, type(d).__name__, d.tag, s[0] is inner, d[0] is inner)
b = bytearray(b"ab")
b2 = copy.copy(b)
b3 = copy.deepcopy(b)
b2[0] = 65
b3.append(67)
print(b, b2, b3)
`)
	want := "[[1], 2] [[1], 2, 3] [[1, 9], 2] L t True False\nbytearray(b'ab') bytearray(b'Ab') bytearray(b'abC')\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
