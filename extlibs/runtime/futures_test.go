package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/internal/scripttest"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

// futuresInterp is an interpreter with the standard library, the runtime
// and concurrent.futures registered.
func futuresInterp(t *testing.T, opts ...scriptling.Option) *scriptling.Scriptling {
	t.Helper()
	ResetRuntime()
	SetSandboxFactory(nil)
	p := scriptling.New(opts...)
	stdlib.RegisterAll(p)
	registerAll(p, nil)
	RegisterFutures(p)
	t.Cleanup(func() { waitTasks(t, p) })
	return p
}

func TestFuturesLibraryName(t *testing.T) {
	if FuturesLibraryName != "concurrent.futures" {
		t.Fatalf("FuturesLibraryName = %q, scripts import concurrent.futures", FuturesLibraryName)
	}
}

// The library starts concurrent work, so it exists only where the host
// registered it: not built in, not part of the standard library.
func TestFuturesNotAvailableWithoutRegister(t *testing.T) {
	p := scriptling.New()
	stdlib.RegisterAll(p)
	registerAll(p, nil)
	scripttest.ImportFails(t, p, FuturesLibraryName, "concurrent.futures is only available after RegisterFutures")

	var r recorder
	RegisterFutures(&r)
	if len(r.names) != 1 || r.names[0] != FuturesLibraryName {
		t.Fatalf("RegisterFutures registered %v, want exactly [%s]", r.names, FuturesLibraryName)
	}
}

type recorder struct{ names []string }

func (r *recorder) RegisterLibrary(lib *object.Library) { r.names = append(r.names, lib.Name()) }

func TestFuturesImportForms(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
import concurrent.futures
import concurrent.futures as cf
from concurrent.futures import ThreadPoolExecutor, Future, as_completed, wait
str([callable(concurrent.futures.ThreadPoolExecutor), cf.FIRST_COMPLETED, cf.FIRST_EXCEPTION, cf.ALL_COMPLETED, callable(as_completed)])
`)
	if want := "[True, 'FIRST_COMPLETED', 'FIRST_EXCEPTION', 'ALL_COMPLETED', True]"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFuturesSubmitMapAsCompleted(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
from concurrent.futures import ThreadPoolExecutor, as_completed
import time

def sq(x, add=0):
    time.sleep(0.005)
    return x * x + add

with ThreadPoolExecutor(max_workers=3) as ex:
    fs = {ex.submit(sq, i): i for i in range(10)}
    seen = {}
    for f in as_completed(fs):
        seen[fs[f]] = f.result()
    kw = ex.submit(sq, 3, add=1).result()
    mapped = list(ex.map(sq, range(6)))
    zipped = list(ex.map(lambda a, b: a + b, [1, 2, 3], (10, 20)))

def gen():
    yield 4
    yield 5

with ThreadPoolExecutor() as ex:
    from_gen = list(ex.map(sq, gen()))

str([sorted(seen.items()) == [(i, i * i) for i in range(10)], kw, mapped, zipped, from_gen])
`)
	if want := "[True, 10, [0, 1, 4, 9, 16, 25], [11, 22], [16, 25]]"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// An exception raised in a task is raised again by result() with its
