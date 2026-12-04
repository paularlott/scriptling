package runtime

import (
	"context"
	goerrors "errors"
	"fmt"
	goruntime "runtime"
	"sync"
	"time"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

// FuturesLibraryName is the name scripts import the thread-pool library
// under, as in Python: `from concurrent.futures import ThreadPoolExecutor`.
const FuturesLibraryName = "concurrent.futures"

// RegisterFutures registers the concurrent.futures library. It starts
// concurrent work, so a host opts in explicitly: it is not a built-in and
// not part of stdlib.RegisterAll.
//
// Every worker thread of an executor is a background task of the calling
// interpreter: it counts against the background task limit
// (--max-background-tasks) and memory limit exactly like runtime.background,
// and it is stopped by the same cancellation and timeout as the host's run.
// Tasks run like runtime.background(shared=True): in the caller's
// environment, with live arguments, serialized by the interpreter lock.
func RegisterFutures(registrar object.LibraryRegistrar) {
	registrar.RegisterLibrary(FuturesLibrary)
}

// Python's constants for wait(return_when=...).
const (
	firstCompleted = "FIRST_COMPLETED"
	firstException = "FIRST_EXCEPTION"
	allCompleted   = "ALL_COMPLETED"
)

// Exception types raised by the library. TimeoutError is Python's builtin
// TimeoutError (concurrent.futures.TimeoutError has been an alias of it since
// Python 3.11); BrokenExecutor derives from RuntimeError.
const (
	excCancelled         = "CancelledError"
	excTimeout           = "TimeoutError"
	excBrokenExecutor    = "BrokenExecutor"
	excInvalidStateError = "InvalidStateError"
)

// exceptionTypeChains gives each library exception the chain of built-in
// types it derives from, so `except RuntimeError` catches BrokenExecutor.
var exceptionTypeChains = map[string][]string{
	excBrokenExecutor: {excBrokenExecutor, object.ExceptionTypeRuntimeError},
}

// newFuturesException builds an exception value of one of the library types.
func newFuturesException(typ, format string, args ...any) *object.Exception {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &object.Exception{Message: msg, ExceptionType: typ, TypeChain: exceptionTypeChains[typ], Args: []object.Object{object.NewString(msg)}}
}

// raiseFutures returns a raised exception of one of the library types.
func raiseFutures(typ, format string, args ...any) *object.Exception {
	e := newFuturesException(typ, format, args...)
	e.Raised = true
	return e
}

// exceptionClass builds the class value (a registered exception
// constructor) for one of the library exception types.
func exceptionClass(typ, repr string) *object.Builtin {
	return object.RegisterExceptionClass(&object.Builtin{
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs(typ, kwargs); err != nil {
				return err
			}
			msg := ""
			if len(args) > 0 {
				if s, err := args[0].AsString(); err == nil {
					msg = s
				} else {
					msg = args[0].Inspect()
				}
			}
			e := newFuturesException(typ, "%s", msg)
			e.Args = append([]object.Object(nil), args...)
			return e
		},
		HelpText: typ + "([message]) - concurrent.futures exception",
		Repr:     "<class '" + repr + "'>",
	}, typ)
}

// Future states, as in Python.
const (
	statePending = iota
	stateRunning
	stateCancelled
	stateFinished
)

var stateNames = map[int]string{
	statePending:   "pending",
	stateRunning:   "running",
	stateCancelled: "cancelled",
	stateFinished:  "finished",
}

// doneCallback is a callable registered with add_done_callback, with what is
// needed to call it from whichever goroutine completes the future.
type doneCallback struct {
	fn   object.Object
	env  *object.Environment
	eval evaliface.Evaluator
}

// future is the state behind one Future instance.
type future struct {
	mu        sync.Mutex
	state     int
	result    object.Object
	exc       object.Object // the raised error or exception, nil on success
	done      chan struct{}
	callbacks []doneCallback
	waiters   map[chan *future]struct{}
	inst      *object.Instance
}

func newFuture() *future {
	f := &future{done: make(chan struct{})}
	f.inst = object.NewInstance(futureClass)
	f.inst.NativeData = f
	return f
}

// futureOf returns the state behind a Future instance.
func futureOf(obj object.Object) (*future, bool) {
	inst, ok := obj.(*object.Instance)
	if !ok {
		return nil, false
	}
	f, ok := inst.NativeData.(*future)
	return f, ok
}

func (f *future) isDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state == stateCancelled || f.state == stateFinished
}

// setRunning moves a pending future to running. It reports false when the
// future was cancelled first, so the worker skips it.
func (f *future) setRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state != statePending {
		return false
	}
	f.state = stateRunning
	return true
}

// complete moves the future to a final state and runs its callbacks. It
// reports false when the future was already done.
func (f *future) complete(ctx context.Context, state int, result, exc object.Object) bool {
	f.mu.Lock()
	if f.state == stateCancelled || f.state == stateFinished {
		f.mu.Unlock()
		return false
	}
	f.state = state
	f.result = result
	f.exc = exc
	close(f.done)
	for ch := range f.waiters {
		select {
		case ch <- f:
		default:
		}
	}
	f.waiters = nil
	callbacks := f.callbacks
	f.callbacks = nil
	f.mu.Unlock()
	for _, cb := range callbacks {
		f.runCallback(ctx, cb)
	}
	return true
}

// cancel cancels a pending future. Python's semantics: it is False for a
// running or finished future and True for one that is (now) cancelled.
func (f *future) cancel(ctx context.Context) bool {
	f.mu.Lock()
	switch f.state {
	case stateRunning, stateFinished:
		f.mu.Unlock()
		return false
	case stateCancelled:
		f.mu.Unlock()
		return true
	}
	f.mu.Unlock()
	f.complete(ctx, stateCancelled, nil, nil)
	return true
}

