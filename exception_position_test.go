package scriptling

import (
	"strings"
	"sync"
	"testing"

	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

// Raised exceptions record the file, line and function they were raised in,
// as errors from the interpreter do; traceback shows that frame, and an
// uncaught one names it in the error the host gets.

func positionInterp(t *testing.T) *Scriptling {
	t.Helper()
	p := New()
	stdlib.RegisterAll(p)
	p.SetSourceFile("main.py")
	if err := p.RegisterScriptLibrary("helper", `
def bad_div():
    x = 1
    return x / 0

def bad_raise():
    raise ValueError("from helper")

def catches():
    try:
        raise KeyError("inside")
    except KeyError as e:
        return e
`); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExceptionPositionInTraceback(t *testing.T) {
	p := positionInterp(t)
	got, err := evalScopeString(t, p, `import traceback, helper

def frame():
    lines = traceback.format_exc().splitlines()
    return lines[1].strip() if len(lines) > 2 else lines[0]

def inner():
    raise ValueError("bad")

def outer():
    inner()

class K:
    def method(self):
        raise AttributeError("m")

def same():
    try:
        raise KeyError("k")
    except KeyError as e:
        return e

def gen():
    yield 1
    raise RuntimeError("g")

r = []
for fn in [outer, helper.bad_div, helper.bad_raise, lambda: [][1], K().method, lambda: list(gen())]:
    try:
        fn()
    except Exception:
        r.append(frame())

stored = same()
def reraise():
    raise stored
try:
    reraise()
except KeyError:
    r.append(frame())

try:
    raise TypeError("top")
except TypeError:
    r.append(frame())

kept = helper.catches()
try:
    raise kept
except KeyError:
    r.append(frame())

"\n".join(r)`)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		`File "main.py", line 8, in inner`,
		`File "helper", line 4, in bad_div`,
		`File "helper", line 7, in bad_raise`,
		`File "main.py", line 28, in <lambda>`,
		`File "main.py", line 15, in method`,
		`File "main.py", line 25, in gen`,
		`File "main.py", line 19, in same`,
		`File "main.py", line 43, in <module>`,
		`File "helper", line 11, in catches`,
	}, "\n")
	if got != want {
		t.Fatalf("frames:\n%s\nwant:\n%s", got, want)
	}
}

func TestUncaughtExceptionPositionForHost(t *testing.T) {
	p := positionInterp(t)
	for _, c := range []struct{ code, msg, file, fn string }{
		{"def f():\n    raise ValueError('bad')\nf()", "bad (main.py:2)", "main.py", "f"},
		{"import helper\nhelper.bad_raise()", "from helper (helper:7)", "helper", "bad_raise"},
		{"import helper\nhelper.bad_div()", "division by zero (helper:4)", "", ""},
		{"x = 1\nraise KeyError('top')", "'top' (main.py:2)", "main.py", ""},
	} {
		obj, err := p.Eval(c.code)
		if err == nil || !strings.HasSuffix(err.Error(), c.msg) {
			t.Errorf("%q: error %v, want it to end %q", c.code, err, c.msg)
			continue
		}
		if c.file == "" {
			continue // an internal error: the position is on the *object.Error
		}
		exc, ok := obj.(*object.Exception)
		if !ok {
			t.Errorf("%q: result %T, want *object.Exception", c.code, obj)
			continue
		}
		if file, line, fn := exc.Position(); file != c.file || fn != c.fn || line == 0 {
			t.Errorf("%q: position %s:%d in %q, want %s in %q", c.code, file, line, fn, c.file, c.fn)
		}
	}
}

// StopIteration ends iteration and is never positioned; generators share
// one exhausted StopIteration, so recording a position on it would be a
// write to state shared by every interpreter in the process.
func TestExhaustedGeneratorsAcrossInterpretersRace(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := New()
			if _, err := p.Eval(`
def g():
    yield 1
total = 0
for _ in range(200):
    it = g()
    total += sum(it)
    try:
        next(it)
    except StopIteration:
        total += 1
`); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}