// original type, every time, and exception() returns it as a value.
func TestFuturesExceptionKeepsType(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
from concurrent.futures import ThreadPoolExecutor

class AppError(KeyError):
    pass

def boom(kind):
    if kind == "value":
        raise ValueError("bad value")
    if kind == "app":
        raise AppError("custom")
    return 1 // 0

out = []
with ThreadPoolExecutor(2) as ex:
    fv = ex.submit(boom, "value")
    fa = ex.submit(boom, "app")
    fz = ex.submit(boom, "zero")
    for _ in range(2):
        try:
            fv.result()
        except ValueError as e:
            out.append("ValueError:" + str(e))
    try:
        fa.result()
    except LookupError as e:
        out.append("LookupError:" + type(e).__name__)
    try:
        fz.result()
    except ZeroDivisionError:
        out.append("ZeroDivisionError")
    e = fv.exception()
    out.append(isinstance(e, ValueError))
    out.append(ex.submit(boom, "none") if False else ex.submit(lambda: 5).exception())
str(out)
`)
	want := "['ValueError:bad value', 'ValueError:bad value', 'LookupError:AppError', 'ZeroDivisionError', True, None]"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFuturesMapReraisesInOrder(t *testing.T) {
	p := futuresInterp(t)
	typ, msg := scripttest.Raises(t, p, `
from concurrent.futures import ThreadPoolExecutor
def f(x):
    if x == 2:
        raise ValueError("two")
    return x
with ThreadPoolExecutor(2) as ex:
    out = []
    for r in ex.map(f, range(5)):
        out.append(r)
`)
	if typ != "ValueError" || !strings.Contains(msg, "two") {
		t.Fatalf("map raised %s %q, want ValueError two", typ, msg)
	}
}

func TestFuturesShutdownRefusesSubmit(t *testing.T) {
	p := futuresInterp(t)
	typ, msg := scripttest.Raises(t, p, `
from concurrent.futures import ThreadPoolExecutor
ex = ThreadPoolExecutor(1)
ex.submit(lambda: 1).result()
ex.shutdown()
ex.submit(lambda: 2)
`)
	if typ != "RuntimeError" || !strings.Contains(msg, "after shutdown") {
		t.Fatalf("submit after shutdown raised %s %q, want RuntimeError", typ, msg)
	}
	typ, _ = scripttest.Raises(t, p, `
from concurrent.futures import ThreadPoolExecutor
with ThreadPoolExecutor(1) as ex:
    pass
ex.submit(lambda: 2)
`)
	if typ != "RuntimeError" {
		t.Fatalf("submit after the with block raised %s, want RuntimeError", typ)
	}
}

func TestFuturesTimeoutCancelAndStates(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
import concurrent.futures as cf
import time
out = []
ex = cf.ThreadPoolExecutor(1)
slow = ex.submit(time.sleep, 0.3)
queued = ex.submit(lambda: "never")
try:
    slow.result(timeout=0.01)
except cf.TimeoutError:
    out.append("timeout")
try:
    slow.exception(0.01)
except TimeoutError:
    out.append("builtin timeout")
out.append(queued.cancel())
out.append(queued.cancelled())
out.append(queued.done())
try:
    queued.result()
except cf.CancelledError:
    out.append("cancelled")
ex.shutdown(wait=True)
out.append(slow.done())
out.append(slow.running())
out.append(slow.cancel())
done, not_done = cf.wait([slow, queued])
out.append([len(done), len(not_done)])
str(out)
`)
	want := "['timeout', 'builtin timeout', True, True, True, 'cancelled', True, False, False, [2, 0]]"
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFuturesWaitReturnWhen(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
import concurrent.futures as cf
import time
def nap(s):
    time.sleep(s)
    return s
def fail():
    raise ValueError("x")
with cf.ThreadPoolExecutor(3) as ex:
    fast = ex.submit(nap, 0.01)
    slow = ex.submit(nap, 0.5)
    r = cf.wait([fast, slow], return_when=cf.FIRST_COMPLETED)
    first = [fast in r.done, slow in r.not_done]
    bad = ex.submit(fail)
    slow2 = ex.submit(nap, 0.5)
    r2 = cf.wait([bad, slow2], return_when=cf.FIRST_EXCEPTION)
    second = [bad in r2.done, slow2 in r2.not_done]
    r3 = cf.wait([slow2], timeout=0.01)
    third = [len(r3.done), len(r3.not_done)]
    timed_out = False
    try:
        for f in cf.as_completed([ex.submit(nap, 0.5)], timeout=0.01):
            pass
    except cf.TimeoutError as e:
        timed_out = "1 (of 1) futures unfinished" in str(e)
str([first, second, third, timed_out])
`)
	if want := "[[True, True], [True, True], [0, 1], True]"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Tasks share the script's globals like Python threads; the interpreter
// lock serializes them, so no update is lost (run with -race).
func TestFuturesSharedStateUnderGIL(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalInt(t, p, `
from concurrent.futures import ThreadPoolExecutor
counter = 0
def inc(n):
    global counter
    i = 0
    while i < n:
        counter = counter + 1
        i = i + 1
with ThreadPoolExecutor(8) as ex:
    for _ in range(8):
        ex.submit(inc, 250)
counter
`)
	if got != 2000 {
		t.Fatalf("counter = %d, want 2000", got)
	}
}

func TestFuturesDoneCallbacks(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
from concurrent.futures import ThreadPoolExecutor, Future
seen = []
with ThreadPoolExecutor(1) as ex:
    f = ex.submit(lambda: 7)
    f.add_done_callback(lambda fut: seen.append(fut.result()))
f.add_done_callback(lambda fut: seen.append("late"))
f.add_done_callback(lambda fut: 1 // 0)   # reported, ignored
manual = Future()
manual.add_done_callback(lambda fut: seen.append(fut.cancelled()))
manual.cancel()
m2 = Future()
m2.set_result("set")
seen.append(m2.result())
str(seen)
`)
	if want := "[7, 'late', True, 'set']"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFuturesInitializerFailureBreaksExecutor(t *testing.T) {
	p := futuresInterp(t)
	got := scripttest.EvalString(t, p, `
import concurrent.futures as cf
def init():
    raise ValueError("no")
ex = cf.ThreadPoolExecutor(1, initializer=init)
f = ex.submit(lambda: 1)
out = []
try:
    f.result()
except cf.BrokenExecutor:
    out.append("broken")
try:
    ex.submit(lambda: 1)
except RuntimeError:
    out.append("refused")
ok = cf.ThreadPoolExecutor(2, initializer=lambda v: None, initargs=(1,))
out.append(ok.submit(lambda: 3).result())
ok.shutdown()
str(out)
`)
	if want := "['broken', 'refused', 3]"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFuturesProcessPoolNotSupported(t *testing.T) {
	p := futuresInterp(t)
	typ, msg := scripttest.Raises(t, p, "import concurrent.futures as cf\ncf.ProcessPoolExecutor(2)")
	if typ != "NotImplementedError" || !strings.Contains(msg, "ThreadPoolExecutor") {
		t.Fatalf("ProcessPoolExecutor raised %s %q", typ, msg)
	}
}

func TestFuturesArgumentErrors(t *testing.T) {
	p := futuresInterp(t)
	for src, want := range map[string]string{
		"import concurrent.futures as cf\ncf.ThreadPoolExecutor(0)":                          "ValueError",
		"import concurrent.futures as cf\ncf.ThreadPoolExecutor(bogus=1)":                    "TypeError",
		"import concurrent.futures as cf\ncf.wait([1])":                                      "TypeError",
		"import concurrent.futures as cf\ncf.wait([], return_when='SOON')":                   "ValueError",
		"import concurrent.futures as cf\ncf.ThreadPoolExecutor(1).submit()":                 "TypeError",
		"import concurrent.futures as cf\nf = cf.Future()\nf.set_result(1)\nf.set_result(2)": "InvalidStateError",
	} {
		if typ, msg := scripttest.Raises(t, p, src); typ != want {
			t.Errorf("%q raised %s %q, want %s", src, typ, msg, want)
		}
	}
}

// Workers are background tasks: an executor wider than the background task
// limit runs with as many workers as the limit allows, and none are held
// once the work is done.
func TestFuturesWorkersCountAgainstTaskLimit(t *testing.T) {
	p := futuresInterp(t, scriptling.WithMaxBackgroundTasks(2))
	got := scripttest.EvalString(t, p, `
from concurrent.futures import ThreadPoolExecutor
import time
active = 0
peak = 0
def work(x):
    global active, peak
    active += 1
    if active > peak:
        peak = active
    time.sleep(0.02)
    active -= 1
    return x
with ThreadPoolExecutor(8) as ex:
    results = list(ex.map(work, range(10)))
str([results == list(range(10)), peak])
`)
	if want := "[True, 2]"; got != want {
		t.Fatalf("got %s, want %s (peak concurrency must not exceed the task limit)", got, want)
	}
	waitTasks(t, p)
}

// With the limit already used up by runtime.background, submit cannot start
// a worker and raises, as background() does.
func TestFuturesSubmitRefusedAtTaskLimit(t *testing.T) {
	p := futuresInterp(t, scriptling.WithMaxBackgroundTasks(1))
	typ, msg := scripttest.Raises(t, p, `
import scriptling.runtime as runtime
import time
from concurrent.futures import ThreadPoolExecutor
def nap():
    time.sleep(0.2)
runtime.background("hold", "nap")
ThreadPoolExecutor(2).submit(nap)
`)
	if typ != "RuntimeError" || !strings.Contains(msg, "limit") {
		t.Fatalf("submit at the task limit raised %s %q, want RuntimeError naming the limit", typ, msg)
	}
	waitTasks(t, p)
}

// The host's timeout stops the waiting script and the queued work: nothing
// further starts once the context has ended, and the workers end.
func TestFuturesStoppedByHostTimeout(t *testing.T) {
	p := futuresInterp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.EvalWithContext(ctx, `
from concurrent.futures import ThreadPoolExecutor
import time
started = 0
def nap():
    global started
    started += 1
    time.sleep(0.1)
ex = ThreadPoolExecutor(1)
fs = [ex.submit(nap) for _ in range(50)]
fs[-1].result()
`)
	if err == nil {
		t.Fatal("script waiting past the host timeout finished without an error")
	}
	waitTasks(t, p)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("queued work kept running after the timeout: %v", elapsed)
	}
	started, _ := p.GetVar("started")
	if n, ok := started.(int64); !ok || n > 5 {
		t.Fatalf("started = %v, want only the calls begun before the timeout", started)
	}
}