// runCallback calls a done callback with the future. As in Python, an
// exception it raises is reported and ignored.
func (f *future) runCallback(ctx context.Context, cb doneCallback) {
	if cb.eval == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			taskErrorLogger("future done callback", fmt.Errorf("panic: %v", r))
		}
	}()
	res := cb.eval.CallObjectFunction(taskContext(ctx, cb.env), cb.fn, []object.Object{f.inst}, nil, cb.env)
	if object.IsPropagating(res) {
		taskErrorLogger("future done callback", fmt.Errorf("%s", exceptionMessage(res)))
	}
}

// addWaiter registers ch to receive the future once it is done; a done
// future is sent at once. ch must be buffered for every future it waits on.
func (f *future) addWaiter(ch chan *future) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state == stateCancelled || f.state == stateFinished {
		ch <- f
		return
	}
	if f.waiters == nil {
		f.waiters = make(map[chan *future]struct{})
	}
	f.waiters[ch] = struct{}{}
}

func (f *future) removeWaiter(ch chan *future) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.waiters, ch)
}

// exceptionMessage renders a propagating error or exception for a log line.
func exceptionMessage(obj object.Object) string {
	switch e := obj.(type) {
	case *object.Error:
		return e.Message
	case *object.Exception:
		if e.ExceptionType != "" {
			return e.ExceptionType + ": " + e.Message
		}
		return e.Message
	}
	return obj.Inspect()
}

// reraise returns a stored task failure ready to propagate to a caller. Each
// call hands out its own copy: an except clause marks the exception it binds
// as no longer raised, which must not change what result() raises next time.
func reraise(ctx context.Context, exc object.Object) object.Object {
	switch e := exc.(type) {
	case *object.Exception:
		c := *e
		c.Raised = true
		return &c
	case *object.Error:
		c := *e
		return errors.ForCaller(ctx, &c)
	}
	return exc
}

// exceptionValue returns a stored task failure as a value, for exception().
func exceptionValue(exc object.Object) object.Object {
	switch e := exc.(type) {
	case *object.Exception:
		c := *e
		c.Raised = false
		return &c
	case *object.Error:
		typ := e.ExceptionType
		if typ == "" {
			typ = "Exception"
		}
		return &object.Exception{Message: e.Message, ExceptionType: typ, Args: []object.Object{object.NewString(e.Message)}}
	}
	return exc
}

// parseTimeout reads a timeout argument: None means wait forever.
func parseTimeout(obj object.Object) (time.Duration, bool, object.Object) {
	if obj == nil {
		return 0, false, nil
	}
	if _, ok := obj.(*object.Null); ok {
		return 0, false, nil
	}
	secs, err := obj.AsFloat()
	if err != nil {
		return 0, false, errors.NewTypeErrorTagged("timeout must be a number or None, not %s", obj.Type().String())
	}
	if secs < 0 {
		secs = 0
	}
	return time.Duration(secs * float64(time.Second)), true, nil
}

// timeoutArg returns the timeout given positionally at index i or as the
// timeout keyword.
func timeoutArg(kwargs object.Kwargs, args []object.Object, i int) (time.Duration, bool, object.Object) {
	if len(args) > i {
		return parseTimeout(args[i])
	}
	return parseTimeout(kwargs.Get("timeout"))
}

// awaitDone waits, with the interpreter lock released, until f is done, the
// timeout passes or the caller's run is stopped. It returns false on timeout
// and the run's stop error when it is stopped.
func awaitDone(ctx context.Context, f *future, timeout time.Duration, hasTimeout bool) (bool, object.Object) {
	select {
	case <-f.done:
		return true, nil
	default:
	}
	var timer <-chan time.Time
	if hasTimeout {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	finished := false
	var stop object.Object
	object.RunBlocking(ctx, func() {
		select {
		case <-f.done:
			finished = true
		case <-timer:
		case <-ctx.Done():
			stop = libutil.CancelledError(ctx)
		}
	})
	return finished, stop
}

// outcome returns the result of a done future the way result() does.
func (f *future) outcome(ctx context.Context) object.Object {
	f.mu.Lock()
	state, result, exc := f.state, f.result, f.exc
	f.mu.Unlock()
	if state == stateCancelled {
		return raiseFutures(excCancelled, "")
	}
	if exc != nil {
		return reraise(ctx, exc)
	}
	if result == nil {
		return &object.Null{}
	}
	return errors.ForCaller(ctx, result)
}

func (f *future) repr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := fmt.Sprintf("<Future at %p state=%s", f, stateNames[f.state])
	if f.state == stateFinished {
		if f.exc != nil {
			typ := "Exception"
			switch e := f.exc.(type) {
			case *object.Exception:
				if e.ExceptionType != "" {
					typ = e.ExceptionType
				}
			case *object.Error:
				if e.ExceptionType != "" {
					typ = e.ExceptionType
				}
			}
			s += " raised " + typ
		} else if f.result != nil {
			s += " returned " + object.PythonTypeName(f.result)
		}
	}
	return s + ">"
}

// selfFuture returns the future a method was called on.
func selfFuture(args []object.Object) (*future, object.Object) {
	if len(args) == 0 {
		return nil, errors.NewTypeErrorTagged("Future method called without an instance")
	}
	f, ok := futureOf(args[0])
	if !ok {
		return nil, errors.NewTypeErrorTagged("Future method called on %s", args[0].Type().String())
	}
	return f, nil
}

var futureClass = &object.Class{Name: "Future", Module: FuturesLibraryName}

