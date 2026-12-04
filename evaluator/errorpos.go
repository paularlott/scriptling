package evaluator

import (
	"context"
	"sync/atomic"

	"github.com/paularlott/scriptling/object"
)

// Where an error or a raised exception happened is recorded as it
// propagates, never on the normal path: the innermost statement stamps the
// line, and the function it leaves, or the try statement in the scope it was
// raised in, names the function and the file of that scope's module. The
// first record wins, so a re-raise keeps the original place.
//
// The file comes from the module, not the context: a library function runs
// under its caller's context, which names the caller's file. A library's
// module is its name; the main program's is the context's source file, which
// __file__ mirrors.
//
// An exception's file and function are one shared *object.Location, so
// recording them allocates nothing on the paths that repeat: every exception
// leaving a function shares the function's, every one caught in the scope it
// was raised in shares the try statement's, and one converted from an
// internal error shares the error's.

// moduleScope is the function recorded for an exception raised and caught at
// module level, as Python's traceback names that frame.
const moduleScope = "<module>"

// locationCache holds the Location last recorded at a place shared by every
// interpreter (a try statement, a generator), so the next exception from the
// same module reuses it. A Location is never changed once published.
type locationCache = atomic.Pointer[object.Location]

// stampPos gives an error or a raised exception without a position the line
// of the statement being run; an error also takes the context's file.
func stampPos(ctx context.Context, obj object.Object, line int) {
	switch r := obj.(type) {
	case *object.Error:
		if r.Line == 0 {
			r.Line = line
		}
		if r.File == "" {
			r.File = GetSourceFileFromContext(ctx)
		}
	case *object.Exception:
		stampRaised(r, line)
	}
}

// stampRaised is stampPos for an exception. Each block a raised exception
// unwinds through calls it, so it is small enough to inline.
func stampRaised(r *object.Exception, line int) {
	if r.Line == 0 && r.Raised && positioned(r) {
		r.Line = int32(line)
	}
}

// positioned reports whether an exception records where it was raised.
// StopIteration is how iteration ends, not an error, and genExhausted is
// shared by every generator, so neither does.
func positioned(r *object.Exception) bool {
	return r != genExhausted && r.ExceptionType != object.ExceptionTypeStopIteration
}

// moduleFile is the file errors in env's module are reported in: a library's
// module name, or for the main program the context's source file.
func moduleFile(ctx context.Context, env *object.Environment) string {
	if m := libraryModule(env); m != "" {
		return m
	}
	return GetSourceFileFromContext(ctx)
}

// libraryModule is the name of the library env belongs to, "" for the main
// program (where an error already has the context's file).
func libraryModule(env *object.Environment) string {
	if env == nil {
		return ""
	}
	return env.Root().GetCurrentModule()
}

// cachedLocation is the Location for file and function, reusing cache's when
// it names the same place.
func cachedLocation(cache *locationCache, file, function string) *object.Location {
	if cache != nil {
		if loc := cache.Load(); loc != nil && loc.File == file && loc.Function == function {
			return loc
		}
	}
	loc := &object.Location{File: file, Function: function}
	if cache != nil {
		cache.Store(loc)
	}
	return loc
}

// noteFunctionExit records that result, if an error or raised exception,
// left fn, a user function or method. It runs on every return, so it is
// small enough to inline and only errors and exceptions reach the work.
func noteFunctionExit(ctx context.Context, result object.Object, fn *object.Function) {
	switch result.(type) {
	case *object.Error, *object.Exception:
		noteUserFunctionExit(ctx, result, fn)
	}
}

// noteUserFunctionExit names the function an error or exception was raised
// in: the first function it leaves.
func noteUserFunctionExit(ctx context.Context, result object.Object, fn *object.Function) {
	switch r := result.(type) {
	case *object.Error:
		if r.Function == "" {
			r.Function = fn.Name
			if m := libraryModule(fn.Env); m != "" {
				r.File = m
			}
		}
	case *object.Exception:
		if r.Line > 0 && r.Where == nil {
			r.Where = functionLocation(ctx, fn)
		}
	}
}

// functionLocation is where fn's exceptions are raised, memoised on fn while
// its module's file stays the same.
func functionLocation(ctx context.Context, fn *object.Function) *object.Location {
	file := moduleFile(ctx, fn.Env)
	if loc := fn.ErrorLocation; loc != nil && loc.File == file {
		return loc
	}
	loc := &object.Location{File: file, Function: fn.Name}
	if fn.CompilerOwned {
		fn.ErrorLocation = loc
	}
	return loc
}

// noteScopeExit is noteFunctionExit for a function that is not a user
// function object (a lambda, a generator's body): name, defined in a scope
// of env's module. cache, if not nil, is shared by its exceptions.
func noteScopeExit(ctx context.Context, result object.Object, name string, env *object.Environment, cache *locationCache) {
	switch r := result.(type) {
	case *object.Error:
		if r.Function == "" {
			r.Function = name
			if m := libraryModule(env); m != "" {
				r.File = m
			}
		}
	case *object.Exception:
		if r.Line > 0 && r.Where == nil {
			r.Where = cachedLocation(cache, moduleFile(ctx, env), name)
		}
	}
}

// noteCaught names, for an error or raised exception reaching a try
// statement in the scope it was raised in (no function exit has named it),
// that scope: the function or class ("" at module level) the try statement
// is in, in env's module. cache is the try statement's.
func noteCaught(ctx context.Context, result object.Object, scope string, env *object.Environment, cache *locationCache) {
	if scope == "" {
		scope = moduleScope
	}
	switch r := result.(type) {
	case *object.Error:
		if r.Function == "" {
			r.Function = scope
			if m := libraryModule(env); m != "" {
				r.File = m
			}
		}
	case *object.Exception:
		if r.Line > 0 && r.Where == nil {
			r.Where = cachedLocation(cache, moduleFile(ctx, env), scope)
		}
	}
}

// noteUncaught gives a raised exception leaving the program at module level,
// where no function or try statement named it, the context's file.
func noteUncaught(ctx context.Context, r *object.Exception) {
	if r.Line > 0 && r.Where == nil {
		r.Where = &object.Location{File: GetSourceFileFromContext(ctx)}
	}
}

// exceptionFromError is the exception an internal error stands for, keeping
// where it happened: it shares the error's Location once a function or scope
// has named it, and otherwise leaves that to whatever names it next.
func exceptionFromError(err *object.Error, raised bool) *object.Exception {
	e := &object.Exception{
		Message:       err.Message,
		ExceptionType: errorExceptionType(err),
		Raised:        raised,
		Line:          int32(err.Line),
	}
	if err.Function != "" {
		e.Where = &err.Location
	}
	return e
}