// A script that leaves work queued without shutdown is still waited for by
// a run-to-completion host (WaitBackgroundTasks), as Python joins executor
// threads at exit.
func TestFuturesOutstandingWorkHeldForHostExit(t *testing.T) {
	p := futuresInterp(t)
	scripttest.Eval(t, p, `
from concurrent.futures import ThreadPoolExecutor
import time
done = []
def nap():
    time.sleep(0.05)
    done.append(1)
ex = ThreadPoolExecutor(2)
for _ in range(4):
    ex.submit(nap)
`)
	WaitBackgroundTasks()
	if got := scripttest.EvalInt(t, p, "len(done)"); got != 4 {
		t.Fatalf("done = %d after WaitBackgroundTasks, want 4", got)
	}
}

// evalWithin runs src and fails the test if it has not finished within
// a few seconds: the scripts below hung forever before their fixes.
func evalWithin(t *testing.T, p *scriptling.Scriptling, src string) object.Object {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := p.EvalWithContext(ctx, src)
	if err != nil {
		t.Fatalf("script failed (hung until the timeout?): %v", err)
	}
	return res
}

// shutdown(wait=True) on one of the executor's own workers, directly or
// from a done callback (which runs on the worker), cannot wait for itself.
// As in CPython it raises RuntimeError("cannot join current thread"), after
// the executor has stopped taking work.
func TestFuturesShutdownWaitFromOwnWorkerRaises(t *testing.T) {
	p := futuresInterp(t)
	evalWithin(t, p, `
from concurrent.futures import ThreadPoolExecutor
ex = ThreadPoolExecutor(2)
def stop():
    try:
        ex.shutdown(wait=True)
    except RuntimeError as e:
        return "RuntimeError: " + str(e)
    return "no error"
direct = ex.submit(stop).result()
try:
    ex.submit(len, "x")
    refused = False
except RuntimeError:
    refused = True

ex2 = ThreadPoolExecutor(2)
from_cb = []
def cb(f):
    try:
        ex2.shutdown(wait=True)
        from_cb.append("no error")
    except RuntimeError as e:
        from_cb.append("RuntimeError: " + str(e))
f = ex2.submit(len, "abc")
f.add_done_callback(cb)
f.result()
ex2.shutdown(wait=True)
`)
	want := "RuntimeError: cannot join current thread"
	if got := scripttest.EvalString(t, p, "direct"); got != want {
		t.Fatalf("shutdown(wait=True) on a worker returned %q, want %q", got, want)
	}
	if got := scripttest.EvalString(t, p, "str(refused)"); got != "True" {
		t.Fatal("the executor still took work after shutdown raised on a worker")
	}
	if got := scripttest.EvalString(t, p, "str(from_cb)"); got != "['"+want+"']" {
		t.Fatalf("shutdown(wait=True) in a done callback gave %s, want ['%s']", got, want)
	}
	// Another executor's worker, and shutdown(wait=False), still work.
	evalWithin(t, p, `
outer = ThreadPoolExecutor(1)
inner = ThreadPoolExecutor(1)
inner.submit(len, "x").result()
outer.submit(lambda: inner.shutdown(wait=True)).result()
outer.submit(lambda: outer.shutdown(wait=False)).result()
outer.shutdown()
`)
}

// At the background task limit a worker that submits to its own executor
// and waits on the result must not have the item queued behind itself (it
// would never run): submit raises the task-limit error instead.
func TestFuturesNestedSubmitAtTaskLimitRaises(t *testing.T) {
	p := futuresInterp(t, scriptling.WithMaxBackgroundTasks(1))
	evalWithin(t, p, `
from concurrent.futures import ThreadPoolExecutor
ex = ThreadPoolExecutor(4)
def inner():
    return 1
def outer():
    try:
        return str(ex.submit(inner).result())
    except RuntimeError as e:
        return "RuntimeError: " + str(e)
res = ex.submit(outer).result()
ex.shutdown()
`)
	got := scripttest.EvalString(t, p, "res")
	if !strings.HasPrefix(got, "RuntimeError: ") || !strings.Contains(got, "limit") {
		t.Fatalf("nested submit at the task limit gave %q, want the task-limit RuntimeError", got)
	}
	waitTasks(t, p)
}