func init() {
	futureClass.Methods = map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.NoKwargs("Future", kwargs); err != nil {
					return err
				}
				if len(args) != 1 {
					return errors.NewTypeErrorTagged("Future() takes no arguments")
				}
				inst, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("Future.__init__ called without an instance")
				}
				f := &future{done: make(chan struct{}), inst: inst}
				inst.NativeData = f
				return &object.Null{}
			},
			HelpText: "Future() - Create a pending future; executors create them with submit()",
		},
		"__repr__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				return object.NewString(f.repr())
			},
		},
		"result": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.CheckKwargs("result", kwargs, "timeout"); err != nil {
					return err
				}
				if err := errors.MaxArgs(args, 2); err != nil {
					return err
				}
				timeout, hasTimeout, errObj := timeoutArg(kwargs, args, 1)
				if errObj != nil {
					return errObj
				}
				ok, stop := awaitDone(ctx, f, timeout, hasTimeout)
				if stop != nil {
					return stop
				}
				if !ok {
					return raiseFutures(excTimeout, "")
				}
				return f.outcome(ctx)
			},
			HelpText: `result(timeout=None) - Wait for the call and return its value

Blocks (releasing the interpreter lock) until the call finishes. If the
call raised, the same exception is raised here, with its original type.

Parameters:
  timeout (float, optional): Seconds to wait; None waits forever.

Raises:
  TimeoutError: The call did not finish within timeout.
  CancelledError: The future was cancelled.`,
		},
		"exception": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.CheckKwargs("exception", kwargs, "timeout"); err != nil {
					return err
				}
				if err := errors.MaxArgs(args, 2); err != nil {
					return err
				}
				timeout, hasTimeout, errObj := timeoutArg(kwargs, args, 1)
				if errObj != nil {
					return errObj
				}
				ok, stop := awaitDone(ctx, f, timeout, hasTimeout)
				if stop != nil {
					return stop
				}
				if !ok {
					return raiseFutures(excTimeout, "")
				}
				f.mu.Lock()
				state, exc := f.state, f.exc
				f.mu.Unlock()
				if state == stateCancelled {
					return raiseFutures(excCancelled, "")
				}
				if exc == nil {
					return &object.Null{}
				}
				return exceptionValue(exc)
			},
			HelpText: `exception(timeout=None) - Wait for the call and return the exception it raised

Returns None when the call completed without raising.

Parameters:
  timeout (float, optional): Seconds to wait; None waits forever.

Raises:
  TimeoutError: The call did not finish within timeout.
  CancelledError: The future was cancelled.`,
		},
		"done": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("done", kwargs); err != nil {
					return err
				}
				return object.NewBoolean(f.isDone())
			},
			HelpText: "done() - True if the call finished or the future was cancelled",
		},
		"running": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("running", kwargs); err != nil {
					return err
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				return object.NewBoolean(f.state == stateRunning)
			},
			HelpText: "running() - True while the call is executing",
		},
		"cancelled": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("cancelled", kwargs); err != nil {
					return err
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				return object.NewBoolean(f.state == stateCancelled)
			},
			HelpText: "cancelled() - True if the future was cancelled",
		},
		"cancel": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("cancel", kwargs); err != nil {
					return err
				}
				return object.NewBoolean(f.cancel(ctx))
			},
			HelpText: `cancel() - Attempt to cancel the call

A call that has not started is cancelled and never runs; returns True.
Returns False if the call is running or has finished.`,
		},
		"add_done_callback": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("add_done_callback", kwargs); err != nil {
					return err
				}
				if len(args) != 2 {
					return errors.NewTypeErrorTagged("add_done_callback() takes exactly one argument (fn)")
				}
				eval := evaliface.FromContext(ctx)
				if eval == nil {
					return errors.NewError("evaluator not available in context")
				}
				cb := doneCallback{fn: args[1], env: libutil.EnvFromContext(ctx).GetGlobal(), eval: eval}
				f.mu.Lock()
				if f.state != stateCancelled && f.state != stateFinished {
					f.callbacks = append(f.callbacks, cb)
					f.mu.Unlock()
					return &object.Null{}
				}
				f.mu.Unlock()
				f.runCallback(ctx, cb)
				return &object.Null{}
			},
			HelpText: `add_done_callback(fn) - Call fn(future) when the future finishes

fn is called with the future as its only argument once the call finishes
or the future is cancelled; immediately if it already has. An exception
raised by fn is reported to stderr and ignored.`,
		},
		"set_result": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("set_result", kwargs); err != nil {
					return err
				}
				if len(args) != 2 {
					return errors.NewTypeErrorTagged("set_result() takes exactly one argument (result)")
				}
				if !f.complete(ctx, stateFinished, args[1], nil) {
					return raiseFutures(excInvalidStateError, "%s", f.repr())
				}
				return &object.Null{}
			},
			HelpText: "set_result(result) - Mark the future finished with result (for executor implementations and tests)",
		},
		"set_exception": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				f, errObj := selfFuture(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.NoKwargs("set_exception", kwargs); err != nil {
					return err
				}
				if len(args) != 2 {
					return errors.NewTypeErrorTagged("set_exception() takes exactly one argument (exception)")
				}
				exc, ok := args[1].(*object.Exception)
				if !ok {
					return errors.NewTypeErrorTagged("set_exception() needs an exception, not %s", args[1].Type().String())
				}
				c := *exc
				c.Raised = true
				if !f.complete(ctx, stateFinished, nil, &c) {
					return raiseFutures(excInvalidStateError, "%s", f.repr())
				}
				return &object.Null{}
			},
			HelpText: "set_exception(exception) - Mark the future finished with exception (for executor implementations and tests)",
		},
	}
	executorClass.Methods = executorMethods()
}

