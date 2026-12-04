package stdlib_test

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling/internal/scripttest"
)

// The expected values are CPython 3.15's output. For an exception that was
// raised and caught CPython also prints a "Traceback (most recent call
// last):" header and File lines; Scriptling exceptions carry no frames
// (__traceback__ is None), so those sections are absent and everything else
// matches: the exception lines, the chain order and the separators.
func TestTracebackMatchesCPython(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import traceback, io", []pyCase{
		{"format_exc outside except", `traceback.format_exc()`, `NoneType: None
`},
		{"format_exception value", `traceback.format_exception(ValueError("bad"))`, `['ValueError: bad\n']`},
		{"format_exception triple", `e = ValueError("bad")
traceback.format_exception(ValueError, e, None)`, `['ValueError: bad\n']`},
		{"format_exception_only", `traceback.format_exception_only(ValueError("bad"))`, `['ValueError: bad\n']`},
		{"format_exception_only pair", `e = ValueError("bad")
traceback.format_exception_only(ValueError, e)`, `['ValueError: bad\n']`},
		{"no message", `traceback.format_exception(ValueError(""))`, `['ValueError\n']`},
		{"KeyError message", `traceback.format_exception(KeyError(""))`, `["KeyError: ''\n"]`},
		{"several args", `traceback.format_exception(ValueError("a", 2))`, `["ValueError: ('a', 2)\n"]`},
		{"None", `traceback.format_exception(None)`, `['NoneType: None\n']`},
		{"user class", `class MyErr(ValueError):
    pass
[traceback.format_exception(MyErr("y")), traceback.format_exception_only(MyErr("z"))]`, `[['MyErr: y\n'], ['MyErr: z\n']]`},
		{"raise from", `def f():
    raise ValueError("bad")
try:
    try:
        f()
    except ValueError as e:
        raise KeyError("k") from e
except KeyError:
    s = traceback.format_exc()
s`, "ValueError: bad\n\nThe above exception was the direct cause of the following exception:\n\nKeyError: 'k'\n"},
		{"raise from list", `try:
    try:
        raise ValueError("bad")
    except ValueError as e:
        raise KeyError("k") from e
except KeyError as e:
    lines = traceback.format_exception(e)
lines`, `['ValueError: bad\n', '\nThe above exception was the direct cause of the following exception:\n\n', "KeyError: 'k'\n"]`},
		{"context", `try:
    try:
        1/0
    except ZeroDivisionError:
        raise RuntimeError("during")
except RuntimeError:
    buf = io.StringIO()
    traceback.print_exc(file=buf)
buf.getvalue()`, "ZeroDivisionError: division by zero\n\nDuring handling of the above exception, another exception occurred:\n\nRuntimeError: during\n"},
		{"chain=False", `try:
    try:
        1/0
    except ZeroDivisionError:
        raise RuntimeError("during")
except RuntimeError as e:
    r = [traceback.format_exc(chain=False), traceback.format_exception(e, chain=False)]
r`, `['RuntimeError: during\n', ['RuntimeError: during\n']]`},
		{"from None", `try:
    try:
        1/0
    except ZeroDivisionError:
        raise ValueError("x") from None
except ValueError as e:
    r = traceback.format_exception(type(e), e, e.__traceback__)
r`, `['ValueError: x\n']`},
		{"three deep", `try:
    try:
        try:
            raise TypeError("one")
        except TypeError as a:
            raise ValueError("two") from a
    except ValueError:
        raise KeyError("three")
except KeyError:
    s = traceback.format_exc()
s`, "TypeError: one\n\nThe above exception was the direct cause of the following exception:\n\nValueError: two\n\nDuring handling of the above exception, another exception occurred:\n\nKeyError: 'three'\n"},
		{"runtime errors", `r = []
try:
    {}["zz"]
except KeyError:
    r.append(traceback.format_exc())
try:
    [][3]
except IndexError:
    r.append(traceback.format_exc())
try:
    int("q")
except ValueError as e:
    r.append(traceback.format_exception_only(e)[0])
r`, `["KeyError: 'zz'\n", 'IndexError: list index out of range\n', "ValueError: invalid literal for int() with base 10: 'q'\n"]`},
		{"from a helper", `def helper():
    return traceback.format_exc()
try:
    raise TypeError("in helper")
except TypeError:
    s = helper()
s`, "TypeError: in helper\n"},
		{"after the handler", `try:
    raise TypeError("gone")
except TypeError:
    pass
traceback.format_exc()`, "NoneType: None\n"},
		{"print_exception to file", `buf = io.StringIO()
traceback.print_exception(ValueError("v"), file=buf)
buf.getvalue()`, "ValueError: v\n"},
		{"no frames", `[traceback.extract_tb(None), traceback.format_tb(None), traceback.print_tb(None)]`, `[[], [], None]`},
		{"value without tb", pyErr(`traceback.format_exception(ValueError, ValueError("x"))`), "ValueError: Both or neither of value and tb must be given"},
		{"exc is positional-only", pyErr(`traceback.format_exception(exc=ValueError("x"))`), "TypeError: format_exception() got an unexpected keyword argument 'exc'"},
		{"traceback object rejected", pyErr(`traceback.format_tb(5)`), "TypeError: format_tb() expected a traceback object or None, got int (Scriptling exceptions have no traceback: __traceback__ is None)"},
	})
}

// print_exc() and print_exception() without file= write to the script's
// standard error, never to standard output.
func TestTracebackPrintsToStderr(t *testing.T) {
	p := newStdlibOnly()
	p.EnableOutputCapture()
	var stderr strings.Builder
	p.SetErrorWriter(&stderr)
	scripttest.Eval(t, p, `import traceback
try:
    raise ValueError("to stderr")
except ValueError as e:
    traceback.print_exc()
    traceback.print_exception(e)
traceback.print_exc()`)
	if got, want := stderr.String(), "ValueError: to stderr\nValueError: to stderr\nNoneType: None\n"; got != want {
		t.Errorf("stderr %q, want %q", got, want)
	}
	if out := p.GetOutput(); out != "" {
		t.Errorf("stdout %q, want nothing", out)
	}
}

// A cycle of __context__ links (an exception raised while handling itself,
// via re-raise) terminates.
func TestTracebackChainCycle(t *testing.T) {
	p := newStdlibOnly()
	got := scripttest.EvalString(t, p, `import traceback
a = ValueError("a")
b = KeyError("b")
try:
    try:
        raise a
    except ValueError:
        raise b
except KeyError:
    pass
try:
    try:
        raise b
    except KeyError:
        raise a
except ValueError:
    s = traceback.format_exc()
s`)
	if !strings.HasSuffix(got, "ValueError: a\n") || strings.Count(got, "ValueError: a") != 1 {
		t.Errorf("cyclic chain formatted as %q", got)
	}
}
