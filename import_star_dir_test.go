package scriptling

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

func evalScopeString(t *testing.T, p *Scriptling, code string) (string, error) {
	t.Helper()
	result, err := p.Eval(code)
	if err != nil {
		return "", err
	}
	if s, ok := result.(*object.String); ok {
		return s.StringValue(), nil
	}
	return result.Inspect(), nil
}

func TestFromImportStar(t *testing.T) {
	p := New()
	stdlib.RegisterAll(p)
	if err := p.RegisterScriptLibrary("withall", `
__all__ = ["pub", "_shown"]
def pub(): return "pub"
def _shown(): return "shown"
def hidden(): return "hidden"
`); err != nil {
		t.Fatal(err)
	}
	if err := p.RegisterScriptLibrary("plain", `
def a(): return "a"
_private = 1
`); err != nil {
		t.Fatal(err)
	}
	if err := p.RegisterScriptLibrary("badall", `__all__ = ["missing"]`); err != nil {
		t.Fatal(err)
	}

	got, err := evalScopeString(t, p, `
from math import *
from withall import *
from plain import *
r = [str(sqrt(16)), pub(), _shown(), a()]
for name in ["hidden", "_private", "withall", "plain", "math"]:
    r.append(name + "=" + str(name in dir()))
",".join(r)`)
	if err != nil {
		t.Fatal(err)
	}
	want := "4.0,pub,shown,a,hidden=False,_private=False,withall=False,plain=False,math=False"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}

	// A module that binds its own name keeps it: from datetime import *.
	got, err = evalScopeString(t, p, `
from datetime import *
str(datetime(2026, 1, 2).year)`)
	if err != nil || got != "2026" {
		t.Fatalf("from datetime import *: got %q %v", got, err)
	}

	// import * inside a function is a SyntaxError, as in Python.
	got, err = evalScopeString(t, p, `
def f():
    from math import *
try:
    f()
    r = "no error"
except SyntaxError as e:
    r = str(e)
r`)
	if err != nil || !strings.Contains(got, "only allowed at module level") {
		t.Fatalf("import * in a function: got %q %v", got, err)
	}

	if _, err := p.Eval(`from badall import *`); err == nil || !strings.Contains(err.Error(), "has no attribute 'missing'") {
		t.Fatalf("__all__ naming a missing name: got %v", err)
	}
	if _, err := p.Eval(`from . import *`); err == nil {
		t.Fatal("from . import * should be a parse error")
	}
	// It cannot reach a library the host did not register.
	if _, err := p.Eval(`from os import *`); err == nil {
		t.Fatal("from os import * should fail when os is not registered")
	}
}

func TestDirNoArguments(t *testing.T) {
	p := New()
	got, err := evalScopeString(t, p, `
x = 1
def f(a):
    b = 2
    return ",".join(dir())
f(0) + "|" + str("x" in dir()) + "|" + str("f" in dir()) + "|" + str("len" in dir())`)
	if err != nil {
		t.Fatal(err)
	}
	if got != "a,b|True|True|False" {
		t.Fatalf("got %q, want a,b|True|True|False", got)
	}
}

func TestNamedUnicodeEscape(t *testing.T) {
	p := New()
	got, err := evalScopeString(t, p, `"\N{BULLET} " + "\N{em dash}" + f"{1}\N{BULLET}" + b"\N{BULLET}".decode()`)
	if err != nil {
		t.Fatal(err)
	}
	if got != "• —1•\\N{BULLET}" {
		t.Fatalf("got %q", got)
	}
}