// workItem is one submitted call waiting for a worker.
type workItem struct {
	fut    *future
	fn     object.Object
	args   []object.Object
	kwargs map[string]object.Object
	ctx    context.Context // the submitting call's context, detached from its run
	env    *object.Environment
	eval   evaliface.Evaluator
}

// executor is the state behind one ThreadPoolExecutor.
//
// Workers are goroutines started on demand, up to maxWorkers, each a
// background task of the submitting interpreter. A worker runs queued items
// until the queue is empty and then ends, releasing its task slot: an idle
// executor holds no tasks, so one that is never shut down cannot keep a
// script running or pin the background task limit.
type executor struct {
	mu          sync.Mutex
	maxWorkers  int
	prefix      string
	queue       []*workItem
	workers     int
	idle        int // workers not running an item: each takes a queued item without waiting
	shutdown    bool
	broken      string
	wg          sync.WaitGroup
	initializer object.Object
	initargs    []object.Object
}

var executorClass = &object.Class{Name: "ThreadPoolExecutor", Module: FuturesLibraryName}

// workerKey marks the context of the script code a worker runs (its items,
// their done callbacks and the initializer) with the worker's executor.
type workerKey struct{}

// onWorker reports whether ctx is the context of one of e's workers.
func (e *executor) onWorker(ctx context.Context) bool {
	w, _ := ctx.Value(workerKey{}).(*executor)
	return w == e
}

// startRun starts a run of item's call on one of e's workers.
func (e *executor) startRun(guard *object.ResourceGuard, item *workItem) (context.Context, *object.Run) {
	return guard.StartRun(context.WithValue(item.ctx, workerKey{}, e))
}

// defaultMaxWorkers is Python's default: min(32, cpu_count + 4).
func defaultMaxWorkers() int {
	return min(32, goruntime.NumCPU()+4)
}

func selfExecutor(args []object.Object) (*executor, *object.Instance, object.Object) {
	if len(args) == 0 {
		return nil, nil, errors.NewTypeErrorTagged("ThreadPoolExecutor method called without an instance")
	}
	inst, ok := args[0].(*object.Instance)
	if !ok {
		return nil, nil, errors.NewTypeErrorTagged("ThreadPoolExecutor method called on %s", args[0].Type().String())
	}
	e, ok := inst.NativeData.(*executor)
	if !ok {
		return nil, nil, errors.NewTypeErrorTagged("ThreadPoolExecutor is not initialised")
	}
	return e, inst, nil
}

// submit queues fn(*args, **kwargs) and starts a worker for it when the
// executor is below max_workers.
func (e *executor) submit(ctx context.Context, fn object.Object, args []object.Object, kwargs map[string]object.Object) object.Object {
	env := libutil.EnvFromContext(ctx)
	eval := evaliface.FromContext(ctx)
	if eval == nil {
		return errors.NewError("evaluator not available in context")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.broken != "" {
		return raiseFutures(excBrokenExecutor, "%s", e.broken)
	}
	if e.shutdown {
		return errors.NewRuntimeError("cannot schedule new futures after shutdown")
	}

	item := &workItem{
		fut:    newFuture(),
		fn:     fn,
		args:   args,
		kwargs: kwargs,
		// The call outlives the submitting call's run, like a background
		// task: it keeps the host's cancellation and values, not the run's.
		ctx:  object.DetachRun(ctx),
		env:  env.GetGlobal(),
		eval: eval,
	}
	e.queue = append(e.queue, item)

	if e.workers < e.maxWorkers {
		if errObj := e.startWorker(item); errObj != nil && !e.canQueue(ctx) {
			e.queue = e.queue[:len(e.queue)-1]
			return errObj
		}
	}
	return item.fut.inst
}

// canQueue reports whether the newly queued item may wait for a running
// worker when no worker can be started for it (the background task limit is
// reached). An idle worker takes it at once. Otherwise it waits for a busy
// worker to finish its item, which is safe unless the submitter is itself one
// of those workers: it may wait on the new item, which would then never run.
// Callers hold mu.
func (e *executor) canQueue(ctx context.Context) bool {
	if len(e.queue) <= e.idle {
		return true
	}
	return e.workers > 0 && !e.onWorker(ctx)
}

// startWorker starts a worker goroutine accounted as a background task of
// the interpreter that submitted item. Callers hold mu.
func (e *executor) startWorker(item *workItem) object.Object {
	guard := item.env.ResourceGuard()
	end, err := guard.StartTask()
	if err != nil {
		if goerrors.Is(err, object.ErrMemoryLimitExceeded) {
			return errors.NewMemoryLimitStopError()
		}
		return errors.NewRuntimeError("%s", err.Error())
	}
	e.workers++
	e.idle++
	e.wg.Add(1)
	// Outstanding work holds a run-to-completion host (the CLI) open, as
	// Python joins executor threads at exit; an idle executor holds nothing.
	RuntimeState.TaskWG.Add(1)
	initializer, initargs := e.initializer, e.initargs
	go e.work(end, guard, item, initializer, initargs)
	return nil
}

// work is a worker goroutine: it runs queued items until the queue is empty.
func (e *executor) work(end func(), guard *object.ResourceGuard, first *workItem, initializer object.Object, initargs []object.Object) {
	defer RuntimeState.TaskWG.Done()
	defer e.wg.Done()
	defer end()

	if initializer != nil {
		if !e.runInitializer(guard, first, initializer, initargs) {
			e.mu.Lock()
			e.workers--
			e.idle--
			e.mu.Unlock()
			return
		}
	}

	e.mu.Lock()
	for len(e.queue) > 0 {
		item := e.queue[0]
		e.queue[0] = nil
		e.queue = e.queue[1:]
		e.idle--
		e.mu.Unlock()
		e.run(guard, item)
		e.mu.Lock()
		e.idle++
	}
	e.workers--
	e.idle--
	e.mu.Unlock()
}

// runInitializer runs the executor's initializer on a new worker. When it
// raises, the executor is broken: queued work fails with BrokenExecutor and
// further submits are refused, as in Python.
func (e *executor) runInitializer(guard *object.ResourceGuard, item *workItem, initializer object.Object, initargs []object.Object) bool {
	ctx, run := e.startRun(guard, item)
	defer run.End()
	res := func() (res object.Object) {
		defer func() {
			if r := recover(); r != nil {
				res = errors.NewPanicError(r)
			}
		}()
		return item.eval.CallObjectFunction(taskContext(ctx, item.env), initializer, initargs, nil, item.env)
	}()
	if !object.IsPropagating(res) {
		return true
	}
	taskErrorLogger("ThreadPoolExecutor initializer", fmt.Errorf("%s", exceptionMessage(res)))
	e.mu.Lock()
	e.broken = "A thread initializer failed, the thread pool is not usable anymore"
	queued := e.queue
	e.queue = nil
	e.mu.Unlock()
	for _, it := range queued {
		it.fut.complete(ctx, stateFinished, nil, raiseFutures(excBrokenExecutor, "%s", e.broken))
	}
	return false
}

// run executes one item on the worker goroutine.
func (e *executor) run(guard *object.ResourceGuard, item *workItem) {
	if !item.fut.setRunning() {
		return // cancelled while queued
	}
	ctx, run := e.startRun(guard, item)
	defer run.End()
	// A host that stopped the script (timeout, cancellation) stops queued
	// work too: nothing more starts once the context has ended.
	if stop := libutil.CancelledError(ctx); stop != nil {
		item.fut.complete(ctx, stateFinished, nil, stop)
		return
	}
	res := func() (res object.Object) {
		defer func() {
			if r := recover(); r != nil {
				res = errors.NewPanicError(r)
			}
		}()
		return item.eval.CallObjectFunction(taskContext(ctx, item.env), item.fn, item.args, item.kwargs, item.env)
	}()
	if object.IsPropagating(res) {
		item.fut.complete(ctx, stateFinished, nil, res)
		return
	}
	item.fut.complete(ctx, stateFinished, res, nil)
}

// doShutdown stops the executor taking work, optionally cancels the queued
// items, and optionally waits for the workers to finish.
//
// A worker of the executor (an item, or a done callback, which runs on the
// worker that completed the future) cannot wait for itself: as in CPython,
// whose join of the current thread fails, the executor is shut down and
// RuntimeError is raised rather than waiting for the other workers.
func (e *executor) doShutdown(ctx context.Context, wait, cancelFutures bool) object.Object {
	e.mu.Lock()
	e.shutdown = true
	var cancelled []*workItem
	if cancelFutures {
		cancelled = e.queue
		e.queue = nil
	}
	e.mu.Unlock()
	for _, it := range cancelled {
		it.fut.cancel(ctx)
	}
	if !wait {
		return &object.Null{}
	}
	if e.onWorker(ctx) {
		return errors.NewRuntimeError("cannot join current thread")
	}
	finished := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(finished)
	}()
	var stop object.Object
	object.RunBlocking(ctx, func() {
		select {
		case <-finished:
		case <-ctx.Done():
			stop = libutil.CancelledError(ctx)
		}
	})
	if stop != nil {
		return stop
	}
	return &object.Null{}
}

func executorMethods() map[string]object.Object {
	return map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.CheckKwargs("ThreadPoolExecutor", kwargs, "max_workers", "thread_name_prefix", "initializer", "initargs"); err != nil {
					return err
				}
				if len(args) == 0 {
					return errors.NewTypeErrorTagged("ThreadPoolExecutor.__init__ called without an instance")
				}
				inst, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("ThreadPoolExecutor.__init__ called without an instance")
				}
				pos := args[1:]
				if len(pos) > 4 {
					return errors.NewTypeErrorTagged("ThreadPoolExecutor() takes at most 4 positional arguments (%d given)", len(pos))
				}
				get := func(i int, name string) object.Object {
					if len(pos) > i {
						return pos[i]
					}
					return kwargs.Get(name)
				}
				e := &executor{maxWorkers: defaultMaxWorkers()}
				if v := get(0, "max_workers"); v != nil {
					if _, isNone := v.(*object.Null); !isNone {
						n, err := v.AsInt()
						if err != nil {
							return errors.NewTypeErrorTagged("max_workers must be an int or None")
						}
						if n <= 0 {
							return errors.NewValueError("max_workers must be greater than 0")
						}
						e.maxWorkers = int(min(n, 1<<20))
					}
				}
				if v := get(1, "thread_name_prefix"); v != nil {
					if s, err := v.AsString(); err == nil {
						e.prefix = s
					}
				}
				if v := get(2, "initializer"); v != nil {
					if _, isNone := v.(*object.Null); !isNone {
						e.initializer = v
					}
				}
				if v := get(3, "initargs"); v != nil {
					switch a := v.(type) {
					case *object.Tuple:
						e.initargs = append([]object.Object(nil), a.Elements...)
					case *object.List:
						e.initargs = append([]object.Object(nil), a.Elements...)
					case *object.Null:
					default:
						return errors.NewTypeErrorTagged("initargs must be a tuple")
					}
				}
				inst.NativeData = e
				return &object.Null{}
			},
			HelpText: `ThreadPoolExecutor(max_workers=None, thread_name_prefix="", initializer=None, initargs=())

An executor running calls on a pool of worker threads.`,
		},
		"__repr__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				e, _, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				e.mu.Lock()
				defer e.mu.Unlock()
				return object.NewString(fmt.Sprintf("<ThreadPoolExecutor max_workers=%d workers=%d queued=%d shutdown=%t>", e.maxWorkers, e.workers, len(e.queue), e.shutdown))
			},
		},
		"_max_workers": &object.Property{
			Getter: &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					e, _, errObj := selfExecutor(args)
					if errObj != nil {
						return errObj
					}
					return object.NewInteger(int64(e.maxWorkers))
				},
			},
		},
		"submit": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				e, _, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				if len(args) < 2 {
					return errors.NewTypeErrorTagged("submit() missing 1 required positional argument: 'fn'")
				}
				fnArgs := append([]object.Object(nil), args[2:]...)
				var fnKwargs map[string]object.Object
				if kwargs.Len() > 0 {
					fnKwargs = make(map[string]object.Object, kwargs.Len())
					for k, v := range kwargs.All() {
						fnKwargs[k] = v
					}
				}
				return e.submit(ctx, args[1], fnArgs, fnKwargs)
			},
			HelpText: `submit(fn, /, *args, **kwargs) - Schedule fn(*args, **kwargs) and return a Future

The call runs on a worker thread in this script's environment (it sees
and can change the script's globals, serialized by the interpreter lock).
Arguments are passed as they are, not copied.

Raises:
  RuntimeError: The executor was shut down, or no worker could be
    started because the background task limit is reached.
  BrokenExecutor: An initializer failed.`,
		},
		"map": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				e, _, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.CheckKwargs("map", kwargs, "timeout", "chunksize", "buffersize"); err != nil {
					return err
				}
				if len(args) < 3 {
					return errors.NewTypeErrorTagged("map() requires a function and at least one iterable")
				}
				timeout, hasTimeout, errObj := parseTimeout(kwargs.Get("timeout"))
				if errObj != nil {
					return errObj
				}
				if v := kwargs.Get("chunksize"); v != nil {
					if n, err := v.AsInt(); err != nil || n < 1 {
						return errors.NewValueError("chunksize must be >= 1.")
					}
				}
				fn := args[1]
				columns := make([][]object.Object, 0, len(args)-2)
				shortest := -1
				for _, it := range args[2:] {
					elems, errObj := collectIterable(ctx, it)
					if errObj != nil {
						return errObj
					}
					columns = append(columns, elems)
					if shortest < 0 || len(elems) < shortest {
						shortest = len(elems)
					}
				}
				var deadline time.Time
				if hasTimeout {
					deadline = time.Now().Add(timeout)
				}
				futures := make([]*future, 0, shortest)
				for i := 0; i < shortest; i++ {
					callArgs := make([]object.Object, len(columns))
					for c := range columns {
						callArgs[c] = columns[c][i]
					}
					res := e.submit(ctx, fn, callArgs, nil)
					f, ok := futureOf(res)
					if !ok {
						for _, f := range futures {
							f.cancel(ctx)
						}
						return res
					}
					futures = append(futures, f)
				}
				next := 0
				failed := false
				return object.NewIterator(func() (object.Object, bool) {
					if failed || next >= len(futures) {
						return nil, false
					}
					f := futures[next]
					next++
					wait, bounded := time.Duration(0), hasTimeout
					if bounded {
						wait = time.Until(deadline)
					}
					ok, stop := awaitDone(ctx, f, wait, bounded)
					var out object.Object
					switch {
					case stop != nil:
						out = stop
					case !ok:
						out = raiseFutures(excTimeout, "")
					default:
						out = f.outcome(ctx)
					}
					if object.IsPropagating(out) {
						// As Python's generator does when it is abandoned:
						// the calls not yet started are cancelled.
						failed = true
						for _, rest := range futures[next:] {
							rest.cancel(ctx)
						}
					}
					return out, true
				})
			},
			HelpText: `map(fn, *iterables, timeout=None) - Run fn over the iterables concurrently

All calls are submitted at once (the iterables are read to the end
first); the returned iterator yields the results in the order of the
inputs. A call that raised re-raises its exception when its result is
reached, and the calls not yet started are cancelled.

Parameters:
  fn (callable): Called with one item from each iterable.
  *iterables: Iterables of arguments; the shortest one ends the map.
  timeout (float, optional): Seconds, from the map() call, for all
    results; TimeoutError is raised when a result is not ready in time.`,
		},
		"shutdown": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				e, _, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				if err := errors.CheckKwargs("shutdown", kwargs, "wait", "cancel_futures"); err != nil {
					return err
				}
				if err := errors.MaxArgs(args, 3); err != nil {
					return err
				}
				wait, cancelFutures := true, false
				if len(args) > 1 {
					wait, _ = args[1].AsBool()
				} else if v := kwargs.Get("wait"); v != nil {
					wait, _ = v.AsBool()
				}
				if len(args) > 2 {
					cancelFutures, _ = args[2].AsBool()
				} else if v := kwargs.Get("cancel_futures"); v != nil {
					cancelFutures, _ = v.AsBool()
				}
				return e.doShutdown(ctx, wait, cancelFutures)
			},
			HelpText: `shutdown(wait=True, cancel_futures=False) - Stop accepting work

Further submit() calls raise RuntimeError. With wait=True, blocks until
every submitted call has finished. With cancel_futures=True, calls that
have not started are cancelled.`,
		},
		"__enter__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				_, inst, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				return inst
			},
		},
		"__exit__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				e, _, errObj := selfExecutor(args)
				if errObj != nil {
					return errObj
				}
				if res := e.doShutdown(ctx, true, false); object.IsPropagating(res) {
					return res
				}
				return object.NewBoolean(false)
			},
		},
	}
}

// collectIterable reads an iterable to the end: containers and iterators
// directly, script iterables (generators, classes with __iter__) through
// __iter__ and __next__.
func collectIterable(ctx context.Context, obj object.Object) ([]object.Object, object.Object) {
	if it, ok := obj.(*object.Iterator); ok && it.Infinite() {
		return nil, errors.NewInfiniteIteratorError()
	}
	if inst, ok := obj.(*object.Instance); ok {
		ops := evaliface.OperatorsFromContext(ctx)
		eval := evaliface.FromContext(ctx)
		if ops == nil || eval == nil {
			return nil, errors.NewError("evaluator not available in context")
		}
		env := libutil.EnvFromContext(ctx)
		iterFn := ops.GetAttr(ctx, inst, "__iter__")
		if object.IsPropagating(iterFn) {
			return nil, errors.NewTypeErrorTagged("'%s' object is not iterable", inst.Class.Name)
		}
		iterator := eval.CallObjectFunction(ctx, iterFn, nil, nil, env)
		if object.IsPropagating(iterator) {
			return nil, iterator
		}
		if inner, ok := iterator.(*object.Instance); !ok || inner != inst {
			return collectIterable(ctx, iterator)
		}
		nextFn := ops.GetAttr(ctx, inst, "__next__")
		if object.IsPropagating(nextFn) {
			return nil, errors.NewTypeErrorTagged("iter() returned non-iterator of type '%s'", inst.Class.Name)
		}
		meter := libutil.NewWorkMeter(ctx)
		var elems []object.Object
		for {
			v := eval.CallObjectFunction(ctx, nextFn, nil, nil, env)
			if exc, ok := v.(*object.Exception); ok && exc.ExceptionType == object.ExceptionTypeStopIteration {
				return elems, nil
			}
			if object.IsPropagating(v) {
				return nil, v
			}
			if errObj := meter.Tick(); errObj != nil {
				return nil, errObj
			}
			if errObj := object.CheckElements(int64(len(elems) + 1)); errObj != nil {
				return nil, errObj
			}
			elems = append(elems, v)
		}
	}
	elems, ok := object.IterableToSlice(obj)
	if !ok {
		return nil, errors.NewTypeErrorTagged("'%s' object is not iterable", obj.Type().String())
	}
	for _, v := range elems {
		if object.IsPropagating(v) {
			return nil, v
		}
	}
	return elems, nil
}

// futuresArg reads the futures argument of wait() and as_completed():
// any iterable of futures, duplicates removed, order kept.
func futuresArg(ctx context.Context, obj object.Object) ([]*future, object.Object) {
	elems, errObj := collectIterable(ctx, obj)
	if errObj != nil {
		return nil, errObj
	}
	seen := make(map[*future]bool, len(elems))
	out := make([]*future, 0, len(elems))
	for _, el := range elems {
		f, ok := futureOf(el)
		if !ok {
			return nil, errors.NewTypeErrorTagged("expected a Future, got %s", el.Type().String())
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out, nil
}

// setOf builds a set of future instances.
func setOf(ctx context.Context, fs []*future) (*object.Set, object.Object) {
	s := object.NewSetSized(len(fs))
	for _, f := range fs {
		key, errObj := object.HashKey(ctx, f.inst)
		if errObj != nil {
			return nil, errObj
		}
		s.AddKeyed(key, f.inst)
	}
	return s, nil
}

var (
	doneAndNotDoneOnce  sync.Once
	doneAndNotDoneClass object.Object
)

// doneAndNotDone builds the DoneAndNotDoneFutures(done, not_done) named
// tuple wait() returns.
func doneAndNotDone(ctx context.Context, done, notDone *object.Set) object.Object {
	doneAndNotDoneOnce.Do(func() {
		nt := stdlib.CollectionsLibrary.Functions()["namedtuple"]
		doneAndNotDoneClass = nt.Fn(ctx, object.NewKwargs(nil), object.NewString("DoneAndNotDoneFutures"), object.NewString("done not_done"))
		// Shared by every interpreter, so scripts must not change it.
		if c, ok := doneAndNotDoneClass.(*object.Class); ok {
			c.Mutable = false
		}
	})
	if object.IsError(doneAndNotDoneClass) {
		return object.NewPair(done, notDone)
	}
	eval := evaliface.FromContext(ctx)
	if eval == nil {
		return object.NewPair(done, notDone)
	}
	return eval.CallObjectFunction(ctx, doneAndNotDoneClass, []object.Object{done, notDone}, nil, libutil.EnvFromContext(ctx))
}

// hasException reports whether a done future finished by raising.
func (f *future) hasException() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state == stateFinished && f.exc != nil
}

// FuturesLibrary is the concurrent.futures library.
var FuturesLibrary = object.NewLibrary(FuturesLibraryName, map[string]*object.Builtin{
	"wait": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.CheckKwargs("wait", kwargs, "timeout", "return_when"); err != nil {
				return err
			}
			if err := errors.RangeArgs(args, 1, 3); err != nil {
				return err
			}
			fs, errObj := futuresArg(ctx, args[0])
			if errObj != nil {
				return errObj
			}
			timeout, hasTimeout, errObj := timeoutArg(kwargs, args, 1)
			if errObj != nil {
				return errObj
			}
			returnWhen := allCompleted
			var rw object.Object
			if len(args) > 2 {
				rw = args[2]
			} else {
				rw = kwargs.Get("return_when")
			}
			if rw != nil {
				s, err := rw.AsString()
				if err != nil || (s != firstCompleted && s != firstException && s != allCompleted) {
					return errors.NewValueError("Invalid return condition: %s", rw.Inspect())
				}
				returnWhen = s
			}

			satisfied := func() bool {
				doneCount := 0
				for _, f := range fs {
					if f.isDone() {
						doneCount++
						if returnWhen == firstCompleted || (returnWhen == firstException && f.hasException()) {
							return true
						}
					}
				}
				return doneCount == len(fs)
			}

			if !satisfied() {
				ch := make(chan *future, len(fs))
				for _, f := range fs {
					f.addWaiter(ch)
				}
				defer func() {
					for _, f := range fs {
						f.removeWaiter(ch)
					}
				}()
				var timer <-chan time.Time
				if hasTimeout {
					t := time.NewTimer(timeout)
					defer t.Stop()
					timer = t.C
				}
				var stop object.Object
				object.RunBlocking(ctx, func() {
					for !satisfied() {
						select {
						case <-ch:
						case <-timer:
							return
						case <-ctx.Done():
							stop = libutil.CancelledError(ctx)
							return
						}
					}
				})
				if stop != nil {
					return stop
				}
			}

			var done, notDone []*future
			for _, f := range fs {
				if f.isDone() {
					done = append(done, f)
				} else {
					notDone = append(notDone, f)
				}
			}
			doneSet, errObj := setOf(ctx, done)
			if errObj != nil {
				return errObj
			}
			notDoneSet, errObj := setOf(ctx, notDone)
			if errObj != nil {
				return errObj
			}
			return doneAndNotDone(ctx, doneSet, notDoneSet)
		},
		HelpText: `wait(fs, timeout=None, return_when=ALL_COMPLETED) - Wait for futures

Blocks (releasing the interpreter lock) until return_when is met or the
timeout passes, then returns a named tuple (done, not_done) of sets.

Parameters:
  fs (iterable): Futures to wait for.
  timeout (float, optional): Seconds to wait; None waits forever. Unlike
    as_completed(), a timeout does not raise.
  return_when (str): FIRST_COMPLETED, FIRST_EXCEPTION or ALL_COMPLETED.

Returns:
  DoneAndNotDoneFutures(done: set, not_done: set)`,
	},
	"as_completed": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.CheckKwargs("as_completed", kwargs, "timeout"); err != nil {
				return err
			}
			if err := errors.RangeArgs(args, 1, 2); err != nil {
				return err
			}
			fs, errObj := futuresArg(ctx, args[0])
			if errObj != nil {
				return errObj
			}
			timeout, hasTimeout, errObj := timeoutArg(kwargs, args, 1)
			if errObj != nil {
				return errObj
			}
			var deadline time.Time
			if hasTimeout {
				deadline = time.Now().Add(timeout)
			}
			total := len(fs)
			ch := make(chan *future, total)
			for _, f := range fs {
				f.addWaiter(ch)
			}
			yielded := 0
			finished := false
			release := func() {
				finished = true
				for _, f := range fs {
					f.removeWaiter(ch)
				}
			}
			return object.NewIterator(func() (object.Object, bool) {
				if finished {
					return nil, false
				}
				if yielded == total {
					release()
					return nil, false
				}
				select {
				case f := <-ch:
					yielded++
					return f.inst, true
				default:
				}
				var timer <-chan time.Time
				if hasTimeout {
					t := time.NewTimer(max(time.Until(deadline), 0))
					defer t.Stop()
					timer = t.C
				}
				var got *future
				var stop object.Object
				object.RunBlocking(ctx, func() {
					select {
					case got = <-ch:
					case <-timer:
					case <-ctx.Done():
						stop = libutil.CancelledError(ctx)
					}
				})
				if stop != nil {
					release()
					return stop, true
				}
				if got == nil {
					release()
					return raiseFutures(excTimeout, "%d (of %d) futures unfinished", total-yielded, total), true
				}
				yielded++
				return got.inst, true
			})
		},
		HelpText: `as_completed(fs, timeout=None) - Iterate futures as they complete

Returns an iterator yielding each future as it finishes (or is
cancelled); futures already done come first. Duplicates are yielded once.

Parameters:
  fs (iterable): Futures to watch (a list, set, or dict keyed by futures).
  timeout (float, optional): Seconds, from the as_completed() call, for
    every future to finish.

Raises:
  TimeoutError: Raised by the iterator when futures are still unfinished
    at the timeout.`,
	},
	"ProcessPoolExecutor": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			return &object.Exception{
				Message:       "ProcessPoolExecutor is not supported in Scriptling: scripts cannot start processes through concurrent.futures; use ThreadPoolExecutor",
				ExceptionType: "NotImplementedError",
				Raised:        true,
			}
		},
		HelpText: `ProcessPoolExecutor(...) - Not supported

Scriptling scripts run inside a sandboxed interpreter and cannot fork
worker processes, so ProcessPoolExecutor always raises
NotImplementedError. Use ThreadPoolExecutor.`,
	},
}, map[string]object.Object{
	"ThreadPoolExecutor": executorClass,
	"Future":             futureClass,
	"FIRST_COMPLETED":    object.NewString(firstCompleted),
	"FIRST_EXCEPTION":    object.NewString(firstException),
	"ALL_COMPLETED":      object.NewString(allCompleted),
	"CancelledError":     exceptionClass(excCancelled, "concurrent.futures._base.CancelledError"),
	"TimeoutError":       exceptionClass(excTimeout, "TimeoutError"),
	"BrokenExecutor":     exceptionClass(excBrokenExecutor, "concurrent.futures._base.BrokenExecutor"),
	"InvalidStateError":  exceptionClass(excInvalidStateError, "concurrent.futures._base.InvalidStateError"),
}, `Python-compatible concurrent.futures: run calls on a pool of worker threads.

ThreadPoolExecutor workers are background tasks of the interpreter: they
count against the background task limit, are stopped by the host's
cancellation and timeout, and run script code under the interpreter lock.
ProcessPoolExecutor is not supported.`)
