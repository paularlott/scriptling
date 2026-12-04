package evaluator

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/parser"
)

var (
	NULL  = &object.Null{}
	TRUE  = object.NewBoolean(true)
	FALSE = object.NewBoolean(false)
)

func acquireReturnValue(env *object.Environment, val object.Object) *object.ReturnValue {
	return object.AcquireReturnValue(env, val)
}

func releaseReturnValue(rv *object.ReturnValue) {
	object.ReleaseReturnValue(rv)
}

// envContextKey is used to store environment in context
const envContextKey = "scriptling-env"

// callDepthKey is used to store call depth counter in context
type callDepthKey struct{}

// DefaultMaxCallDepth is the default maximum call depth (1000)
const DefaultMaxCallDepth = 1000

// CallDepth tracks function call depth to prevent stack overflow
type CallDepth struct {
	current int32
	max     int32
	calls   uint32 // calls entered, for enterCall's periodic check
}

// NewCallDepth creates a new CallDepth tracker with the specified max depth
func NewCallDepth(maxDepth int) *CallDepth {
	return &CallDepth{max: int32(maxDepth)}
}

// Enter increments call depth and returns true if within limits
func (cd *CallDepth) Enter() bool {
	cd.current++
	return cd.current <= cd.max
}

// LimitError returns the error for a failed Enter, and undoes its depth
// increment, since the call does not happen.
func (cd *CallDepth) LimitError() *object.Error {
	cd.current--
	return errors.NewCallDepthExceededError(int(cd.max))
}

// EnsureCallDepth returns ctx with a call-depth tracker, adding one with the
// default depth when ctx has none. Hosts that call script functions directly
// use it so the recursion limit applies as it does to a full evaluation.
func EnsureCallDepth(ctx context.Context) context.Context {
	if GetCallDepthFromContext(ctx) != nil {
		return ctx
	}
	return SetCallDepthInContext(ctx, NewCallDepth(DefaultMaxCallDepth))
}

// callCheckEvery is how many function calls pass between enterCall's
// context checks.
const callCheckEvery = 256

// enterCall is Enter for a function call. It returns true when the call
// may go ahead with nothing more to do; on false the caller must call
// enterCallSlow, which returns the error that stops the call (the depth
// limit, or every callCheckEvery calls the call's cancellation). A Go
// builtin that calls back into the script in a loop (functools.reduce, a
// sort key, re.sub with a callable) runs no statement loop of its own, and
// a short function or lambda body never reaches the evaluator's batched
// checks, so without this a loop of callbacks would run to completion
// whatever the call's deadline. It is split this way so the common case
// inlines into every call site:
//
//	if !cd.enterCall() {
//		if errObj := cd.enterCallSlow(ctx); errObj != nil {
//			return errObj
//		}
//	}
func (cd *CallDepth) enterCall() bool {
	cd.current++
	cd.calls++
	return cd.current <= cd.max && cd.calls&(callCheckEvery-1) != 0
}

// enterCallSlow finishes enterCall for a call past the depth limit or one
// that checks the context. The depth and call count are already counted;
// on error the depth is restored.
//
//go:noinline
func (cd *CallDepth) enterCallSlow(ctx context.Context) object.Object {
	if cd.current > cd.max {
		return cd.LimitError()
	}
	if errObj := callCheck(ctx); errObj != nil {
		cd.current--
		return errObj
	}
	return nil
}

// callCheck is enterCall's slow path: the evaluator's batched check,
// classifying the stop as its loops do.
//
//go:noinline
func callCheck(ctx context.Context) object.Object {
	if ctx == nil {
		return nil
	}
	cc := newContextChecker(ctx)
	return cc.checkBatch()
}

// Exit decrements call depth
func (cd *CallDepth) Exit() {
	cd.current--
}

// Depth returns current call depth
func (cd *CallDepth) Depth() int {
	return int(cd.current)
}

// SetEnvInContext stores environment in context for builtin functions.
//
// Every builtin call goes through here, and context.WithValue allocates, so the
// result is memoised on the environment: the base context is stable for the
// duration of an evaluation, so the same derived context can be handed out
// repeatedly instead of rebuilt per call.
func SetEnvInContext(ctx context.Context, env *object.Environment) context.Context {
	if env == nil {
		return context.WithValue(ctx, envContextKey, env)
	}
	if cached, ok := env.CachedEnvContext(ctx); ok {
		return cached
	}
	derived := context.WithValue(ctx, envContextKey, env)
	env.StoreEnvContext(ctx, derived)
	return derived
}

// TrackResource registers something a library opened for the script running
// in ctx (a client, a connection, a child process, a file handle) so it does
// not outlive the script's use of it: close runs when the interpreter is
// reset or closed, and once owner, the object the script holds, is garbage
// collected. The library calls release when the script closes it itself.
//
// close must be safe to call more than once and from any goroutine, and
// neither it nor release may hold on to owner, or owner could never be
// collected. owner may be nil: then only the interpreter closes it.
func TrackResource(ctx context.Context, owner any, close func()) (release func()) {
	untrack := func() {}
	if env, ok := ctx.Value(envContextKey).(*object.Environment); ok {
		untrack = env.TrackResource(close)
	}
	if owner != nil {
		// Off the finalizer goroutine: closing can block (a child process
		// shutting down, an archive being flushed), and finalizers share one.
		_ = object.SetGCReleaseHook(owner, func() { go close() })
	}
	return untrack
}

// GetEnvFromContext retrieves environment from context for external functions
func GetEnvFromContext(ctx context.Context) *object.Environment {
	if env, ok := ctx.Value(envContextKey).(*object.Environment); ok {
		return env
	}
	return object.NewEnvironment() // fallback
}

// enterScript acquires the interpreter lock for env's tree at a Go->script
// boundary, unless the calling goroutine already holds it (a re-entrant call,
// e.g. a builtin invoking a script callback). Ownership is tracked by goroutine
// id, so re-entrancy and "am I the holder?" checks are exact regardless of how
// the context was derived. Returns the env whose GIL was acquired (the caller
// defers its ExitGIL), or nil when the call was re-entrant (caller does nothing).
// Returning an env pointer rather than a func() avoids per-call closure
// allocation on the hot Go->script boundary.
func enterScript(env *object.Environment) *object.Environment {
	if env != nil && env.EnterGIL() {
		return env
	}
	return nil
}

// SetCallDepthInContext stores call depth tracker in context
func SetCallDepthInContext(ctx context.Context, cd *CallDepth) context.Context {
	return context.WithValue(ctx, callDepthKey{}, cd)
}

// GetCallDepthFromContext retrieves call depth tracker from context
func GetCallDepthFromContext(ctx context.Context) *CallDepth {
	if cd, ok := ctx.Value(callDepthKey{}).(*CallDepth); ok {
		return cd
	}
	return nil
}

// ContextWithCallDepth creates a context with a call depth tracker
func ContextWithCallDepth(ctx context.Context, maxDepth int) context.Context {
	return SetCallDepthInContext(ctx, NewCallDepth(maxDepth))
}

// sourceFileKey is used to store source file name in context for error reporting
type sourceFileKey struct{}

// ContextWithSourceFile creates a context with source file info for error reporting
func ContextWithSourceFile(ctx context.Context, filename string) context.Context {
	return context.WithValue(ctx, sourceFileKey{}, filename)
}

// GetSourceFileFromContext retrieves source file name from context
func GetSourceFileFromContext(ctx context.Context) string {
	if f, ok := ctx.Value(sourceFileKey{}).(string); ok {
		return f
	}
	return ""
}

// Eval executes without context (backwards compatible)
func Eval(node ast.Node, env *object.Environment) object.Object {
	return EvalWithContext(context.Background(), node, env)
}

// EvalWithContext executes with context for timeout/cancellation
func EvalWithContext(ctx context.Context, node ast.Node, env *object.Environment) object.Object {
	// Check for cancellation at start of each evaluation
	select {
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return errors.NewTimeoutError()
		}
		return errors.NewCancelledError()
	default:
	}

	ctx = WithEvaluator(ctx)
	// Add the default call-depth tracker last (outermost) when a caller hasn't
	// supplied one, so the per-call GetCallDepthFromContext lookup on the hot
	// path is O(1) rather than walking past the evaluator/source-file wrappers.
	ctx = EnsureCallDepth(ctx)
	// Acquire the interpreter lock for the duration of this top-level run so the
	// whole tree is touched by one goroutine at a time.
	if gilEnv := enterScript(env); gilEnv != nil {
		defer gilEnv.ExitGIL()
	}
	// Programs run through their compiled closure tree, built once per
	// *ast.Program and shared like the cached parse itself. A racing goroutine
	// may store an equivalent closure; the extra store is harmless.
	if program, ok := node.(*ast.Program); ok {
		fn, _ := program.Compiled().(object.EvalFn)
		if fn == nil {
			fn = compileProgram(program)
			program.SetCompiled(fn)
		}
		return fn(ctx, env)
	}
	// Any other node (hosts and tests may evaluate a bare statement or
	// expression) is compiled on the spot; this path is not performance
	// sensitive.
	return fixErrorPos(ctx, compileNode(node)(ctx, env), node.Line())
}

// checkContext checks for cancellation and returns error if cancelled
func checkContext(ctx context.Context) object.Object {
	select {
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return errors.NewTimeoutError()
		}
		return errors.NewCancelledError()
	default:
		return nil
	}
}

// contextCheckBatch is how many loop iterations or statements run between
// cancellation checks.
const contextCheckBatch = 10

// contextChecker helps batch context checks in loops to reduce overhead.
//
// The context's Done channel is resolved lazily on the first real check and
// then cached: ctx.Done() walks the whole chain of value/cancel wrappers on
// every call, and for a context that can never be cancelled (the common case
// for embedded use) it returns nil, so once resolved a check is a counter
// compare and, at most, a nil test. Resolving lazily rather than in
// newContextChecker keeps short blocks, which never reach the batch size,
// free of the Done() walk entirely.
type contextChecker struct {
	ctx      context.Context
	done     <-chan struct{}
	run      *object.Run
	counter  int
	resolved bool
}

func newContextChecker(ctx context.Context) contextChecker {
	return contextChecker{ctx: ctx}
}

func (cc *contextChecker) check() object.Object {
	cc.counter++
	if cc.counter < contextCheckBatch {
		return nil
	}
	return cc.checkBatch()
}

// checkBatch runs once per batch. It is kept out of check so that check stays
// small enough to inline at every statement and loop iteration.
func (cc *contextChecker) checkBatch() object.Object {
	cc.counter = 0
	if !cc.resolved {
		cc.done = cc.ctx.Done()
		cc.run = object.RunFromContext(cc.ctx)
		cc.resolved = true
	}
	// A run cancelled for its memory limit has no channel, so its Done never
	// fires: stop on the run's own state. The host names the memory limit.
	if cc.run.Cancelled() {
		return errors.NewMemoryLimitStopError()
	}
	if cc.done == nil {
		return nil
	}
	select {
	case <-cc.done:
		return checkContext(cc.ctx)
	default:
		return nil
	}
}

// checkAlways checks context every time (for critical sections)
func (cc *contextChecker) checkAlways() object.Object {
	return checkContext(cc.ctx)
}

// assignErrorToObject converts an assignment or deletion error into the object
// the evaluator propagates: a script-level exception passes through as an
// Exception so `except` clauses can catch it, anything else becomes a plain
// Error.
func assignErrorToObject(err error) object.Object {
	if ae, ok := err.(*assignmentExceptionError); ok {
		// Surfacing from a failed del/assignment is a raise, so it must unwind
		// the stack and be catchable by an enclosing except clause.
		ae.ex.Raised = true
		return ae.ex
	}
	if oe, ok := err.(*objectError); ok {
		return oe.err
	}
	return errors.NewError("%s", err.Error())
}

// evalStringLiteral returns the runtime value of a string literal, reusing the
// one cached on the AST node.
//
// Strings are immutable in Scriptling — nothing mutates an *object.String in
// place — so a single value can safely back every evaluation of a given literal.
// This matters most for attribute access: `obj.attr` desugars to an index by a
// string literal, so without this every field read allocated its own copy of the
// field name.
//
// Folding can make a literal as large as its repetition bound, so the value
// is checked against the value limit on each evaluation (one atomic load when
// no value limit is set): a cached program run by a stricter interpreter is
// refused too.
func evalStringLiteral(node *ast.StringLiteral) object.Object {
	s, ok := node.Boxed().(*object.String)
	if !ok {
		s = object.NewString(node.Value)
		node.SetBoxed(s)
	}
	if errObj := object.CheckString(s); errObj != nil {
		return errObj
	}
	return s
}

func nativeBoolToBooleanObject(input bool) *object.Boolean {
	if input {
		return TRUE
	}
	return FALSE
}

func objectsEqual(a, b object.Object) bool {
	if a.Type() != b.Type() {
		return false
	}
	switch av := a.(type) {
	case *object.Integer:
		return av.IntValue() == b.(*object.Integer).IntValue()
	case *object.Float:
		return av.FloatValue() == b.(*object.Float).FloatValue()
	case *object.String:
		return av.StringValue() == b.(*object.String).StringValue()
	case *object.Bytes:
		return av.Equal(b.(*object.Bytes))
	case *object.Boolean:
		return av.BoolValue() == b.(*object.Boolean).BoolValue()
	case *object.Null:
		return true
	case *object.Iterator:
		return av.RangeEqual(b.(*object.Iterator))
	default:
		return a == b // Reference equality for complex types
	}
}

// mixedNumbersEqual compares two numbers of different types (int, float and
// bool in any pairing) by value. numeric is false when either is not a number.
func mixedNumbersEqual(a, b object.Object) (equal, numeric bool) {
	ai, af, aIsFloat, ok := numberParts(a)
	if !ok {
		return false, false
	}
	bi, bf, bIsFloat, ok := numberParts(b)
	if !ok {
		return false, false
	}
	switch {
	case aIsFloat && bIsFloat:
		return af == bf, true
	case aIsFloat:
		return floatEqualsInt(af, bi), true
	case bIsFloat:
		return floatEqualsInt(bf, ai), true
	}
	return ai == bi, true
}

// numberParts returns a number's value: i for an int or bool, f for a float.
func numberParts(o object.Object) (i int64, f float64, isFloat, ok bool) {
	switch v := o.(type) {
	case *object.Integer:
		return v.IntValue(), 0, false, true
	case *object.Boolean:
		return boolToInt64(v.BoolValue()), 0, false, true
	case *object.Float:
		return 0, v.FloatValue(), true, true
	}
	return 0, 0, false, false
}

// floatEqualsInt reports whether f is exactly the integer i.
func floatEqualsInt(f float64, i int64) bool {
	return f == math.Trunc(f) && f >= math.MinInt64 && f < math.MaxInt64 && int64(f) == i
}

// evalObjectsEqualChecked compares a and b for equality, dispatching to a
// user-defined __eq__ when either side is an instance (left operand first,
// then the reflected right side, mirroring Python's rich comparisons) and
// falling back to structural equality otherwise. The second return value is
// non-nil when the __eq__ call produced a propagating exception or internal
// error; the caller must propagate it instead of using the bool.
func evalObjectsEqualChecked(ctx context.Context, a, b object.Object, env *object.Environment) (bool, object.Object) {
	if aInst, ok := a.(*object.Instance); ok {
		if method, has := aInst.Class.Methods["__eq__"]; has {
			result := applyFunctionWithContext(ctx, method, []object.Object{a, b}, object.Kwargs{}, env)
			if propagates(result) {
				return false, result
			}
			if bl, ok := result.(*object.Boolean); ok {
				return bl.BoolValue(), nil
			}
			if result != notImplementedValue {
				// Any other result counts by its truth, as in Python.
				return evalTruthy(ctx, result, env)
			}
		}
	}
	if bInst, ok := b.(*object.Instance); ok {
		if method, has := bInst.Class.Methods["__eq__"]; has {
			result := applyFunctionWithContext(ctx, method, []object.Object{b, a}, object.Kwargs{}, env)
			if propagates(result) {
				return false, result
			}
			if bl, ok := result.(*object.Boolean); ok {
				return bl.BoolValue(), nil
			}
			if result != notImplementedValue {
				// Any other result counts by its truth, as in Python.
				return evalTruthy(ctx, result, env)
			}
		}
	}
	// Containers compare by value, as Python's == does (the `in` operator
	// already used deep equality; count/index/remove agree through here).
	return objectsDeepEqual(ctx, a, b)
}

// searchEqual is the equality Python's membership tests and list/tuple
// count, index and remove use: an element that is the object sought matches
// without being compared, so [nan].index(nan) finds it.
func searchEqual(ctx context.Context, elem, value object.Object, env *object.Environment) (bool, object.Object) {
	if elem == value {
		return true, nil
	}
	return evalObjectsEqualChecked(ctx, elem, value, env)
}

// isInstanceOperand reports whether obj is a class instance (and therefore
// participates in dunder-driven comparison/hashing).
func isInstanceOperand(obj object.Object) bool {
	_, ok := obj.(*object.Instance)
	return ok
}

// maxCompareDepth caps how deeply nested containers compare. Comparison
// recurses in Go, and a stack overflow is a fatal error that ends the whole
// process, so past this depth comparing raises RecursionError, as Python
// does. It matches object.MaxReprDepth: a value nested deeper cannot be
// printed either.
const maxCompareDepth = object.MaxReprDepth

// errCompareTooDeep is the RecursionError raised past maxCompareDepth.
func errCompareTooDeep() object.Object {
	return &object.Exception{
		Message:       "maximum recursion depth exceeded in comparison",
		ExceptionType: "RecursionError",
		Raised:        true,
	}
}

// objectsDeepEqual compares two objects for deep equality (handles lists,
// tuples, dicts). The second return is a RecursionError when the values nest
// deeper than maxCompareDepth.
func objectsDeepEqual(ctx context.Context, a, b object.Object) (bool, object.Object) {
	switch a.(type) {
	case *object.List, *object.Tuple, *object.Dict, *object.Instance:
		// Container walks need the cancellation budget, and a script
		// __eq__ its context.
		budget := cmpBudget{ctx: ctx}
		return deepEqual(&budget, a, b, 0)
	}
	if _, ok := b.(*object.Instance); ok {
		budget := cmpBudget{ctx: ctx}
		return deepEqual(&budget, a, b, 0)
	}
	return deepEqual(nil, a, b, 0)
}

// instanceEqual asks an instance's __eq__ whether it equals other, for an
// instance met inside a container (or compared without a call context of
// its own). handled is false when the class has no __eq__, it returned
// NotImplemented, or a script __eq__ has no call context to run in (budget
// is nil outside container walks).
func instanceEqual(budget *cmpBudget, inst *object.Instance, other object.Object, depth int) (eq, handled bool, errObj object.Object) {
	method, has := inst.Class.Methods["__eq__"]
	if !has {
		return false, false, nil
	}
	if eqFn, isBuiltin := method.(*object.Builtin); isBuiltin {
		// A Go-native __eq__ (dataclasses, namedtuples, enums). The depth
		// travels with the call, so a Go-backed container comparing its own
		// elements stays within the nesting limit.
		ctx := context.Background()
		if budget != nil && budget.ctx != nil {
			ctx = budget.ctx
		}
		r := eqFn.Fn(object.WithCompareDepth(ctx, depth+1), object.NewKwargs(nil), inst, other)
		if propagates(r) {
			return false, true, r
		}
		if r == notImplementedValue {
			return false, false, nil
		}
		r2, ok := r.(*object.Boolean)
		return ok && r2.BoolValue(), true, nil
	}
	if budget == nil || budget.ctx == nil {
		return false, false, nil
	}
	ctx := object.WithCompareDepth(budget.ctx, depth+1)
	result := applyFunctionWithContext(ctx, method, []object.Object{inst, other}, object.Kwargs{}, GetEnvFromContext(budget.ctx))
	if propagates(result) {
		return false, true, result
	}
	if result == notImplementedValue {
		return false, false, nil
	}
	if bl, ok := result.(*object.Boolean); ok {
		return bl.BoolValue(), true, nil
	}
	truthy, errObj := evalTruthy(ctx, result, GetEnvFromContext(budget.ctx))
	return truthy, true, errObj
}

// deepEqual is objectsDeepEqual at a nesting depth. Values that are the same
// object are equal without being compared, as in Python: a container is equal
// to itself (so a self-containing list does not recurse forever), and inside
// a container the same float is equal to itself, so [nan] == [nan] when both
// hold one NaN. The identity checks sit in the type arms as concrete pointer
// comparisons, which are cheaper than comparing the interfaces.
func deepEqual(budget *cmpBudget, a, b object.Object, depth int) (bool, object.Object) {
	if a.Type() != b.Type() {
		// Numbers of different types compare by value, inside containers
		// as at the top level: [1] == [1.0] and {"a": True} == {"a": 1}.
		if eq, numeric := mixedNumbersEqual(a, b); numeric {
			return eq, nil
		}
		// An instance with a Go-native __eq__ (a named tuple against a
		// plain tuple) compares itself, on either side.
		inst, isInst := a.(*object.Instance)
		other := b
		if !isInst {
			inst, isInst = b.(*object.Instance)
			other = a
		}
		if isInst {
			if eq, handled, errObj := instanceEqual(budget, inst, other, depth); handled {
				return eq, errObj
			}
		}
		return false, nil
	}
	// Instances with a Go-native __eq__ (dataclasses, namedtuples, enums)
	// compare by value even nested in containers. Script-level __eq__
	// needs an evaluation context and is only dispatched by the checked
	// top-level comparison.
	if aInst, ok := a.(*object.Instance); ok {
		// Inside a container, an element that is the object it is compared
		// with is equal without asking it, as in Python.
		if depth > 0 && a == b {
			return true, nil
		}
		if eq, handled, errObj := instanceEqual(budget, aInst, b, depth); handled {
			return eq, errObj
		}
		// a's __eq__ is missing or returned NotImplemented: ask b's, as
		// Python's reflected comparison does.
		if bInst := b.(*object.Instance); bInst != aInst {
			if eq, handled, errObj := instanceEqual(budget, bInst, a, depth); handled {
				return eq, errObj
			}
		}
		return a == b, nil
	}
	switch av := a.(type) {
	case *object.Integer:
		return av.IntValue() == b.(*object.Integer).IntValue(), nil
	case *object.Float:
		bv := b.(*object.Float)
		return av.FloatValue() == bv.FloatValue() || (depth > 0 && av == bv), nil
	case *object.String:
		return av.StringValue() == b.(*object.String).StringValue(), nil
	case *object.Bytes:
		return av.Equal(b.(*object.Bytes)), nil
	case *object.Boolean:
		return av.BoolValue() == b.(*object.Boolean).BoolValue(), nil
	case *object.Null:
		return true, nil
	case *object.List:
		bv := b.(*object.List)
		if av == bv {
			return true, nil
		}
		if len(av.Elements) != len(bv.Elements) {
			return false, nil
		}
		if depth >= maxCompareDepth {
			return false, errCompareTooDeep()
		}
		if errObj := budget.step(); errObj != nil {
			return false, errObj
		}
		for i, elem := range av.Elements {
			if eq, err := deepEqual(budget, elem, bv.Elements[i], depth+1); !eq || err != nil {
				return false, err
			}
		}
		return true, nil
	case *object.Tuple:
		bv := b.(*object.Tuple)
		if av == bv {
			return true, nil
		}
		if len(av.Elements) != len(bv.Elements) {
			return false, nil
		}
		if depth >= maxCompareDepth {
			return false, errCompareTooDeep()
		}
		if errObj := budget.step(); errObj != nil {
			return false, errObj
		}
		for i, elem := range av.Elements {
			if eq, err := deepEqual(budget, elem, bv.Elements[i], depth+1); !eq || err != nil {
				return false, err
			}
		}
		return true, nil
	case *object.Dict:
		bv := b.(*object.Dict)
		if av == bv {
			return true, nil
		}
		if av.Len() != bv.Len() {
			return false, nil
		}
		if depth >= maxCompareDepth {
			return false, errCompareTooDeep()
		}
		if errObj := budget.step(); errObj != nil {
			return false, errObj
		}
		for key, pairA := range av.All() {
			pairB, ok := bv.Lookup(key)
			if !ok {
				return false, nil
			}
			if eq, err := deepEqual(budget, pairA.Value, pairB.Value, depth+1); !eq || err != nil {
				return false, err
			}
		}
		return true, nil
	case *object.Set:
		// Sets are keyed by DictKey (identity hash), so equal key sets means
		// equal sets regardless of insertion/iteration order.
		bv := b.(*object.Set)
		if av.Len() != bv.Len() {
			return false, nil
		}
		for key := range av.All() {
			if !bv.ContainsKeyed(key) {
				return false, nil
			}
		}
		return true, nil
	case *object.Iterator:
		return av.RangeEqual(b.(*object.Iterator)), nil
	default:
		return a == b, nil // Reference equality for other types
	}
}

func evalPrefixExpression(ctx context.Context, operator ast.Op, right object.Object, env *object.Environment) object.Object {
	switch operator {
	case ast.OpNot:
		return evalNotOperatorExpression(ctx, right, env)
	case ast.OpSub, ast.OpBitNot:
		// Instances dispatch unary - to __neg__ and ~ to __invert__, as in
		// Python, before the built-in type error applies.
		if inst, ok := right.(*object.Instance); ok {
			name := "__neg__"
			if operator == ast.OpBitNot {
				name = "__invert__"
			}
			if result := callDunderMethodFn(ctx, inst, name, nil, env); result != nil {
				return result
			}
		}
		if operator == ast.OpSub {
			return evalMinusPrefixOperatorExpression(right)
		}
		return evalBitwiseNotOperatorExpression(right)
	case ast.OpPos:
		// Unary plus: numbers are returned as they are (a bool becomes an
		// int); an instance dispatches to __pos__.
		switch r := right.(type) {
		case *object.Integer, *object.Float:
			return r
		case *object.Boolean:
			return object.NewInteger(boolToInt64(r.BoolValue()))
		case *object.Instance:
			if result := callDunderMethodFn(ctx, r, "__pos__", nil, env); result != nil {
				return result
			}
		}
		return errors.NewTypeErrorTagged("bad operand type for unary +: '%s'", getTypeName(right))
	default:
		return errors.NewError("%s: %s%s", errors.ErrUnknownOperator, operator, right.Type())
	}
}

func evalNotOperatorExpression(ctx context.Context, right object.Object, env *object.Environment) object.Object {
	truthy, errObj := evalTruthy(ctx, right, env)
	if errObj != nil {
		return errObj
	}
	if truthy {
		return FALSE
	}
	return TRUE
}

func evalMinusPrefixOperatorExpression(right object.Object) object.Object {
	switch right := right.(type) {
	case *object.Integer:
		return object.NewInteger(-right.IntValue())
	case *object.Float:
		return object.NewFloat(-right.FloatValue())
	case *object.Boolean:
		// bool is an int in Python: -True is -1
		v := boolToInt64(right.BoolValue())
		return object.NewInteger(-v)
	default:
		// Python: TypeError: bad operand type for unary -: 'str'
		return &object.Exception{
			Message:       fmt.Sprintf("bad operand type for unary -: '%s'", getTypeName(right)),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	}
}

func evalBitwiseNotOperatorExpression(right object.Object) object.Object {
	switch right := right.(type) {
	case *object.Integer:
		return object.NewInteger(^right.IntValue())
	case *object.Boolean:
		v := boolToInt64(right.BoolValue())
		return object.NewInteger(^v)
	default:
		return &object.Exception{
			Message:       fmt.Sprintf("bad operand type for unary ~: '%s'", getTypeName(right)),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	}
}

func evalInfixExpression(ctx context.Context, operator ast.Op, left, right object.Object, env *object.Environment) object.Object {

	switch operator {
	case ast.OpIn:
		return evalInOperator(ctx, left, right, env)
	case ast.OpNotIn:
		result := evalInOperator(ctx, left, right, env)
		if propagates(result) {
			return result
		}
		if result == TRUE {
			return FALSE
		}
		return TRUE
	case ast.OpIs:
		return evalIsOperator(left, right)
	case ast.OpIsNot:
		result := evalIsOperator(left, right)
		if result == TRUE {
			return FALSE
		}
		return TRUE
	}

	// Reflected arithmetic: an instance on the right handles an operator a
	// non-instance on the left cannot (2 * d calls d.__rmul__(2)). Python
	// only reaches the reflected method when the left operand's own returns
	// NotImplemented, and the builtin left operands here do so for every
	// instance except one case: str % x and bytes % x format x, whatever it
	// is, so '%s' % obj renders obj rather than calling obj.__rmod__.
	if rInst, ok := right.(*object.Instance); ok {
		if _, leftInst := left.(*object.Instance); !leftInst && !formatsAnyOperand(operator, left) {
			if result := evalReflectedArithmetic(ctx, operator, left, rInst, env); result != nil {
				return result
			}
			// Rich comparisons reflect too: 1 < x is x.__gt__(1), and
			// 1 == x is x.__eq__(1), since a builtin left operand returns
			// NotImplemented for an instance it does not know.
			if result := evalReflectedInstanceComparison(ctx, operator, left, right, env); result != nil {
				return result
			}
		}
	}

	switch l := left.(type) {
	case *object.Integer:
		switch r := right.(type) {
		case *object.Integer:
			return evalIntegerInfixExpression(operator, l.IntValue(), r.IntValue())
		case *object.Float:
			return evalFloatInfixValues(operator, float64(l.IntValue()), r.FloatValue())
		case *object.Boolean:
			rv := boolToInt64(r.BoolValue())
			return evalIntegerInfixExpression(operator, l.IntValue(), rv)
		case *object.String:
			if operator == ast.OpMul {
				return evalStringMultiplication(r.StringValue(), l.IntValue())
			}
		case *object.Bytes:
			if operator == ast.OpMul {
				return evalBytesMultiplication(r, l.IntValue())
			}
		case *object.List:
			if operator == ast.OpMul {
				elements, errObj := repeatElements(r.Elements, l.IntValue())
				if errObj != nil {
					return errObj
				}
				return &object.List{Elements: elements}
			}
		case *object.Tuple:
			if operator == ast.OpMul {
				elements, errObj := repeatElements(r.Elements, l.IntValue())
				if errObj != nil {
					return errObj
				}
				return &object.Tuple{Elements: elements}
			}
		}
		return evalFloatInfixExpression(operator, left, right)
	case *object.Float:
		switch r := right.(type) {
		case *object.Float:
			return evalFloatInfixValues(operator, l.FloatValue(), r.FloatValue())
		case *object.Integer:
			return evalFloatInfixValues(operator, l.FloatValue(), float64(r.IntValue()))
		case *object.Boolean:
			rv := float64(boolToInt64(r.BoolValue()))
			return evalFloatInfixValues(operator, l.FloatValue(), rv)
		default:
			return evalFloatInfixExpression(operator, left, right)
		}
	case *object.Boolean:
		lv := boolToInt64(l.BoolValue())
		if rb, ok := right.(*object.Boolean); ok {
			// bool & | ^ bool stays a bool, as in Python; other operators
			// work on the ints.
			switch operator {
			case ast.OpBitAnd:
				return nativeBoolToBooleanObject(l.BoolValue() && rb.BoolValue())
			case ast.OpBitOr:
				return nativeBoolToBooleanObject(l.BoolValue() || rb.BoolValue())
			case ast.OpBitXor:
				return nativeBoolToBooleanObject(l.BoolValue() != rb.BoolValue())
			}
			rv := boolToInt64(rb.BoolValue())
			return evalIntegerInfixExpression(operator, lv, rv)
		}
		return evalInfixExpression(ctx, operator, object.NewInteger(lv), right, env)
	case *object.String:
		if operator == ast.OpMod {
			return evalStringPercentFormat(ctx, l.StringValue(), right, env)
		}
		if r, ok := right.(*object.String); ok {
			return evalStringInfixExpression(operator, l.StringValue(), r.StringValue())
		}
		if r, ok := right.(*object.Integer); ok && operator == ast.OpMul {
			return evalStringMultiplication(l.StringValue(), r.IntValue())
		}
	case *object.Bytes:
		return evalBytesInfixExpression(operator, l, right)
	case *object.FloatArray:
		if operator == ast.OpAdd {
			if r, ok := right.(*object.FloatArray); ok {
				newData := make([]float64, len(l.Data)+len(r.Data))
				copy(newData, l.Data)
				copy(newData[len(l.Data):], r.Data)
				if l.Is2D() && r.Is2D() {
					return object.NewFloatArray2D(newData, l.Rows()+r.Rows(), l.Cols())
				}
				return object.NewFloatArray1D(newData)
			}
			return errors.NewTypeError("FLOAT_ARRAY", right.Type().String())
		}
	case *object.Instance:
		if result := evalInstanceInfixExpression(ctx, operator, l, right, env); result != nil {
			return result
		}
		// Reflected comparison (Python rich comparisons): when the left
		// operand defines no dunder for this operator, try the mirrored
		// dunder on the right operand.
		if result := evalReflectedInstanceComparison(ctx, operator, left, right, env); result != nil {
			return result
		}
		// As in Python, an operand of another class may handle it reflected.
		if rInst, ok := right.(*object.Instance); ok && rInst.Class != l.Class {
			if result := evalReflectedArithmetic(ctx, operator, left, rInst, env); result != nil {
				return result
			}
		}
	case *object.Tuple:
		switch operator {
		case ast.OpLt, ast.OpGt, ast.OpLte, ast.OpGte:
			// Python ordering for tuples: element-wise, tuples only.
			if r, ok := right.(*object.Tuple); ok {
				cmp, errObj := compareForSort(ctx, l, r, env)
				if errObj != nil {
					return errObj
				}
				return orderResult(operator, cmp)
			}
			// A tuple subclass (a named tuple) on the right compares itself.
			if result := evalReflectedInstanceComparison(ctx, operator, left, right, env); result != nil {
				return result
			}
		case ast.OpAdd:
			if r, ok := right.(*object.Tuple); ok {
				if errObj := checkElementCount(len(l.Elements) + len(r.Elements)); errObj != nil {
					return errObj
				}
				result := make([]object.Object, len(l.Elements)+len(r.Elements))
				copy(result, l.Elements)
				copy(result[len(l.Elements):], r.Elements)
				object.TrackSlice(result)
				return &object.Tuple{Elements: result}
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpMul:
			if r, ok := boolAsInt(right).(*object.Integer); ok {
				elements, errObj := repeatElements(l.Elements, r.IntValue())
				if errObj != nil {
					return errObj
				}
				return &object.Tuple{Elements: elements}
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpEq, ast.OpNeq:
			if _, ok := right.(*object.Instance); ok {
				if result := evalReflectedInstanceComparison(ctx, operator, left, right, env); result != nil {
					return result
				}
			}
			eq, rerr := objectsDeepEqual(ctx, left, right)
			if rerr != nil {
				return rerr
			}
			return nativeBoolToBooleanObject(eq == (operator == ast.OpEq))
		}
	case *object.List:
		switch operator {
		case ast.OpLt, ast.OpGt, ast.OpLte, ast.OpGte:
			// Python ordering for sequences: element-wise, lists only
			// compare with lists (mixed list/tuple is a TypeError).
			if r, ok := right.(*object.List); ok {
				cmp, errObj := compareForSort(ctx, l, r, env)
				if errObj != nil {
					return errObj
				}
				return orderResult(operator, cmp)
			}
		case ast.OpAdd:
			var rightElems []object.Object
			switch r := right.(type) {
			case *object.List:
				rightElems = r.Elements
			case *object.Tuple:
				rightElems = r.Elements
			default:
				return newUnsupportedOperandError(operator, left, right)
			}
			if errObj := checkElementCount(len(l.Elements) + len(rightElems)); errObj != nil {
				return errObj
			}
			result := make([]object.Object, len(l.Elements)+len(rightElems))
			copy(result, l.Elements)
			copy(result[len(l.Elements):], rightElems)
			object.TrackSlice(result)
			return &object.List{Elements: result}
		case ast.OpMul:
			if r, ok := boolAsInt(right).(*object.Integer); ok {
				elements, errObj := repeatElements(l.Elements, r.IntValue())
				if errObj != nil {
					return errObj
				}
				return &object.List{Elements: elements}
			}
			return newUnsupportedOperandError(operator, left, right)
		}
	case *object.Dict:
		// Dict merge (PEP 584): d1 | d2 builds a new dict with d2's keys
		// winning on conflicts; both operands are left unchanged. The |= form
		// flows through here too via the augmented-assignment base op.
		if operator == ast.OpBitOr {
			r, ok := right.(*object.Dict)
			if !ok {
				return newUnsupportedOperandError(operator, left, right)
			}
			if errObj := checkDictMerge(l, r); errObj != nil {
				return errObj
			}
			merged := object.NewDictSized(l.Len() + r.Len())
			merged.StoreFrom(l)
			merged.StoreFrom(r)
			return merged
		}
	case *object.DictKeys, *object.DictItems:
		// Keys and items views are set-like: & | - ^ give sets.
		if isSetAlgebraOp(operator) {
			if ls, rs, errObj := setAlgebraOperands(ctx, left, right, env); errObj != nil || ls != nil {
				if errObj != nil {
					return errObj
				}
				return evalInfixExpression(ctx, operator, ls, rs, env)
			}
		}
	case *object.Set:
		// A keys or items view on the right acts as a set: s & d.keys().
		switch right.(type) {
		case *object.DictKeys, *object.DictItems:
			if isSetAlgebraOp(operator) {
				ls, rs, errObj := setAlgebraOperands(ctx, left, right, env)
				if errObj != nil {
					return errObj
				}
				return evalInfixExpression(ctx, operator, ls, rs, env)
			}
		}
		// Set algebra operators. Both operands must be sets (matching Python);
		// for iterable operands use the .intersection()/.union()/etc. methods.
		switch operator {
		case ast.OpBitAnd:
			if r, ok := right.(*object.Set); ok {
				return l.Intersection(r)
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpBitOr:
			if r, ok := right.(*object.Set); ok {
				if errObj := checkSetMerge(l, r); errObj != nil {
					return errObj
				}
				return l.Union(r)
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpSub:
			if r, ok := right.(*object.Set); ok {
				return l.Difference(r)
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpBitXor:
			if r, ok := right.(*object.Set); ok {
				return l.SymmetricDifference(r)
			}
			return newUnsupportedOperandError(operator, left, right)
		case ast.OpLt, ast.OpLte, ast.OpGt, ast.OpGte, ast.OpEq, ast.OpNeq:
			// Python set comparisons are subset/superset tests, by content.
			r, ok := right.(*object.Set)
			if !ok {
				if operator == ast.OpEq {
					return FALSE
				}
				if operator == ast.OpNeq {
					return TRUE
				}
				return newUnsupportedOperandError(operator, left, right)
			}
			subset := l.Len() <= r.Len()
			if subset {
				for k := range l.All() {
					if !r.ContainsKeyed(k) {
						subset = false
						break
					}
				}
			}
			superset := r.Len() <= l.Len()
			if superset {
				for k := range r.All() {
					if !l.ContainsKeyed(k) {
						superset = false
						break
					}
				}
			}
			var b bool
			switch operator {
			case ast.OpLt:
				b = subset && l.Len() < r.Len()
			case ast.OpLte:
				b = subset
			case ast.OpGt:
				b = superset && r.Len() < l.Len()
			case ast.OpGte:
				b = superset
			case ast.OpEq:
				b = subset && superset
			default: // OpNeq
				b = !(subset && superset)
			}
			return nativeBoolToBooleanObject(b)
		}
	}

	if rb, ok := right.(*object.Boolean); ok {
		if operator >= ast.OpAdd && operator <= ast.OpNeq {
			rv := boolToInt64(rb.BoolValue())
			return evalInfixExpression(ctx, operator, left, object.NewInteger(rv), env)
		}
	}

	switch operator {
	case ast.OpEq:
		if la, ok := left.(*object.FloatArray); ok {
			if ra, ok := right.(*object.FloatArray); ok {
				return nativeBoolToBooleanObject(floatArraysEqual(la, ra))
			}
			return FALSE
		}
		// The checked comparison dispatches __eq__ on instances (also
		// inside containers) and falls back to structural equality.
		eq, rerr := evalObjectsEqualChecked(ctx, left, right, env)
		if rerr != nil {
			return rerr
		}
		return nativeBoolToBooleanObject(eq)
	case ast.OpNeq:
		if la, ok := left.(*object.FloatArray); ok {
			if ra, ok := right.(*object.FloatArray); ok {
				return nativeBoolToBooleanObject(!floatArraysEqual(la, ra))
			}
			return TRUE
		}
		eq, rerr := evalObjectsEqualChecked(ctx, left, right, env)
		if rerr != nil {
			return rerr
		}
		return nativeBoolToBooleanObject(!eq)
	default:
		// int | None, list[int] | str: a union of types.
		if operator == ast.OpBitOr && isTypeOperand(left) && isTypeOperand(right) {
			return object.NewTypeUnion([]object.Object{left, right})
		}
		return newUnsupportedOperandError(operator, left, right)
	}
}

func floatArraysEqual(left, right *object.FloatArray) bool {
	if len(left.Shape) != len(right.Shape) {
		return false
	}
	for i := range left.Shape {
		if left.Shape[i] != right.Shape[i] {
			return false
		}
	}
	if len(left.Data) != len(right.Data) {
		return false
	}
	for i := range left.Data {
		if left.Data[i] != right.Data[i] {
			return false
		}
	}
	return true
}

// orderResult maps a three-way comparison to the boolean result of an
// ordering operator (<, <=, >, >=), Python-style.
func orderResult(operator ast.Op, cmp int) object.Object {
	switch operator {
	case ast.OpLt:
		return nativeBoolToBooleanObject(cmp < 0)
	case ast.OpGt:
		return nativeBoolToBooleanObject(cmp > 0)
	case ast.OpLte:
		return nativeBoolToBooleanObject(cmp <= 0)
	case ast.OpGte:
		return nativeBoolToBooleanObject(cmp >= 0)
	}
	return errors.NewTypeErrorTagged("%s: type mismatch", errors.ErrTypeError)
}

// newUnsupportedOperandError builds Python's arithmetic TypeError
// ("unsupported operand type(s) for +: 'int' and 'str'") as a typed Error so
// it keeps line/library stamping and converts to a catchable exception.
func newUnsupportedOperandError(operator ast.Op, left, right object.Object) object.Object {
	return unsupportedOperandTypes(operator, getTypeName(left), getTypeName(right))
}

// unsupportedOperandTypes builds the TypeError for a binary operator applied
// to operand types it does not support, with Python's wording for each kind
// of operator.
func unsupportedOperandTypes(operator ast.Op, lname, rname string) *object.Error {
	var msg string
	switch operator {
	case ast.OpLt, ast.OpGt, ast.OpLte, ast.OpGte:
		msg = fmt.Sprintf("'%s' not supported between instances of '%s' and '%s'", operator.String(), lname, rname)
	case ast.OpPow:
		msg = fmt.Sprintf("unsupported operand type(s) for ** or pow(): '%s' and '%s'", lname, rname)
	case ast.OpMul:
		if isSequenceTypeName(lname) {
			msg = fmt.Sprintf("can't multiply sequence by non-int of type '%s'", rname)
		} else if isSequenceTypeName(rname) {
			msg = fmt.Sprintf("can't multiply sequence by non-int of type '%s'", lname)
		}
	case ast.OpAdd:
		if lname == "str" || lname == "list" || lname == "tuple" {
			msg = fmt.Sprintf("can only concatenate %s (not %q) to %s", lname, rname, lname)
		}
	}
	if msg == "" {
		msg = fmt.Sprintf("unsupported operand type(s) for %s: '%s' and '%s'", operator.String(), lname, rname)
	}
	return &object.Error{Message: msg, ExceptionType: object.ExceptionTypeTypeError}
}

func isSequenceTypeName(name string) bool {
	return name == "str" || name == "list" || name == "tuple" || name == "bytes"
}

// intOverflowError is the catchable OverflowError for int64-bound arithmetic
// that leaves the representable range: Python would compute a big int, so a
// silent wraparound (the old behaviour) is a wrong answer with no error.
func intOverflowError(op string) object.Object {
	err := errors.NewError("integer arithmetic result too large for int64 (%s); scriptling ints are 64-bit", op)
	err.ExceptionType = object.ExceptionTypeOverflowError
	return err
}

// checked int64 arithmetic: each returns (result, true) or (_, false) on overflow.
func addOv(a, b int64) (int64, bool) {
	s := a + b
	if (a > 0 && b > 0 && s < 0) || (a < 0 && b < 0 && s >= 0) {
		return 0, false
	}
	return s, true
}

func subOv(a, b int64) (int64, bool) {
	d := a - b
	if (a >= 0 && b < 0 && d < 0) || (a < 0 && b > 0 && d > 0) {
		return 0, false
	}
	return d, true
}

func mulOv(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	p := a * b
	if p/b != a || (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
		return 0, false
	}
	return p, true
}

func evalIntegerInfixExpression(operator ast.Op, leftVal, rightVal int64) object.Object {
	switch operator {
	case ast.OpAdd:
		if s, ok := addOv(leftVal, rightVal); ok {
			return object.NewInteger(s)
		}
		return intOverflowError("+")
	case ast.OpSub:
		if d, ok := subOv(leftVal, rightVal); ok {
			return object.NewInteger(d)
		}
		return intOverflowError("-")
	case ast.OpMul:
		if p, ok := mulOv(leftVal, rightVal); ok {
			return object.NewInteger(p)
		}
		return intOverflowError("*")
	case ast.OpDiv:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		return object.NewFloat(float64(leftVal) / float64(rightVal))
	case ast.OpFloorDiv:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		// Python floors toward negative infinity; Go truncates toward zero,
		// so adjust when the signs differ and the division is inexact.
		if leftVal == math.MinInt64 && rightVal == -1 {
			return intOverflowError("//")
		}
		q := leftVal / rightVal
		if leftVal%rightVal != 0 && (leftVal < 0) != (rightVal < 0) {
			q--
		}
		return object.NewInteger(q)
	case ast.OpPow:
		if rightVal < 0 {
			return evalFloatInfixValues(ast.OpPow, float64(leftVal), float64(rightVal))
		}
		// Compute with overflow checks; leaving int64 raises instead of
		// silently degrading to a float (Python computes the exact big int).
		result := int64(1)
		base := leftVal
		exp := rightVal
		overflow := false
		for exp > 0 {
			if exp%2 == 1 {
				var ok bool
				result, ok = mulOv(result, base)
				if !ok {
					overflow = true
					break
				}
			}
			if exp > 1 {
				var ok bool
				base, ok = mulOv(base, base)
				if !ok {
					overflow = true
					break
				}
			}
			exp /= 2
		}
		if overflow {
			return intOverflowError("**")
		}
		return object.NewInteger(result)
	case ast.OpMod:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		// Python's % takes the sign of the divisor; Go's takes the sign of
		// the dividend, so fold the remainder over when they disagree.
		m := leftVal % rightVal
		if m != 0 && (m < 0) != (rightVal < 0) {
			m += rightVal
		}
		return object.NewInteger(m)
	case ast.OpBitAnd:
		return object.NewInteger(leftVal & rightVal)
	case ast.OpBitOr:
		return object.NewInteger(leftVal | rightVal)
	case ast.OpBitXor:
		return object.NewInteger(leftVal ^ rightVal)
	case ast.OpLShift:
		if rightVal < 0 {
			return &object.Exception{
				Message:       "negative shift count",
				ExceptionType: object.ExceptionTypeValueError,
				Raised:        true,
			}
		}
		if rightVal < 64 {
			if leftVal > 0 && leftVal > (math.MaxInt64>>uint(rightVal)) {
				return intOverflowError("<<")
			}
			if leftVal < 0 && leftVal < (math.MinInt64>>uint(rightVal)) {
				return intOverflowError("<<")
			}
			return object.NewInteger(leftVal << uint64(rightVal))
		}
		// Shift counts >= 64: only zero stays representable.
		if leftVal == 0 {
			return object.NewInteger(0)
		}
		return intOverflowError("<<")
	case ast.OpRShift:
		if rightVal < 0 {
			return &object.Exception{
				Message:       "negative shift count",
				ExceptionType: object.ExceptionTypeValueError,
				Raised:        true,
			}
		}
		return object.NewInteger(leftVal >> uint64(rightVal))
	case ast.OpLt:
		return nativeBoolToBooleanObject(leftVal < rightVal)
	case ast.OpGt:
		return nativeBoolToBooleanObject(leftVal > rightVal)
	case ast.OpLte:
		return nativeBoolToBooleanObject(leftVal <= rightVal)
	case ast.OpGte:
		return nativeBoolToBooleanObject(leftVal >= rightVal)
	case ast.OpEq:
		return nativeBoolToBooleanObject(leftVal == rightVal)
	case ast.OpNeq:
		return nativeBoolToBooleanObject(leftVal != rightVal)
	default:
		return unsupportedOperandTypes(operator, "int", "int")
	}
}

func evalFloatInfixExpression(operator ast.Op, left, right object.Object) object.Object {
	leftVal, ok := numericFloatValue(left)
	if !ok {
		return newUnsupportedOperandError(operator, left, right)
	}
	rightVal, ok := numericFloatValue(right)
	if !ok {
		switch operator {
		case ast.OpEq:
			return FALSE
		case ast.OpNeq:
			return TRUE
		}
		return newUnsupportedOperandError(operator, left, right)
	}
	return evalFloatInfixValues(operator, leftVal, rightVal)
}

func evalFloatInfixValues(operator ast.Op, leftVal, rightVal float64) object.Object {
	switch operator {
	case ast.OpAdd:
		return object.NewFloat(leftVal + rightVal)
	case ast.OpSub:
		return object.NewFloat(leftVal - rightVal)
	case ast.OpMul:
		return object.NewFloat(leftVal * rightVal)
	case ast.OpDiv:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		return object.NewFloat(leftVal / rightVal)
	case ast.OpFloorDiv:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		q, _ := pyFloatDivmod(leftVal, rightVal)
		return object.NewFloat(q)
	case ast.OpMod:
		if rightVal == 0 {
			return errors.NewZeroDivisionError()
		}
		// Python's % takes the sign of the divisor, like the integer path.
		m := math.Mod(leftVal, rightVal)
		if m != 0 && (m < 0) != (rightVal < 0) {
			m += rightVal
		} else if m == 0 {
			// A zero result takes the divisor's sign too: 7 % -0.5 is -0.0.
			m = math.Copysign(0, rightVal)
		}
		return object.NewFloat(m)
	case ast.OpPow:
		if leftVal == 0 && rightVal < 0 {
			return &object.Error{Message: "zero to a negative power", ExceptionType: object.ExceptionTypeZeroDivisionError}
		}
		r := math.Pow(leftVal, rightVal)
		if math.IsInf(r, 0) && !math.IsInf(leftVal, 0) && !math.IsInf(rightVal, 0) {
			// A finite power too large for a float: Python's OverflowError.
			return errors.NewOverflowError("(34, 'Result too large')")
		}
		return object.NewFloat(r)
	case ast.OpLt:
		return nativeBoolToBooleanObject(leftVal < rightVal)
	case ast.OpGt:
		return nativeBoolToBooleanObject(leftVal > rightVal)
	case ast.OpLte:
		return nativeBoolToBooleanObject(leftVal <= rightVal)
	case ast.OpGte:
		return nativeBoolToBooleanObject(leftVal >= rightVal)
	case ast.OpEq:
		return nativeBoolToBooleanObject(leftVal == rightVal)
	case ast.OpNeq:
		return nativeBoolToBooleanObject(leftVal != rightVal)
	default:
		// Only the bitwise and shift operators reach here; the operand
		// types are not known, and at least one of them is a float.
		return unsupportedOperandTypes(operator, "float", "float")
	}
}

func numericFloatValue(obj object.Object) (float64, bool) {
	switch v := obj.(type) {
	case *object.Float:
		return v.FloatValue(), true
	case *object.Integer:
		return float64(v.IntValue()), true
	default:
		return 0, false
	}
}

func evalStringInfixExpression(operator ast.Op, leftVal, rightVal string) object.Object {
	switch operator {
	case ast.OpAdd:
		if len(leftVal) == 0 {
			return object.NewString(rightVal)
		}
		if len(rightVal) == 0 {
			return object.NewString(leftVal)
		}
		if errObj := checkConcat(len(leftVal) + len(rightVal)); errObj != nil {
			return errObj
		}
		return object.NewString(leftVal + rightVal)
	case ast.OpEq:
		return nativeBoolToBooleanObject(leftVal == rightVal)
	case ast.OpNeq:
		return nativeBoolToBooleanObject(leftVal != rightVal)
	case ast.OpLt:
		return nativeBoolToBooleanObject(leftVal < rightVal)
	case ast.OpGt:
		return nativeBoolToBooleanObject(leftVal > rightVal)
	case ast.OpLte:
		return nativeBoolToBooleanObject(leftVal <= rightVal)
	case ast.OpGte:
		return nativeBoolToBooleanObject(leftVal >= rightVal)
	default:
		return unsupportedOperandTypes(operator, "str", "str")
	}
}

// evalStringPercentFormat implements Python-style % string formatting.
// Supports: %s, %d, %i, %f, %e, %g, %x, %X, %o, %c, %r, %%
// With width/precision: %10s, %-10s, %.2f, %05d, etc.
// Right side can be a single value or a tuple of values.
func evalStringPercentFormat(ctx context.Context, format string, right object.Object, env *object.Environment) object.Object {
	// Collect values: if right is a tuple, use its elements; otherwise single value
	var values []object.Object
	if tuple, ok := right.(*object.Tuple); ok {
		values = tuple.Elements
	} else {
		values = []object.Object{right}
	}

	var result strings.Builder
	valueIdx := 0
	usedNamedKey := false
	i := 0

	for i < len(format) {
		if format[i] == '%' {
			i++
			if i >= len(format) {
				return errors.NewValueError("incomplete format string ending with %%")
			}
			// Literal %%
			if format[i] == '%' {
				result.WriteByte('%')
				i++
				continue
			}

			// Parse format specifier: %[(key)][flags][width][.precision]type
			specStart := i - 1

			// Named form: %(key)s reads the value from a dict right-hand
			// side (the logging/template idiom).
			key := ""
			hasKey := false
			if format[i] == '(' {
				end := strings.IndexByte(format[i:], ')')
				if end < 0 {
					return errors.NewValueError("incomplete format key in format string")
				}
				key = format[i+1 : i+end]
				hasKey = true
				i += end + 1
				if i >= len(format) {
					return errors.NewValueError("incomplete format string")
				}
				// The spec handed to the formatter excludes the key.
				specStart = i
			}

			// Flags
			for i < len(format) && (format[i] == '-' || format[i] == '+' || format[i] == ' ' || format[i] == '#' || format[i] == '0') {
				i++
			}
			// A * width or precision takes its value from the arguments,
			// ahead of the value formatted.
			var starVals []int64
			takeStar := func() object.Object {
				if hasKey {
					return errors.NewTypeErrorTagged("* wants int")
				}
				if valueIdx >= len(values) {
					return errors.NewTypeErrorTagged("not enough arguments for format string")
				}
				n, ok := boolAsInt(values[valueIdx]).(*object.Integer)
				if !ok {
					return errors.NewTypeErrorTagged("* wants int")
				}
				valueIdx++
				starVals = append(starVals, n.IntValue())
				return nil
			}
			// Width (number or *) and precision, each bounded by the value
			// limit since either can size the result.
			specSize := int64(0)
			if i < len(format) && format[i] == '*' {
				if errObj := takeStar(); errObj != nil {
					return errObj
				}
				specSize = min(max(starVals[0], -starVals[0]), absoluteMaxBytes+1)
				i++
			}
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				specSize = min(specSize*10+int64(format[i]-'0'), absoluteMaxBytes+1)
				i++
			}
			// Precision
			if i < len(format) && format[i] == '.' {
				i++
				precision := int64(0)
				if i < len(format) && format[i] == '*' {
					if errObj := takeStar(); errObj != nil {
						return errObj
					}
					precision = min(max(starVals[len(starVals)-1], 0), absoluteMaxBytes+1)
					i++
				}
				for i < len(format) && format[i] >= '0' && format[i] <= '9' {
					precision = min(precision*10+int64(format[i]-'0'), absoluteMaxBytes+1)
					i++
				}
				specSize = max(specSize, precision)
			}
			if specSize > 0 {
				if errObj := checkWidth("formatted value", specSize); errObj != nil {
					return errObj
				}
			}

			if i >= len(format) {
				return errors.NewValueError("incomplete format string")
			}

			// Without a key, specStart sits on the '%' itself; with a named
			// key it was advanced past the key and needs the '%' back.
			spec := format[specStart : i+1]
			if hasKey {
				spec = "%" + spec
			}
			for _, n := range starVals {
				// A negative * width left-justifies, as in Python.
				spec = strings.Replace(spec, "*", strconv.FormatInt(n, 10), 1)
			}
			conversion := format[i]
			i++

			var val object.Object
			if hasKey {
				dict, ok := right.(*object.Dict)
				if !ok {
					return &object.Exception{
						Message:       "format requires a mapping",
						ExceptionType: object.ExceptionTypeTypeError,
						Raised:        true,
					}
				}
				pair, found := dict.GetByString(key)
				if !found {
					return object.NewKeyError(object.NewString(key), object.ReprString(key))
				}
				val = pair.Value
				usedNamedKey = true
			} else {
				if valueIdx >= len(values) {
					return errors.NewTypeErrorTagged("not enough arguments for format string")
				}
				val = values[valueIdx]
				valueIdx++
			}

			formatted, err := formatPercentValue(ctx, spec, conversion, val, env)
			if err != nil {
				return err
			}
			result.WriteString(formatted)
		} else {
			result.WriteByte(format[i])
			i++
		}
	}

	if valueIdx < len(values) && !usedNamedKey {
		return errors.NewTypeErrorTagged("not all arguments converted during string formatting")
	}

	return object.NewString(result.String())
}

// percentNumericInstance converts an instance for a numeric % conversion
// with __int__ (or __index__) or __float__; nil when it has neither.
func percentNumericInstance(ctx context.Context, inst *object.Instance, conversion byte, env *object.Environment) object.Object {
	switch conversion {
	case 'd', 'i', 'u':
		for _, name := range []string{"__int__", "__index__"} {
			if r := callDunderMethod(ctx, inst, name, nil, env); r != nil {
				return r
			}
		}
	case 'x', 'X', 'o', 'c':
		return callDunderMethod(ctx, inst, "__index__", nil, env)
	case 'f', 'F', 'e', 'E', 'g', 'G':
		return callDunderMethod(ctx, inst, "__float__", nil, env)
	}
	return nil
}

// applyStringSpec applies a % format's width/precision/flags to a string
// body (for %s and %r): zero-padding is not a string conversion in Python, so
// the 0 flag is dropped; width pads with spaces, '-' left-justifies, and
// precision truncates.
func applyStringSpec(spec string, body string) string {
	goSpec := spec[:len(spec)-1]
	// Drop only a flag '0' (zero-padding), not the '0' digits of the width:
	// flags sit between '%' and the width.
	if i := 1; i < len(goSpec) {
		for i < len(goSpec) && (goSpec[i] == '-' || goSpec[i] == '+' || goSpec[i] == ' ' || goSpec[i] == '#' || goSpec[i] == '0') {
			i++
		}
		flags := goSpec[1:i]
		flags = strings.ReplaceAll(flags, "0", "")
		goSpec = "%" + flags + goSpec[i:]
	}
	return fmt.Sprintf(goSpec+"s", body)
}

// formatPercentValue formats a single value according to a Python % format specifier.
func formatPercentValue(ctx context.Context, spec string, conversion byte, val object.Object, env *object.Environment) (string, object.Object) {
	if inst, ok := val.(*object.Instance); ok {
		// A numeric conversion of an instance goes through int() or
		// float(), as in Python: '%.2f' % Decimal('1.005').
		if v := percentNumericInstance(ctx, inst, conversion, env); v != nil {
			if propagates(v) {
				return "", v
			}
			val = v
		}
	}
	switch conversion {
	case 'f', 'F', 'e', 'E', 'g', 'G':
		// inf and nan read as Python spells them, not Go's +Inf and NaN.
		if f, ok := val.(*object.Float); ok && (math.IsInf(f.FloatValue(), 0) || math.IsNaN(f.FloatValue())) {
			v := f.FloatValue()
			s := nonFiniteStr(v, conversion == 'F' || conversion == 'E' || conversion == 'G')
			if !(v < 0) && strings.IndexByte(spec, '+') >= 0 {
				s = "+" + s
			} else if !(v < 0) && strings.IndexByte(spec, ' ') >= 0 {
				s = " " + s
			}
			if dot := strings.IndexByte(spec, '.'); dot >= 0 {
				spec = spec[:dot] + spec[len(spec)-1:]
			}
			return applyStringSpec(spec, s), nil
		}
	}
	switch conversion {
	case 's', 'r', 'a':
		// %s and %r convert exactly like str() and repr(); a raise from a
		// dunder propagates, and the width/precision spec applies after.
		rendered, rerr := renderConvertedValue(ctx, val, string(conversion), env)
		if rerr != nil {
			return "", rerr
		}
		return applyStringSpec(spec, rendered), nil
	case 'F':
		floatVal, err := percentFloatArg(val)
		if err != nil {
			return "", errors.NewTypeErrorTagged("%%%c format: a number is required, not %s", conversion, val.Type().String())
		}
		return fmt.Sprintf(spec[:len(spec)-1]+"f", floatVal), nil
	case 'd', 'i', 'u':
		var intVal int64
		switch v := val.(type) {
		case *object.Integer:
			intVal = v.IntValue()
		case *object.Float:
			intVal = int64(v.FloatValue())
		case *object.Boolean:
			if v.BoolValue() {
				intVal = 1
			}
		default:
			return "", errors.NewTypeErrorTagged("%%%c format: a number is required, not %s", conversion, val.Type().String())
		}
		return fmt.Sprintf(spec[:len(spec)-1]+"d", intVal), nil
	case 'f':
		floatVal, err := percentFloatArg(val)
		if err != nil {
			return "", errors.NewTypeErrorTagged("%%%c format: a number is required, not %s", conversion, val.Type().String())
		}
		return fmt.Sprintf(spec[:len(spec)-1]+"f", floatVal), nil
	case 'e', 'E':
		floatVal, err := percentFloatArg(val)
		if err != nil {
			return "", errors.NewTypeErrorTagged("%%%c format: a number is required, not %s", conversion, val.Type().String())
		}
		return fmt.Sprintf(spec[:len(spec)-1]+string(conversion), floatVal), nil
	case 'g', 'G':
		floatVal, err := percentFloatArg(val)
		if err != nil {
			return "", errors.NewTypeErrorTagged("%%%c format: a number is required, not %s", conversion, val.Type().String())
		}
		goSpec := spec[:len(spec)-1]
		if !strings.Contains(goSpec, ".") {
			// Python's %g defaults to 6 significant digits (Go's is the
			// shortest round-trip form).
			goSpec += ".6"
		}
		return fmt.Sprintf(goSpec+string(conversion), floatVal), nil
	case 'x':
		intVal, err := val.AsInt()
		if _, isFloat := val.(*object.Float); err != nil || isFloat {
			return "", errors.NewTypeErrorTagged("%%%c format: an integer is required, not %s", conversion, getTypeName(val))
		}
		return fmt.Sprintf(spec[:len(spec)-1]+"x", intVal), nil
	case 'X':
		intVal, err := val.AsInt()
		if _, isFloat := val.(*object.Float); err != nil || isFloat {
			return "", errors.NewTypeErrorTagged("%%%c format: an integer is required, not %s", conversion, getTypeName(val))
		}
		return fmt.Sprintf(spec[:len(spec)-1]+"X", intVal), nil
	case 'o':
		intVal, err := val.AsInt()
		if _, isFloat := val.(*object.Float); err != nil || isFloat {
			return "", errors.NewTypeErrorTagged("%%%c format: an integer is required, not %s", conversion, getTypeName(val))
		}
		out := fmt.Sprintf(spec[:len(spec)-1]+"o", intVal)
		// Python's alternate octal form prefixes 0o (Go's prefixes 0).
		if strings.Contains(spec, "#") {
			if out == "0" {
				out = "0o0"
			} else if strings.HasPrefix(out, "0") {
				out = "0o" + out[1:]
			} else if strings.HasPrefix(out, "-0") {
				out = "-0o" + out[2:]
			}
		}
		return out, nil
	case 'c':
		switch v := boolAsInt(val).(type) {
		case *object.Integer:
			code := v.IntValue()
			if code < 0 || code > 0x10ffff {
				return "", errors.NewOverflowError("%%c arg not in range(0x110000)")
			}
			return string(rune(code)), nil
		case *object.String:
			if len(v.StringValue()) != 1 {
				return "", errors.NewTypeErrorTagged("%%c requires int or char")
			}
			return v.StringValue(), nil
		default:
			return "", errors.NewTypeErrorTagged("%%c requires int or char")
		}
	default:
		return "", errors.NewValueError("unsupported format character '%c' (0x%x)", conversion, conversion)
	}
}

// repeatElements returns elems repeated multiplier times, an empty slice for a
// non-positive multiplier or empty elems, or the repetition error when the
// result would be larger than the interpreter allows. checkRepetition bounds
// the element count, so neither the int conversion nor slices.Repeat's
// internal size arithmetic can overflow.
func repeatElements(elems []object.Object, multiplier int64) ([]object.Object, object.Object) {
	if multiplier <= 0 || len(elems) == 0 {
		return []object.Object{}, nil
	}
	if errObj := checkRepetition(multiplier, int64(len(elems)), slotBytes); errObj != nil {
		return nil, errObj
	}
	result := slices.Repeat(elems, int(multiplier))
	object.TrackSlice(result)
	return result, nil
}

func evalStringMultiplication(str string, multiplier int64) object.Object {
	if multiplier < 0 {
		return object.NewString("")
	}
	// An empty operand stays empty whatever the multiplier: without this the
	// repeat loop runs multiplier times over nothing, a pure CPU burn.
	if len(str) == 0 {
		return object.NewString("")
	}
	if errObj := checkRepetition(multiplier, int64(len(str)), 1); errObj != nil {
		return errObj
	}
	return object.NewString(strings.Repeat(str, int(multiplier)))
}

// evalBytesInfixExpression handles binary operators where the left operand is
// Bytes. Supports concatenation (+), repetition (*), equality/ordering
// comparisons against other Bytes, and int * Bytes (mirroring String * int).
// Mixing Bytes with String raises a type error (strict mode).
func evalBytesInfixExpression(operator ast.Op, left *object.Bytes, right object.Object) object.Object {
	// int * bytes → repetition (so 3 * b"ab" == b"ababab")
	if r, ok := boolAsInt(right).(*object.Integer); ok && operator == ast.OpMul {
		return evalBytesMultiplication(left, r.IntValue())
	}
	if r, ok := right.(*object.Bytes); ok {
		switch operator {
		case ast.OpAdd:
			if errObj := checkConcat(left.Len() + r.Len()); errObj != nil {
				return errObj
			}
			joined := make([]byte, 0, left.Len()+r.Len())
			joined = append(joined, left.BytesValue()...)
			joined = append(joined, r.BytesValue()...)
			return object.NewBytes(joined)
		case ast.OpEq:
			return nativeBoolToBooleanObject(left.Equal(r))
		case ast.OpNeq:
			return nativeBoolToBooleanObject(!left.Equal(r))
		case ast.OpLt:
			return nativeBoolToBooleanObject(bytes.Compare(left.BytesValue(), r.BytesValue()) < 0)
		case ast.OpGt:
			return nativeBoolToBooleanObject(bytes.Compare(left.BytesValue(), r.BytesValue()) > 0)
		case ast.OpLte:
			return nativeBoolToBooleanObject(bytes.Compare(left.BytesValue(), r.BytesValue()) <= 0)
		case ast.OpGte:
			return nativeBoolToBooleanObject(bytes.Compare(left.BytesValue(), r.BytesValue()) >= 0)
		}
		return unsupportedOperandTypes(operator, "bytes", "bytes")
	}
	// Equality with another type is False, never an error.
	switch operator {
	case ast.OpEq:
		return FALSE
	case ast.OpNeq:
		return TRUE
	}
	return newUnsupportedOperandError(operator, left, right)
}

// evalBytesMultiplication returns a Bytes value whose content is the input
// repeated n times. A negative count yields empty bytes (matching String).
func evalBytesMultiplication(b *object.Bytes, multiplier int64) object.Object {
	if multiplier <= 0 {
		return object.NewBytes(nil)
	}
	src := b.BytesValue()
	srcLen := len(src)
	if srcLen == 0 {
		return object.NewBytes(nil)
	}
	if errObj := checkRepetition(multiplier, int64(srcLen), 1); errObj != nil {
		return errObj
	}
	// checkRepetition bounds the byte count, so bytes.Repeat's internal size
	// arithmetic cannot overflow.
	return object.NewBytes(bytes.Repeat(src, int(multiplier)))
}

// callDunderMethod calls a dunder method on an instance, returning nil if not defined.
// Returns the result string object for __str__/__repr__, or the raw result for others.
func callDunderMethod(ctx context.Context, inst *object.Instance, method string, args []object.Object, env *object.Environment) object.Object {
	if fn, ok := inst.Class.LookupMember(method); ok {
		newArgs := prependSelf(inst, args)
		result := applyFunctionWithContext(ctx, fn, newArgs, object.Kwargs{}, env)
		if object.IsError(result) {
			return result
		}
		return result
	}
	return nil
}

// operatorToDunderMethod maps operators to their corresponding dunder method names
var operatorToDunderMethod = map[ast.Op]string{
	ast.OpLt:       "__lt__",
	ast.OpGt:       "__gt__",
	ast.OpLte:      "__le__",
	ast.OpGte:      "__ge__",
	ast.OpEq:       "__eq__",
	ast.OpNeq:      "__ne__",
	ast.OpAdd:      "__add__",
	ast.OpSub:      "__sub__",
	ast.OpMul:      "__mul__",
	ast.OpDiv:      "__truediv__",
	ast.OpFloorDiv: "__floordiv__",
	ast.OpMod:      "__mod__",
	ast.OpBitOr:    "__or__",
	ast.OpBitAnd:   "__and__",
	ast.OpBitXor:   "__xor__",
	ast.OpPow:      "__pow__",
	ast.OpLShift:   "__lshift__",
	ast.OpRShift:   "__rshift__",
}

// reflectedArithmeticDunder maps an arithmetic operator to the dunder its
// right operand implements to handle it reflected.
var reflectedArithmeticDunder = map[ast.Op]string{
	ast.OpAdd:      "__radd__",
	ast.OpSub:      "__rsub__",
	ast.OpMul:      "__rmul__",
	ast.OpDiv:      "__rtruediv__",
	ast.OpFloorDiv: "__rfloordiv__",
	ast.OpMod:      "__rmod__",
	ast.OpBitOr:    "__ror__",
	ast.OpBitAnd:   "__rand__",
	ast.OpBitXor:   "__rxor__",
	ast.OpPow:      "__rpow__",
	ast.OpLShift:   "__rlshift__",
	ast.OpRShift:   "__rrshift__",
}

// formatsAnyOperand reports whether left handles operator for every right
// operand itself, so the right operand's reflected method is never consulted:
// str % x and bytes % x are formatting, not arithmetic.
func formatsAnyOperand(operator ast.Op, left object.Object) bool {
	if operator != ast.OpMod {
		return false
	}
	switch left.(type) {
	case *object.String, *object.Bytes:
		return true
	}
	return false
}

// evalReflectedArithmetic calls right.__r<op>__(left) when the right operand
// defines it, nil otherwise.
func evalReflectedArithmetic(ctx context.Context, operator ast.Op, left object.Object, right *object.Instance, env *object.Environment) object.Object {
	name, ok := reflectedArithmeticDunder[operator]
	if !ok {
		return nil
	}
	method, has := right.Class.Methods[name]
	if !has {
		return nil
	}
	if r := applyFunctionWithContext(ctx, method, []object.Object{right, left}, object.Kwargs{}, env); r != notImplementedValue {
		return r
	}
	return nil
}

// mirroredComparisonDunder maps a comparison operator to the dunder that
// expresses the same comparison when its operands are swapped (a < b is
// b.__gt__(a), a <= b is b.__ge__(a), and so on).
var mirroredComparisonDunder = map[ast.Op]string{
	ast.OpLt:  "__gt__",
	ast.OpGt:  "__lt__",
	ast.OpLte: "__ge__",
	ast.OpGte: "__le__",
	ast.OpEq:  "__eq__",
	ast.OpNeq: "__ne__",
}

// evalReflectedInstanceComparison tries the mirrored comparison dunder on the
// right operand when it is an instance and the left operand did not handle the
// operator. Returns nil when not applicable (non-comparison operator, or the
// right operand defines no mirrored dunder).
func evalReflectedInstanceComparison(ctx context.Context, operator ast.Op, left, right object.Object, env *object.Environment) object.Object {
	rInst, ok := right.(*object.Instance)
	if !ok {
		return nil
	}
	methodName, ok := mirroredComparisonDunder[operator]
	if !ok {
		return nil
	}
	method, has := rInst.Class.Methods[methodName]
	if !has {
		if operator == ast.OpNeq {
			if eq, hasEq := rInst.Class.Methods["__eq__"]; hasEq {
				return negateEquality(ctx, eq, []object.Object{right, left}, env)
			}
		}
		return nil
	}
	if r := applyFunctionWithContext(ctx, method, []object.Object{right, left}, object.Kwargs{}, env); r != notImplementedValue {
		return r
	}
	return nil
}

// negateEquality implements != for a class that defines __eq__ but not
// __ne__: as in Python 3, the result is the inverse of __eq__.
func negateEquality(ctx context.Context, eq object.Object, args []object.Object, env *object.Environment) object.Object {
	result := applyFunctionWithContext(ctx, eq, args, object.Kwargs{}, env)
	if propagates(result) {
		return result
	}
	if result == notImplementedValue {
		return nil
	}
	truthy, errObj := evalTruthyFn(ctx, result, env)
	if errObj != nil {
		return errObj
	}
	return nativeBoolToBooleanObject(!truthy)
}

// evalInstanceInfixExpression handles operators on instances by calling dunder methods
// Returns nil if no dunder method is found (falls through to default handling)
func evalInstanceInfixExpression(ctx context.Context, operator ast.Op, left *object.Instance, right object.Object, env *object.Environment) object.Object {
	methodName, ok := operatorToDunderMethod[operator]
	if !ok {
		return nil // No dunder method for this operator
	}

	// Look up the dunder method in the instance's class
	method, ok := left.Class.Methods[methodName]
	if !ok {
		if operator == ast.OpNeq {
			if eq, hasEq := left.Class.Methods["__eq__"]; hasEq {
				return negateEquality(ctx, eq, []object.Object{left, right}, env)
			}
		}
		return nil // No dunder method defined
	}

	// Call the dunder method with self and the right operand
	args := []object.Object{left, right}
	if r := applyFunctionWithContext(ctx, method, args, object.Kwargs{}, env); r != notImplementedValue {
		return r
	}
	return nil
}

func evalIdentifier(node *ast.Identifier, env *object.Environment) object.Object {
	// Fast path: use cached slot index to skip the slotIndex map lookup.
	// SlotCache encoding: 0=uncached, -1=not a local slot, >0=slot index+1.
	if cached := node.SlotCache.Load(); cached > 0 {
		if val, ok := env.GetCachedSlot(int(cached-1), node.Value()); ok {
			return val
		}
		// Cache miss (wrong scope or stale index), fall through to full lookup.
		node.SlotCache.Store(0)
	}

	if val, ok := env.Get(node.Value()); ok {
		// Cache the slot index if this variable is in the local scope's slots.
		if idx, ok := env.GetSlotIndex(node.Value()); ok {
			if slotVal, slotOK := env.GetSlotByIndex(idx); slotOK && slotVal == val {
				node.SlotCache.Store(int32(idx + 1))
			}
		} else if node.SlotCache.Load() == 0 {
			node.SlotCache.Store(-1) // not a local slot
		}
		return val
	}
	if builtin, ok := builtins[node.Value()]; ok {
		return builtin
	}
	if name := node.Value(); name == ast.EllipsisName || name == "Ellipsis" {
		return ellipsisValue
	}
	if node.Value() == "NotImplemented" {
		return notImplementedValue
	}
	// A function's local slot that holds no value yet: read before
	// assignment, Python's UnboundLocalError (a NameError).
	if _, local := env.GetSlotIndex(node.Value()); local && env != env.Root() {
		err := errors.NewError("cannot access local variable '%s' where it is not associated with a value", node.Value())
		err.ExceptionType = "UnboundLocalError"
		return err
	}
	return errors.NewIdentifierError(node.Value())
}

// unpackArgsFromIterable unpacks an iterable object into a slice of arguments
func unpackArgsFromIterable(ctx context.Context, argsVal object.Object, env *object.Environment) ([]object.Object, object.Object) {
	var unpacked []object.Object
	switch val := argsVal.(type) {
	case *object.Instance:
		elems, ok, rerr := iterableToSliceChecked(ctx, val, env)
		if rerr != nil {
			return nil, rerr
		}
		if !ok {
			return nil, errors.NewTypeErrorTagged("argument after * must be iterable, not %s", argsVal.Type())
		}
		unpacked = elems
	case *object.List:
		unpacked = val.Elements
	case *object.Tuple:
		unpacked = val.Elements
	case *object.String:
		if errObj := checkElementCount(len(val.StringValue())); errObj != nil {
			return nil, errObj
		}
		for _, r := range val.StringValue() {
			unpacked = append(unpacked, object.NewRuneString(r))
		}
	case *object.Iterator:
		if val.Infinite() {
			return nil, errors.NewInfiniteIteratorError()
		}
		// Drain with the same size check and cancellation as list(iterator),
		// so f(*range(n)) with a huge n stops cleanly.
		val = val.Iter()
		cc := newContextChecker(ctx)
		for {
			if err := cc.check(); err != nil {
				return nil, err
			}
			elem, hasNext := val.Next()
			if !hasNext {
				break
			}
			if propagates(elem) {
				return nil, elem // a raise while pulling the iterator
			}
			if errObj := appendElement(&unpacked, elem); errObj != nil {
				return nil, errObj
			}
		}
	case *object.Dict:
		iter := val.CreateIterator()
		for {
			elem, hasNext := iter.Next()
			if !hasNext {
				break
			}
			unpacked = append(unpacked, elem)
		}
	case *object.DictKeys:
		iter := val.CreateIterator()
		for {
			elem, hasNext := iter.Next()
			if !hasNext {
				break
			}
			unpacked = append(unpacked, elem)
		}
	case *object.DictValues:
		iter := val.CreateIterator()
		for {
			elem, hasNext := iter.Next()
			if !hasNext {
				break
			}
			unpacked = append(unpacked, elem)
		}
	case *object.DictItems:
		iter := val.CreateIterator()
		for {
			elem, hasNext := iter.Next()
			if !hasNext {
				break
			}
			unpacked = append(unpacked, elem)
		}
	case *object.Set:
		iter := val.CreateIterator()
		for {
			elem, hasNext := iter.Next()
			if !hasNext {
				break
			}
			unpacked = append(unpacked, elem)
		}
	default:
		return nil, errors.NewTypeErrorTagged("argument after * must be iterable, not %s", argsVal.Type())
	}
	return unpacked, nil
}

// resolveCallee resolves an identifier callee using the call node's location
// cache to skip the environment-chain map lookups on repeat calls. The cache
// stores a location (hops + slot index), not a value, so callee reassignment is
// reflected automatically; GetAtLocation revalidates the slot name to guard
// against stale layouts from AST shared across instances via the parse cache.
func resolveCallee(node *ast.CallExpression, name string, env *object.Environment) (object.Object, bool) {
	if c := node.CalleeCache(); c > 0 {
		hops, slotIdx := ast.DecodeCalleeLocation(c)
		if val, ok := env.GetAtLocation(hops, slotIdx, name); ok {
			return val, true
		}
		// Stale layout - fall through to re-resolve and re-cache.
	} else if c < 0 {
		// Known-uncacheable callee (lives in a store map / resolved via builtins).
		return env.Get(name)
	}
	val, hops, slotIdx, ok := env.GetWithLocation(name)
	if !ok {
		return nil, false
	}
	if slotIdx >= 0 {
		node.SetCalleeCache(ast.EncodeCalleeLocation(hops, slotIdx))
	} else {
		node.SetCalleeCache(-1)
	}
	return val, true
}

// assignIndexValue stores value at obj[index] (or obj.attr for dot access)
// given operands that have already been evaluated. assignToExpression and
// augmented assignment share it so each evaluates the operands exactly once.
func assignIndexValue(ctx context.Context, isDotAccess bool, obj, index, value object.Object) error {
	switch o := obj.(type) {
	case *object.List:
		if idx, ok := index.(*object.Integer); ok {
			i := idx.IntValue()
			length := int64(len(o.Elements))
			// Handle negative indices
			if i < 0 {
				i += length
			}
			if i < 0 || i >= length {
				return raisedAssignmentError(object.ExceptionTypeIndexError, "list assignment index out of range")
			}
			o.Elements[i] = value
			return nil
		}
		if b, ok := index.(*object.Boolean); ok {
			return assignIndexValue(ctx, isDotAccess, obj, object.NewInteger(boolToInt64(b.BoolValue())), value)
		}
		if isDotAccess {
			return builtinAttributeAssignError(obj, index)
		}
		return raisedAssignmentError(object.ExceptionTypeTypeError,
			fmt.Sprintf("list indices must be integers or slices, not %s", getTypeName(index)))
	case *object.Dict:
		key, rerr := evalHashKeyChecked(ctx, index)
		if rerr != nil {
			return hashKeyAssignError(rerr)
		}
		if errObj := checkDictGrowth(o, key); errObj != nil {
			return raisedAssignmentError(object.ExceptionTypeMemoryError, errObj.(*object.Error).Message)
		}
		o.Store(key, index, value)
		return nil
	case *object.Instance:
		// For explicit bracket access (not dot), call __setitem__ if defined
		if !isDotAccess {
			if setitem, ok := o.Class.Methods["__setitem__"]; ok {
				result := applyFunctionWithContext(ctx, setitem, []object.Object{obj, index, value}, object.Kwargs{}, nil)
				if object.IsError(result) {
					return &objectError{err: result.(*object.Error)}
				}
				if isRaised(result) {
					return &assignmentExceptionError{ex: result.(*object.Exception)}
				}
				return nil
			}
		}
		if key, ok := index.(*object.String); ok {
			if key.StringValue() == "__dict__" {
				return raisedAssignmentError(object.ExceptionTypeAttributeError,
					"assigning to __dict__ is not supported; update it in place (obj.__dict__.update(...)) or use setattr()")
			}
			// A class's __setattr__ takes over every attribute assignment;
			// it stores values with object.__setattr__ or super().
			if o.Class.HasSetattr() {
				setattr := o.Class.Methods["__setattr__"]
				result := applyFunctionWithContext(ctx, setattr, []object.Object{o, key, value}, object.Kwargs{}, nil)
				if object.IsError(result) {
					return &objectError{err: result.(*object.Error)}
				}
				if isRaised(result) {
					return &assignmentExceptionError{ex: result.(*object.Exception)}
				}
				return nil
			}
			// Frozen dataclasses refuse field writes after construction
			// (Python's FrozenInstanceError, an AttributeError subclass).
			if marker, frozen := o.Class.Methods["__frozen__"]; frozen {
				if kind, ok := marker.(*object.String); ok {
					// A named tuple is a tuple, and a date or a Decimal an
					// immutable value: their attributes cannot be set.
					name := key.StringValue()
					if kind.StringValue() == "namedtuple" {
						return raisedAssignmentError(object.ExceptionTypeAttributeError, "can't set attribute")
					}
					if _, exists := o.GetField(name); exists || findPropertyInClass(name, o.Class) != nil {
						return raisedAssignmentError(object.ExceptionTypeAttributeError,
							fmt.Sprintf("attribute '%s' of '%s' objects is not writable", name, object.PythonTypeName(o)))
					}
					return raisedAssignmentError(object.ExceptionTypeAttributeError,
						fmt.Sprintf("'%s' object has no attribute '%s'", object.PythonTypeName(o), name))
				}
				return raisedAssignmentError("FrozenInstanceError",
					fmt.Sprintf("cannot assign to field '%s'", key.StringValue()))
			}
			// Check class hierarchy for a property descriptor before writing to Fields
			if p := findPropertyInClass(key.StringValue(), o.Class); p != nil {
				if p.Setter == nil {
					return raisedAssignmentError(object.ExceptionTypeAttributeError,
						fmt.Sprintf("property '%s' of '%s' object has no setter", key.StringValue(), o.Class.Name))
				}
				result := applyFunctionWithContext(ctx, p.Setter, []object.Object{o, value}, object.Kwargs{}, nil)
				if object.IsError(result) {
					return &objectError{err: result.(*object.Error)}
				}
				if isRaised(result) {
					return &assignmentExceptionError{ex: result.(*object.Exception)}
				}
				return nil
			}
			if o.Class.Slots != nil {
				if _, ok := o.Class.Slots[key.StringValue()]; !ok {
					return raisedAssignmentError(object.ExceptionTypeAttributeError,
						fmt.Sprintf("'%s' object has no attribute '%s' and no __dict__ for setting new attributes", o.Class.Name, key.StringValue()))
				}
			}
			o.SetField(key.StringValue(), value)
			o.InvalidateBoundMethod(key.StringValue())
			return nil
		}
		return raisedAssignmentError(object.ExceptionTypeTypeError, "attribute name must be string")
	case *object.Class:
		if key, ok := index.(*object.String); ok {
			if !o.Mutable {
				return immutableTypeError(key.StringValue(), o.Name)
			}
			o.Methods[key.StringValue()] = value
			o.InvalidateLookupCache()
			return nil
		}
		return raisedAssignmentError(object.ExceptionTypeTypeError, "attribute name must be string")
	case *object.FloatArray:
		idx, ok := index.(*object.Integer)
		if !ok {
			return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array index must be integer")
		}
		i := idx.IntValue()
		if o.Is2D() {
			rows := int64(o.Rows())
			if i < 0 {
				i += rows
			}
			if i < 0 || i >= rows {
				return raisedAssignmentError(object.ExceptionTypeIndexError, "float_array assignment index out of range")
			}
			switch v := value.(type) {
			case *object.List:
				cols := o.Cols()
				if len(v.Elements) != cols {
					return raisedAssignmentError(object.ExceptionTypeValueError, fmt.Sprintf("row length mismatch: expected %d, got %d", cols, len(v.Elements)))
				}
				off := int(i) * cols
				for j, el := range v.Elements {
					f, err := el.AsFloat()
					if err != nil {
						return raisedAssignmentError(object.ExceptionTypeTypeError, "row element must be a number")
					}
					o.Data[off+j] = f
				}
			case *object.FloatArray:
				cols := o.Cols()
				if v.Is2D() {
					return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array row assignment requires a 1D FloatArray")
				}
				if len(v.Data) != cols {
					return raisedAssignmentError(object.ExceptionTypeValueError, fmt.Sprintf("row length mismatch: expected %d, got %d", cols, len(v.Data)))
				}
				off := int(i) * cols
				copy(o.Data[off:off+cols], v.Data)
			default:
				return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array row assignment requires a list or FloatArray")
			}
			return nil
		}
		length := int64(len(o.Data))
		if i < 0 {
			i += length
		}
		if i < 0 || i >= length {
			return raisedAssignmentError(object.ExceptionTypeIndexError, "float_array assignment index out of range")
		}
		f, err := value.AsFloat()
		if err != nil {
			return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array element must be a number")
		}
		o.Data[i] = f
		return nil
	}
	// obj.name = v on a value without settable attributes (an int, a str,
	// None, a list) is an AttributeError, as in Python.
	if isDotAccess {
		return builtinAttributeAssignError(obj, index)
	}
	// Immutable or non-subscriptable targets (tuple, str, bytes, ...) raise a
	// catchable TypeError, as in Python.
	return raisedAssignmentError(object.ExceptionTypeTypeError,
		fmt.Sprintf("'%s' object does not support item assignment", getTypeName(obj)))
}

// builtinAttributeAssignError is the error for obj.name = v on a value whose
// attributes cannot be set: a TypeError for a builtin type (int.x = 1), an
// AttributeError for a value (an int, a str, None, a list), as in Python.
func builtinAttributeAssignError(obj, index object.Object) error {
	name := index.Inspect()
	if k, ok := index.(*object.String); ok {
		name = k.StringValue()
	}
	if b, ok := obj.(*object.Builtin); ok && isClassLike(b) {
		typeName, _ := typeBuiltins[b]
		if typeName == "" {
			typeName, _ = exceptionClassName(b)
		}
		if n, ok := b.Attributes["__name__"].(*object.String); ok && typeName == "" {
			typeName = n.StringValue()
		}
		return immutableTypeError(name, typeName)
	}
	if hasBuiltinMethod(obj.Type(), name) {
		return raisedAssignmentError(object.ExceptionTypeAttributeError,
			fmt.Sprintf("'%s' object attribute '%s' is read-only", getTypeName(obj), name))
	}
	return raisedAssignmentError(object.ExceptionTypeAttributeError,
		fmt.Sprintf("'%s' object has no attribute '%s'", getTypeName(obj), name))
}

// immutableTypeError is the TypeError for setting or deleting an attribute
// of a type scripts cannot change (int.x = 1, or a class built in Go), as
// in Python.
func immutableTypeError(name, typeName string) error {
	return raisedAssignmentError(object.ExceptionTypeTypeError,
		fmt.Sprintf("cannot set '%s' attribute of immutable type '%s'", name, typeName))
}

// tryEvalFastBuiltinCall handles fast-path builtin calls (len, type, str, etc.).
// Returns (result, envFn, ok):
//   - ok=true:   result is the builtin's return value, envFn is nil.
//   - ok=false, envFn!=nil: name was found in the environment (not a builtin),
//     envFn holds the resolved value so the caller can skip a redundant lookup.
//   - ok=false, envFn==nil: not applicable, caller should use normal resolution.

func createInstance(ctx context.Context, class *object.Class, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	return createInstanceKw(ctx, class, args, keywords, kwArgs{}, env)
}

// createInstanceKw is createInstance with keywords given as a map, as kwArgs
// slices, or neither (never both).
func createInstanceKw(ctx context.Context, class *object.Class, args []object.Object, keywords object.Kwargs, kw kwArgs, env *object.Environment) object.Object {
	// Enum classes construct by value lookup, not instantiation.
	if class.IsEnum {
		if len(args) != 1 {
			return &object.Exception{
				Message:       fmt.Sprintf("%s() takes 1 argument (%d given)", class.Name, len(args)),
				ExceptionType: object.ExceptionTypeTypeError,
				Raised:        true,
			}
		}
		r := enumValueLookup(class, args[0])
		if exc, miss := r.(*object.Exception); miss && exc.ExceptionType == object.ExceptionTypeValueError {
			if _, has := class.LookupMember("_missing_"); has {
				return enumMissing(ctx, class, args[0], r, env)
			}
		}
		return r
	}
	if class.AbstractMethods != nil {
		return abstractInstantiationError(class)
	}
	instance := object.NewInstance(class)
	initBuiltinBase(instance)

	// Call __init__ if it exists, walking the base class chain
	var initMethod object.Object
	for c := class; c != nil; c = c.BaseClass {
		if m, ok := c.Methods["__init__"]; ok {
			initMethod = m
			break
		}
	}
	if initMethod == nil && (len(args) > 0 || keywords.Len() > 0 || len(kw.names) > 0) {
		// Enum("Color", "RED GREEN"): the functional API makes an enum.
		if !class.IsEnum && isEnumBaseName(class.Name) && class.Methods["__members__"] == nil {
			if len(kw.names) > 0 {
				keywords = object.NewKwargsFrom(kw.names, kw.values)
			}
			return enumFunctional(ctx, class, args, keywords)
		}
		// As in Python: a class with no __init__ anywhere in its bases takes
		// no arguments.
		return &object.Exception{
			Message:       fmt.Sprintf("%s() takes no arguments", class.Name),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	}
	if initMethod != nil {
		// An exception's args are the positional arguments it was constructed
		// with, whether or not its own __init__ passes them on (Python sets
		// them before __init__ runs).
		if class.ExceptionBase != "" {
			if _, userInit := initMethod.(*object.Function); userInit {
				instance.SetField("args", &object.Tuple{Elements: append([]object.Object{}, args...)})
			}
		}
		// Bind 'self' to the instance
		n := len(args) + 1
		var newArgs []object.Object
		if n <= 8 {
			var buf [8]object.Object
			buf[0] = instance
			copy(buf[1:], args)
			newArgs = buf[:n]
		} else {
			newArgs = make([]object.Object, n)
			newArgs[0] = instance
			copy(newArgs[1:], args)
		}
		var result object.Object
		if init, ok := initMethod.(*object.Function); ok {
			result = applyUserFunctionKw(ctx, init, newArgs, keywords, kw, env)
		} else {
			result = applyFunctionWithContext(ctx, initMethod, newArgs, kw.merge(keywords), env)
		}
		// A raised exception (including an uncatchable security violation such as
		// PermissionError) from __init__ must propagate out of instantiation, not
		// be swallowed so the object constructs cleanly.
		if propagates(result) {
			return result
		}
		// Python rejects an __init__ that returns a non-None value.
		if _, isNull := result.(*object.Null); !isNull && result != nil {
			return &object.Exception{
				Message:       fmt.Sprintf("__init__() should return None, not '%s'", getTypeName(result)),
				ExceptionType: object.ExceptionTypeTypeError,
				Raised:        true,
			}
		}
	}

	// Install GC finalizer for __del__ if the class defines one
	if del, ok := class.LookupMember("__del__"); ok {
		delMethod := del
		// A script destructor owns its lexical environment/GIL domain. Builtin
		// destructors use the construction domain. Retain only that domain in an
		// independent call environment: retaining the full construction store can
		// keep an otherwise unreachable instance alive through its last binding.
		gilOwnerEnv := env
		switch destructor := delMethod.(type) {
		case *object.Function:
			gilOwnerEnv = destructor.Env
		case *object.LambdaFunction:
			gilOwnerEnv = destructor.Env
		}
		finalizerEnv := object.NewEnvironmentWithGILDomain(gilOwnerEnv)
		runtime.SetFinalizer(instance, func(inst *object.Instance) {
			// A finalizer runs on the runtime's own goroutine with no
			// caller to recover for it: a panic here is fatal to the host
			// process, so give the destructor its own boundary and a
			// bounded context. It still has no caller cancellation to
			// inherit and runs at the GC's whim, not the script's.
			defer func() { _ = recover() }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = WithEvaluator(ctx)
			ctx = ContextWithCallDepth(ctx, DefaultMaxCallDepth)
			ApplyFunctionGIL(ctx, delMethod, []object.Object{inst}, nil, finalizerEnv)
		})
	}

	return instance
}

// applyUserFunctionDirect is a fast path for calling a 1-parameter function with
// a single argument, bypassing slice allocation and the generic params path.
func applyUserFunctionDirect(ctx context.Context, fn *object.Function, arg object.Object) object.Object {
	if fn.GeneratorPlan != nil {
		plan, _ := fn.GeneratorPlan.(*genPlan)
		return newGenerator(ctx, fn, []object.Object{arg}, object.Kwargs{}, fn.Env, plan)
	}
	if cd := GetCallDepthFromContext(ctx); cd != nil {
		if !cd.enterCall() {
			if errObj := cd.enterCallSlow(ctx); errObj != nil {
				return errObj
			}
		}
		defer cd.Exit()
	}

	var extendedEnv *object.Environment
	if fn.ReuseCallEnv {
		extendedEnv = object.AcquireCallEnvironment(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	} else {
		extendedEnv = object.NewEnclosedEnvironmentWithSlots(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	}
	defer object.ReleaseCallEnvironment(extendedEnv)

	// Set the single argument directly into its slot
	if len(fn.ParamSlotIndexes) == 1 {
		extendedEnv.SetSlotByIndex(fn.ParamSlotIndexes[0], arg)
	} else {
		extendedEnv.Set(fn.Parameters[0].Value(), arg)
	}

	evaluated := functionBody(fn)(ctx, extendedEnv)
	if err, ok := evaluated.(*object.Error); ok {
		if err.Function == "" {
			err.Function = fn.Name
		}
	}
	return unwrapReturnValue(evaluated)
}

// applyUserFunction2 is a fast path for 2-parameter calls, avoiding slice allocation.
func applyUserFunction2(ctx context.Context, fn *object.Function, a0, a1 object.Object) object.Object {
	if fn.GeneratorPlan != nil {
		plan, _ := fn.GeneratorPlan.(*genPlan)
		return newGenerator(ctx, fn, []object.Object{a0, a1}, object.Kwargs{}, fn.Env, plan)
	}
	if cd := GetCallDepthFromContext(ctx); cd != nil {
		if !cd.enterCall() {
			if errObj := cd.enterCallSlow(ctx); errObj != nil {
				return errObj
			}
		}
		defer cd.Exit()
	}

	var extendedEnv *object.Environment
	if fn.ReuseCallEnv {
		extendedEnv = object.AcquireCallEnvironment(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	} else {
		extendedEnv = object.NewEnclosedEnvironmentWithSlots(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	}
	defer object.ReleaseCallEnvironment(extendedEnv)

	// Set arguments directly into slots
	if len(fn.ParamSlotIndexes) == 2 {
		extendedEnv.SetSlotByIndex(fn.ParamSlotIndexes[0], a0)
		extendedEnv.SetSlotByIndex(fn.ParamSlotIndexes[1], a1)
	} else {
		extendedEnv.Set(fn.Parameters[0].Value(), a0)
		extendedEnv.Set(fn.Parameters[1].Value(), a1)
	}

	evaluated := functionBody(fn)(ctx, extendedEnv)
	if err, ok := evaluated.(*object.Error); ok {
		if err.Function == "" {
			err.Function = fn.Name
		}
	}
	return unwrapReturnValue(evaluated)
}

// applyUserFunctionN is a fast path for N-parameter calls (N <= 3), using stack-allocated args.
func applyUserFunctionN(ctx context.Context, fn *object.Function, args ...object.Object) object.Object {
	if fn.GeneratorPlan != nil {
		plan, _ := fn.GeneratorPlan.(*genPlan)
		return newGenerator(ctx, fn, args, object.Kwargs{}, fn.Env, plan)
	}
	if cd := GetCallDepthFromContext(ctx); cd != nil {
		if !cd.enterCall() {
			if errObj := cd.enterCallSlow(ctx); errObj != nil {
				return errObj
			}
		}
		defer cd.Exit()
	}

	var extendedEnv *object.Environment
	if fn.ReuseCallEnv {
		extendedEnv = object.AcquireCallEnvironment(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	} else {
		extendedEnv = object.NewEnclosedEnvironmentWithSlots(fn.Env, fn.LocalSlots, fn.LocalSlotNames)
	}
	defer object.ReleaseCallEnvironment(extendedEnv)

	// Set arguments directly into slots
	if len(fn.ParamSlotIndexes) == len(args) {
		for i, slotIdx := range fn.ParamSlotIndexes {
			extendedEnv.SetSlotByIndex(slotIdx, args[i])
		}
	} else {
		for i := range args {
			extendedEnv.Set(fn.Parameters[i].Value(), args[i])
		}
	}

	evaluated := functionBody(fn)(ctx, extendedEnv)
	if err, ok := evaluated.(*object.Error); ok {
		if err.Function == "" {
			err.Function = fn.Name
		}
	}
	return unwrapReturnValue(evaluated)
}

// functionBody returns the compiled body of fn, compiling it on the first
// call and caching the closure on the body's AST node, so closures exist only
// for functions that actually run. Function objects the compiler created also
// memoise the closure in CompiledBody, keeping the per-call cost to a field
// read; objects assembled elsewhere may be shared between independent
// interpreter trees, so they are read from the node cache and never written.
func functionBody(fn *object.Function) object.EvalFn {
	if fn.CompiledBody != nil {
		return fn.CompiledBody
	}
	body := cachedNode(&fn.Body.Compiled, fn.Body)
	if fn.CompilerOwned {
		fn.CompiledBody = body
	}
	return body
}

func applyUserFunction(ctx context.Context, fn *object.Function, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	return applyUserFunctionKw(ctx, fn, args, keywords, kwArgs{}, env)
}

// kwArgs carries a call's keyword arguments as parallel slices, for a call
// site that knows its keyword names at compile time and can hand them to the
// parameter binder without building a map. The slices are only read during
// binding and are not retained.
type kwArgs struct {
	names  []string
	values []object.Object
}

// applyUserFunctionKw is applyUserFunction with keywords given as a map, as
// kwArgs slices, or neither (never both).
func applyUserFunctionKw(ctx context.Context, fn *object.Function, args []object.Object, keywords object.Kwargs, kw kwArgs, env *object.Environment) object.Object {
	// Generator functions construct a generator instead of running.
	if fn.GeneratorPlan != nil {
		plan, _ := fn.GeneratorPlan.(*genPlan)
		if plan == nil {
			return errors.NewError("generator function '%s' has no compiled plan", fn.Name)
		}
		return newGenerator(ctx, fn, args, kw.merge(keywords), env, plan)
	}
	// Check call depth to prevent stack overflow
	if cd := GetCallDepthFromContext(ctx); cd != nil {
		if !cd.enterCall() {
			if errObj := cd.enterCallSlow(ctx); errObj != nil {
				return errObj
			}
		}
		defer cd.Exit()
	}

	extendedEnv, err := extendFunctionEnv(ctx, fn, args, keywords, kw)
	if err != nil {
		return err
	}
	defer object.ReleaseCallEnvironment(extendedEnv)

	evaluated := fixErrorPos(ctx, functionBody(fn)(ctx, extendedEnv), fn.Body.Line())
	if err, ok := evaluated.(*object.Error); ok {
		if err.Function == "" {
			err.Function = fn.Name
		}
	}
	return unwrapReturnValue(evaluated)
}

// merge returns the keywords as an owned Kwargs: the given one when there are
// no slice keywords, otherwise a copy of the slices (which are borrowed).
func (kw kwArgs) merge(keywords object.Kwargs) object.Kwargs {
	if len(kw.names) == 0 {
		return keywords
	}
	return object.NewKwargsFrom(kw.names, kw.values)
}

// applyFunction calls a function object with arguments and keyword arguments.
//
// It is unexported because it does NOT acquire the interpreter lock: it is the
// internal dispatch used while the lock is already held (dunder-method dispatch,
// recursion, etc.). The locking boundaries are EvalWithContext, ApplyFunctionGIL,
// and the evaliface adapter (CallFunction/CallObjectFunction/CallMethod). Go
// callers outside the evaluator package must use ApplyFunctionGIL.
//
// ApplyFunctionGIL acquires the environment's interpreter lock (reentrant via
// goroutine-id ownership, so nested calls from the same goroutine don't
// deadlock) and then dispatches via applyFunction. Host code that calls script
// functions — especially concurrently against a shared environment — must use
// this rather than the unexported applyFunction, which assumes the lock is held.
func ApplyFunctionGIL(ctx context.Context, fn object.Object, args []object.Object, keywords map[string]object.Object, env *object.Environment) object.Object {
	if env != nil {
		acquired, entered := env.EnterGILWithContext(ctx)
		if !entered {
			if err := checkContext(ctx); err != nil {
				return err
			}
			return errors.NewCancelledError()
		}
		if acquired {
			defer env.ExitGIL()
		}
	}
	return applyFunction(ctx, fn, args, object.NewKwargs(keywords), env)
}

func applyFunction(ctx context.Context, fn object.Object, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	switch fn := fn.(type) {
	case *object.Function:
		return applyUserFunction(ctx, fn, args, keywords, env)
	case *object.LambdaFunction:
		return applyLambdaFunctionWithContext(ctx, fn, args, keywords, env)
	case *object.Builtin:
		ctxWithEnv := SetEnvInContext(ctx, env)
		return checkResult(fn.Fn(ctxWithEnv, keywords, args...))
	case *object.Class:
		return createInstance(ctx, fn, args, keywords, env)
	case *object.Instance:
		// Callable instances: obj(...) dispatches __call__ (Python
		// functors, strategies, partial application).
		if call, ok := fn.Class.Methods["__call__"]; ok {
			return applyFunctionWithContext(ctx, call, append([]object.Object{fn}, args...), keywords, env)
		}
		return &object.Exception{
			Message:       fmt.Sprintf("'%s' object is not callable", fn.Class.Name),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	case *object.ClientWrapper:
		if callable, ok := fn.Client.(object.ScriptCallable); ok {
			return callable.ScriptCall(ctx, args, keywords.Map())
		}
		return errors.NewTypeErrorTagged("cannot call %s: not callable", fn.Inspect())
	default:
		return notCallableError(fn)
	}
}

func applyFunctionWithContext(ctx context.Context, fn object.Object, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	// Handle BoundMethod - prepend self to args
	if bm, ok := fn.(*object.BoundMethod); ok {
		if len(args) == 0 {
			return applyFunction(ctx, bm.Method, bm.SelfArgs(), keywords, env)
		}
		n := len(args) + 1
		var newArgs []object.Object
		if n <= 8 {
			var buf [8]object.Object
			buf[0] = bm.Instance
			copy(buf[1:], args)
			newArgs = buf[:n]
		} else {
			newArgs = make([]object.Object, n)
			newArgs[0] = bm.Instance
			copy(newArgs[1:], args)
		}
		return applyFunction(ctx, bm.Method, newArgs, keywords, env)
	}
	return applyFunction(ctx, fn, args, keywords, env)
}

func applyLambdaFunctionWithContext(ctx context.Context, fn *object.LambdaFunction, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	return applyLambdaFunctionKw(ctx, fn, args, keywords, kwArgs{})
}

// applyLambdaFunctionKw is applyLambdaFunctionWithContext with keywords given
// as a map, as kwArgs slices, or neither (never both).
func applyLambdaFunctionKw(ctx context.Context, fn *object.LambdaFunction, args []object.Object, keywords object.Kwargs, kw kwArgs) object.Object {
	// Check call depth to prevent stack overflow
	if cd := GetCallDepthFromContext(ctx); cd != nil {
		if !cd.enterCall() {
			if errObj := cd.enterCallSlow(ctx); errObj != nil {
				return errObj
			}
		}
		defer cd.Exit()
	}

	extendedEnv, err := extendLambdaEnv(ctx, fn, args, keywords, kw)
	if err != nil {
		return err
	}
	defer object.ReleaseCallEnvironment(extendedEnv)

	body := fn.CompiledBody
	if body == nil {
		// Only lambdas assembled outside the compiler lack a body closure. The
		// expression node has no cache slot, so compile it for this call
		// rather than write to a function object that may be shared.
		body = compileExpr(fn.Body)
	}
	return fixErrorPos(ctx, body(ctx, extendedEnv), fn.Body.Line()) // No unwrapping needed for lambda expressions
}

// setParam binds the parameter at index idx in a new call environment,
// through its slot when the function has one for it.
func (fp *funcParams) setParam(env *object.Environment, idx int, val object.Object) {
	if idx < len(fp.paramSlotIndexes) && env.SetSlotByIndex(fp.paramSlotIndexes[idx], val) {
		return
	}
	env.Set(fp.parameters[idx].Value(), val)
}

// evalDefault evaluates a parameter default in the defining scope, through the
// closure compiled at definition time when the function carries one.
// Functions assembled without compiled defaults (none in the evaluator today)
// compile the expression on the spot.
func (fp *funcParams) evalDefault(ctx context.Context, name string, defaultExpr ast.Expression) object.Object {
	if fn, ok := fp.compiledDefaults[name]; ok {
		return fn(ctx, fp.parentEnv)
	}
	return compileExpr(defaultExpr)(ctx, fp.parentEnv)
}

// defaultFor returns the value the parameter at index idx binds when its
// argument is omitted, or ok=false when it has no default. Compiler-created
// functions carry values resolved once at definition time (Python semantics),
// index-aligned with parameters; anything else falls back to evaluating the
// expression in the defining scope now.
func (fp *funcParams) defaultFor(ctx context.Context, idx int, name string) (object.Object, bool) {
	if fp.resolvedDefaults != nil && fp.resolvedDefaults[idx] != nil {
		return fp.resolvedDefaults[idx], true
	}
	if expr, ok := fp.defaultValues[name]; ok {
		return fp.evalDefault(ctx, name, expr), true
	}
	return nil, false
}

// funcParams abstracts the common parts of Function and LambdaFunction for parameter handling
type funcParams struct {
	parameters       []*ast.Identifier
	defaultValues    map[string]ast.Expression
	compiledDefaults map[string]object.EvalFn
	resolvedDefaults []object.Object
	variadic         *ast.Identifier
	kwargs           *ast.Identifier
	keywordOnlyStart int
	// positionalOnly is the number of leading parameters that cannot be
	// passed by keyword (before a '/' marker); 0 means no marker.
	positionalOnly   int
	parentEnv        *object.Environment
	localSlots       map[string]int
	localSlotNames   []string
	paramSlotIndexes []int
	reuseCallEnv     bool
}

// extendEnvWithParams handles the common logic for extending environments with function arguments
func extendEnvWithParams(ctx context.Context, fp funcParams, args []object.Object, keywords object.Kwargs, kw kwArgs) (*object.Environment, object.Object) {
	var env *object.Environment
	if fp.reuseCallEnv {
		env = object.AcquireCallEnvironment(fp.parentEnv, fp.localSlots, fp.localSlotNames)
	} else {
		env = object.NewEnclosedEnvironmentWithSlots(fp.parentEnv, fp.localSlots, fp.localSlotNames)
	}

	numParams := len(fp.parameters)
	numArgs := len(args)
	numKeywords := keywords.Len() + len(kw.names)
	positionalLimit := numParams
	if fp.keywordOnlyStart > 0 && fp.keywordOnlyStart-1 < positionalLimit {
		positionalLimit = fp.keywordOnlyStart - 1
	}

	// Fast path for the common case: exact positional arguments with no defaults,
	// variadics, kwargs, or keyword arguments.
	if numKeywords == 0 && fp.keywordOnlyStart == 0 && fp.variadic == nil && fp.kwargs == nil && len(fp.defaultValues) == 0 && numArgs == numParams {
		if len(fp.paramSlotIndexes) == numParams {
			for paramIdx, slotIdx := range fp.paramSlotIndexes {
				if !env.SetSlotByIndex(slotIdx, args[paramIdx]) {
					env.Set(fp.parameters[paramIdx].Value(), args[paramIdx])
				}
			}
		} else {
			for paramIdx := 0; paramIdx < numParams; paramIdx++ {
				env.Set(fp.parameters[paramIdx].Value(), args[paramIdx])
			}
		}
		return env, nil
	}

	// Set provided positional arguments
	for paramIdx := 0; paramIdx < positionalLimit && paramIdx < numArgs; paramIdx++ {
		fp.setParam(env, paramIdx, args[paramIdx])
	}

	// Check for extra positional arguments
	if numArgs > positionalLimit {
		if fp.variadic != nil {
			// Collect extra arguments into a tuple, as Python's *args. Copy so
			// it doesn't alias the caller's args buffer (which may be reused).
			varArgs := make([]object.Object, numArgs-positionalLimit)
			copy(varArgs, args[positionalLimit:])
			env.Set(fp.variadic.Value(), &object.Tuple{Elements: varArgs})
		} else {
			minArgs := positionalLimit
			return nil, errors.NewArgumentError(numArgs, minArgs)
		}
	} else if fp.variadic != nil {
		// No extra arguments, set variadic to an empty tuple
		env.Set(fp.variadic.Value(), &object.Tuple{Elements: []object.Object{}})
	}

	// Handle keyword arguments if present
	if numKeywords > 0 {
		// Use a stack-allocated array for small param counts to track which params are set
		var setSmall [8]bool
		var setParams map[string]bool
		if numParams <= 8 {
			// Mark positional args as set via index
			for i := 0; i < positionalLimit && i < numArgs; i++ {
				setSmall[i] = true
			}
		} else {
			setParams = make(map[string]bool, numParams)
			for i := 0; i < positionalLimit && i < numArgs; i++ {
				setParams[fp.parameters[i].Value()] = true
			}
		}

		isParamSet := func(idx int, name string) bool {
			if numParams <= 8 {
				return setSmall[idx]
			}
			return setParams[name]
		}
		markParamSet := func(idx int, name string) {
			if numParams <= 8 {
				setSmall[idx] = true
			} else {
				setParams[name] = true
			}
		}

		// extraKwargs is the **kwargs dict, filled in the order the keywords
		// arrive.
		var extraKwargs *object.Dict

		// bindKeyword binds one keyword argument, returning an error object
		// when it cannot be bound.
		bindKeyword := func(key string, value object.Object) object.Object {
			// Check if parameter exists
			paramIdx := -1
			for pi, param := range fp.parameters {
				if param.Value() == key {
					paramIdx = pi
					break
				}
			}

			if paramIdx == -1 {
				// If **kwargs is defined, collect extra keyword arguments
				if fp.kwargs != nil {
					if extraKwargs == nil {
						extraKwargs = object.NewDictSized(numKeywords)
					}
					extraKwargs.SetByString(key, value)
					return nil
				}
				return errors.NewTypeErrorTagged("got an unexpected keyword argument '%s'", key)
			}

			// A '/' marker makes the parameters before it positional-only:
			// naming one by keyword cannot bind the parameter. With **kwargs
			// the keyword lands in the dict instead (Python semantics);
			// without it, naming one is Python's TypeError.
			if paramIdx < fp.positionalOnly {
				if fp.kwargs != nil {
					if extraKwargs == nil {
						extraKwargs = object.NewDictSized(numKeywords)
					}
					extraKwargs.SetByString(key, value)
					return nil
				}
				return &object.Exception{
					Message:       fmt.Sprintf("got some positional-only arguments passed as keyword arguments: '%s'", key),
					ExceptionType: object.ExceptionTypeTypeError,
					Raised:        true,
				}
			}

			if isParamSet(paramIdx, key) {
				return errors.NewTypeErrorTagged("multiple values for argument '%s'", key)
			}

			fp.setParam(env, paramIdx, value)
			markParamSet(paramIdx, key)
			return nil
		}
		for i, key := range kw.names {
			if errObj := bindKeyword(key, kw.values[i]); errObj != nil {
				return nil, errObj
			}
		}
		for key, value := range keywords.All() {
			if errObj := bindKeyword(key, value); errObj != nil {
				return nil, errObj
			}
		}

		// Set **kwargs dict if defined
		if fp.kwargs != nil {
			kwargsDict := extraKwargs
			if kwargsDict == nil {
				kwargsDict = object.NewDictSized(0)
			}
			env.Set(fp.kwargs.Value(), kwargsDict)
		}

		// Check for missing arguments and apply defaults
		for pi, param := range fp.parameters {
			if !isParamSet(pi, param.Value()) {
				if defaultVal, ok := fp.defaultFor(ctx, pi, param.Value()); ok {
					if object.IsError(defaultVal) || isRaised(defaultVal) {
						return nil, defaultVal
					}
					fp.setParam(env, pi, defaultVal)
				} else {
					minArgs := numParams - len(fp.defaultValues)
					return nil, errors.NewArgumentError(numArgs, minArgs)
				}
			}
		}
	} else {
		// No keywords - set empty **kwargs dict if defined
		if fp.kwargs != nil {
			env.Set(fp.kwargs.Value(), object.NewDict())
		}

		missing := func(i int) (object.Object, bool) {
			param := fp.parameters[i]
			if defaultVal, ok := fp.defaultFor(ctx, i, param.Value()); ok {
				if object.IsError(defaultVal) || isRaised(defaultVal) {
					return defaultVal, false
				}
				fp.setParam(env, i, defaultVal)
				return nil, false
			}
			return nil, true
		}
		// A required keyword-only argument missing without keywords gets
		// Python's specific message; other arities the generic one.
		if fp.keywordOnlyStart > 0 && numArgs >= fp.keywordOnlyStart-1 {
			for pi := fp.keywordOnlyStart - 1; pi < numParams; pi++ {
				if _, isMissing := missing(pi); isMissing {
					return nil, errors.NewTypeErrorTagged("missing 1 required keyword-only argument: '%s'", fp.parameters[pi].Value())
				}
			}
		}
		if numArgs < numParams {
			// No keywords - check for missing required arguments
			for i := numArgs; i < numParams; i++ {
				if _, isMissing := missing(i); isMissing {
					minArgs := numParams - len(fp.defaultValues)
					return nil, errors.NewArgumentError(numArgs, minArgs)
				}
			}
		}
		// Keyword-only parameters with enough positional args present are
		// covered by the keyword-only loop above (numArgs >= keywordOnlyStart-1
		// includes numArgs >= numParams after varargs collected the extras).
	}

	return env, nil
}

func extendFunctionEnv(ctx context.Context, fn *object.Function, args []object.Object, keywords object.Kwargs, kw kwArgs) (*object.Environment, object.Object) {
	return extendEnvWithParams(ctx, funcParams{
		parameters:       fn.Parameters,
		defaultValues:    fn.DefaultValues,
		compiledDefaults: fn.CompiledDefaults,
		resolvedDefaults: fn.ResolvedDefaults,
		variadic:         fn.Variadic,
		kwargs:           fn.Kwargs,
		keywordOnlyStart: fn.KeywordOnlyStart,
		positionalOnly:   fn.PositionalOnly,
		parentEnv:        fn.Env,
		localSlots:       fn.LocalSlots,
		localSlotNames:   fn.LocalSlotNames,
		paramSlotIndexes: fn.ParamSlotIndexes,
		reuseCallEnv:     fn.ReuseCallEnv,
	}, args, keywords, kw)
}

func extendLambdaEnv(ctx context.Context, fn *object.LambdaFunction, args []object.Object, keywords object.Kwargs, kw kwArgs) (*object.Environment, object.Object) {
	return extendEnvWithParams(ctx, funcParams{
		parameters:       fn.Parameters,
		defaultValues:    fn.DefaultValues,
		compiledDefaults: fn.CompiledDefaults,
		resolvedDefaults: fn.ResolvedDefaults,
		variadic:         fn.Variadic,
		kwargs:           fn.Kwargs,
		keywordOnlyStart: fn.KeywordOnlyStart,
		positionalOnly:   fn.PositionalOnly,
		parentEnv:        fn.Env,
		localSlots:       fn.LocalSlots,
		localSlotNames:   fn.LocalSlotNames,
		paramSlotIndexes: fn.ParamSlotIndexes,
		reuseCallEnv:     fn.ReuseCallEnv,
	}, args, keywords, kw)
}

func analyzeFunctionLocals(stmt *ast.FunctionStatement) (map[string]int, []string) {
	if stmt.Function.LocalSlots != nil {
		return stmt.Function.LocalSlots, stmt.Function.LocalSlotNames
	}
	return nil, nil
}

// analyzeTopLevelLocals finds all assigned variables in a top-level program
// and returns slot index mapping and ordered names.
func analyzeTopLevelLocals(program *ast.Program) (map[string]int, []string) {
	return program.LocalSlots, program.LocalSlotNames
}

func analyzeLambdaLocals(lambda *ast.Lambda) (map[string]int, []string) {
	return lambda.LocalSlots, lambda.LocalSlotNames
}

func unwrapReturnValue(obj object.Object) object.Object {
	if returnValue, ok := obj.(*object.ReturnValue); ok {
		val := returnValue.Value
		releaseReturnValue(returnValue)
		return val
	}
	return obj
}

func isTruthy(obj object.Object) bool {
	switch obj {
	case NULL:
		return false
	case TRUE:
		return true
	case FALSE:
		return false
	default:
		// Check for Python-style falsy values
		switch v := obj.(type) {
		case *object.Boolean:
			return v.BoolValue()
		case *object.Integer:
			return v.IntValue() != 0
		case *object.Float:
			return v.FloatValue() != 0.0
		case *object.String:
			return v.StringValue() != ""
		case *object.Bytes:
			return v.Len() > 0
		case *object.List:
			return len(v.Elements) > 0
		case *object.Tuple:
			return len(v.Elements) > 0
		case *object.Dict:
			return v.Len() > 0
		case *object.Set:
			return v.Len() > 0
		case *object.DictKeys:
			return v.Dict.Len() > 0
		case *object.DictValues:
			return v.Dict.Len() > 0
		case *object.DictItems:
			return v.Dict.Len() > 0
		case *object.FloatArray:
			return len(v.Data) > 0
		case *object.Instance:
			// Try __bool__ first, then __len__ via the function variable (avoids init cycle)
			return isTruthyInstanceFn(v)
		case *object.Iterator:
			// Iterators are truthy; a range object is when it is not empty.
			if _, _, _, isRange := v.RangeObject(); isRange {
				n, _ := v.Len()
				return n > 0
			}
			return true
		default:
			return true
		}
	}
}

// isTruthyInstanceFn is set in init() to break the initialization cycle
var isTruthyInstanceFn func(inst *object.Instance) bool

// evalTruthyFn is a package-level indirection to evalTruthy, set in init() so
// that builtins (any/all/bool/filter/map) defined in the package-level map can
// reference it without creating a static initialization cycle.
var evalTruthyFn func(ctx context.Context, obj object.Object, env *object.Environment) (bool, object.Object)

// renderConvertedValue applies a Python !r/!s/!a conversion to a format
// value: "r" and "a" use repr semantics (instances dispatch __repr__ then
// __str__; exceptions show their full Inspect), "s" uses str semantics
// (exceptions show their message, instances dispatch __str__). A raise from a
// dunder propagates as the second return.
func renderConvertedValue(ctx context.Context, val object.Object, conv string, env *object.Environment) (string, object.Object) {
	switch conv {
	case "a":
		s, rerr := renderConvertedValue(ctx, val, "r", env)
		return asciiEscape(s), rerr
	case "r":
		switch v := val.(type) {
		case *object.Instance:
			return reprInstanceChecked(ctx, v, env)
		case *object.String:
			return object.ReprString(v.StringValue()), nil
		case *object.Exception:
			return exceptionReprChecked(ctx, v, env)
		}
	default: // "s" or none: str semantics
		switch v := val.(type) {
		case *object.Exception:
			return exceptionStrChecked(ctx, v, env)
		case *object.Instance:
			return strInstanceChecked(ctx, v, env)
		}
	}
	// A container renders its elements with repr in both cases, as Python
	// does: str(["a"]) is "['a']" and nested instances use __repr__.
	if object.IsReprContainer(val) {
		return containerReprChecked(ctx, val, env)
	}
	return val.Inspect(), nil
}

// isPlainFormattable reports whether val takes a format spec directly.
func isPlainFormattable(val object.Object) bool {
	switch val.(type) {
	case *object.String, *object.Integer, *object.Float, *object.Boolean:
		return true
	}
	return false
}

// formatValueChecked applies a format spec to a value as Python's format()
// does. Numbers and strings take the spec directly; an instance uses its
// __format__ when it has one; anything else accepts only an empty spec (and
// renders with str semantics), raising TypeError for a non-empty one.
func formatValueChecked(ctx context.Context, val object.Object, spec string, env *object.Environment) (string, object.Object) {
	if isPlainFormattable(val) {
		return formatWithSpec(val, spec)
	}
	switch v := val.(type) {
	case *object.Instance:
		if _, ok := v.Class.LookupMember("__format__"); ok {
			result := callDunderMethodFn(ctx, v, "__format__", []object.Object{object.NewString(spec)}, env)
			if propagates(result) {
				return "", result
			}
			if s, ok := result.(*object.String); ok {
				return s.StringValue(), nil
			}
			return "", &object.Exception{
				Message:       fmt.Sprintf("__format__ must return a str, not %s", getTypeName(result)),
				ExceptionType: object.ExceptionTypeTypeError,
				Raised:        true,
			}
		}
	}
	if spec != "" {
		return "", &object.Exception{
			Message:       fmt.Sprintf("unsupported format string passed to %s.__format__", getTypeName(val)),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	}
	return renderConvertedValue(ctx, val, "s", env)
}

// reprInstanceChecked renders an instance with repr() semantics: __repr__,
// else the default <Class object at 0x...>. Unlike str(), __str__ is never
// used. A raise from __repr__ is returned.
func reprInstanceChecked(ctx context.Context, inst *object.Instance, env *object.Environment) (string, object.Object) {
	if result := callDunderMethodFn(ctx, inst, "__repr__", nil, env); result != nil {
		if propagates(result) {
			return "", result
		}
		if s, ok := result.(*object.String); ok {
			return s.StringValue(), nil
		}
		return "", &object.Exception{
			Message:       fmt.Sprintf("__repr__ returned non-string (type %s)", getTypeName(result)),
			ExceptionType: object.ExceptionTypeTypeError,
			Raised:        true,
		}
	}
	// An exception instance with no __repr__ of its own reads as its class
	// and arguments, as in Python: MyError('boom', 3).
	if inst.Class.ExceptionBase != "" {
		if exc, _, args := exceptionFromClassInstance(ctx, inst, env); exc != nil {
			exc.Args = args
			return exceptionReprChecked(ctx, exc, env)
		}
	}
	return inst.Inspect(), nil
}

// containerReprChecked renders a list, tuple, dict, set or dict view as
// Python does, calling __repr__ on nested instances.
func containerReprChecked(ctx context.Context, val object.Object, env *object.Environment) (string, object.Object) {
	return object.InspectReprCtx(val, ctx, env)
}

func init() {
	object.SetContainerReprHooks(func(ctx context.Context, env *object.Environment, inst *object.Instance) (string, object.Object) {
		return reprInstanceChecked(ctx, inst, env)
	}, func(ctx context.Context, env *object.Environment, exc *object.Exception) (string, object.Object) {
		return exceptionReprChecked(ctx, exc, env)
	})
}

// strInstanceChecked renders an instance with str() semantics: __str__ first,
// falling back to __repr__ (Python's object.__str__ delegates to __repr__),
// then the default representation. A raise from either dunder propagates.
func strInstanceChecked(ctx context.Context, inst *object.Instance, env *object.Environment) (string, object.Object) {
	for _, name := range []string{"__str__", "__repr__"} {
		if result := callDunderMethodFn(ctx, inst, name, nil, env); result != nil {
			if propagates(result) {
				return "", result
			}
			if s, ok := result.(*object.String); ok {
				return s.StringValue(), nil
			}
			return "", errors.NewTypeErrorTagged("%s returned non-string (type %s)", name, getTypeName(result))
		}
	}
	// An exception instance with no __str__ of its own reads as its
	// arguments, raised or not: str(MyError("boom")) is "boom".
	if exc, _, args := exceptionFromClassInstance(ctx, inst, env); exc != nil {
		exc.Args = args
		return exceptionStrChecked(ctx, exc, env)
	}
	return inst.Inspect(), nil
}

// argsHoldInstances reports whether an exception's arguments include an
// instance or a container (which may hold one), whose text needs a call
// context: its message, built without one, would show the default form.
func argsHoldInstances(args []object.Object) bool {
	for _, a := range args {
		if _, ok := a.(*object.Instance); ok || object.IsReprContainer(a) {
			return true
		}
	}
	return false
}

// exceptionStrChecked is str() of an exception, as Python builds it from
// the arguments: none is "", one is str(arg) (repr(arg) for KeyError), more
// are the tuple's repr. Arguments of plain values keep the message the
// exception was made with.
func exceptionStrChecked(ctx context.Context, exc *object.Exception, env *object.Environment) (string, object.Object) {
	if !argsHoldInstances(exc.Args) {
		return exc.Message, nil
	}
	if len(exc.Args) == 1 {
		if exc.ExceptionType == object.ExceptionTypeKeyError {
			return renderConvertedValue(ctx, exc.Args[0], "r", env)
		}
		return renderConvertedValue(ctx, exc.Args[0], "s", env)
	}
	return renderConvertedValue(ctx, &object.Tuple{Elements: exc.Args}, "r", env)
}

// exceptionReprChecked is repr() of an exception: its type and arguments'
// reprs, calling __repr__ on instances among them.
func exceptionReprChecked(ctx context.Context, exc *object.Exception, env *object.Environment) (string, object.Object) {
	if !argsHoldInstances(exc.Args) {
		return object.ReprException(exc), nil
	}
	name := exc.ExceptionType
	if name == "" {
		name = "Exception"
	}
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('(')
	for i, a := range exc.Args {
		if i > 0 {
			b.WriteString(", ")
		}
		part, errObj := renderConvertedValue(ctx, a, "r", env)
		if errObj != nil {
			return "", errObj
		}
		b.WriteString(part)
	}
	b.WriteByte(')')
	return b.String(), nil
}

// expandNestedSpecFields resolves nested replacement fields inside a format
// spec (dynamic widths like "{x:>{w}}"): each {identifier} is replaced by the
// value of that name in env, rendered via str semantics. Nested fields are
// the common plain-variable form; anything else is left untouched for
// formatWithSpec to render literally.
// nestedSpecCache memoizes compiled nested spec-field expressions by their
// source text, so a hot f-string like f"{x:>{w + 1}}" does not re-parse and
// re-compile on every evaluation. Bounded: beyond nestedSpecCacheMax entries
// (dynamic format strings could otherwise grow it without limit) further
// expressions compile per call.
var nestedSpecCache sync.Map // string -> object.EvalFn

const nestedSpecCacheMax = 1024

var nestedSpecCacheSize atomic.Int64

func nestedSpecEvalFn(text string) object.EvalFn {
	if cached, ok := nestedSpecCache.Load(text); ok {
		return cached.(object.EvalFn)
	}
	expr := parser.ParseExpressionString(text)
	if expr == nil {
		return nil
	}
	fn := compileExpr(expr)
	if nestedSpecCacheSize.Load() < nestedSpecCacheMax && nestedSpecCacheSize.Add(1) <= nestedSpecCacheMax {
		nestedSpecCache.Store(text, fn)
	}
	return fn
}

// isIdentifierLikeName reports whether s is shaped like a bare identifier
// (letter/underscore first, then letters, digits or underscores), so a nested
// format field holding it is treated as a name lookup rather than a
// expression to parse ("2" and "w+1" are not identifier-like).
func isIdentifierLikeName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || unicode.IsLetter(r) {
			continue
		}
		if i > 0 && unicode.IsDigit(r) {
			continue
		}
		return false
	}
	return true
}

func expandNestedSpecFields(ctx context.Context, spec string, env *object.Environment) (string, object.Object) {
	if !strings.Contains(spec, "{") {
		return spec, nil
	}
	var b strings.Builder
	for i := 0; i < len(spec); {
		c := spec[i]
		if c != '{' {
			b.WriteByte(c)
			i++
			continue
		}
		end := strings.IndexByte(spec[i:], '}')
		if end < 0 {
			b.WriteByte(c)
			i++
			continue
		}
		name := spec[i+1 : i+end]
		i += end + 1
		if name == "" {
			return "", errors.NewValueError("empty nested format field")
		}
		val, ok := env.Get(name)
		if !ok {
			// Python allows any expression in a nested spec field
			// (f"{x:>{width + 1}}", f"{x:>{2}}"), not just names. A bare
			// identifier that resolved to nothing stays the original
			// not-defined error; anything else (operators, leading digits)
			// parses as an expression.
			if isIdentifierLikeName(name) {
				return "", errors.NewIdentifierError(name)
			}
			fn := nestedSpecEvalFn(name)
			if fn == nil {
				return "", errors.NewIdentifierError(name)
			}
			val = fn(ctx, env)
			if propagates(val) {
				return "", val
			}
		}
		rendered, rerr := renderConvertedValue(ctx, val, "s", env)
		if rerr != nil {
			return "", rerr
		}
		b.WriteString(rendered)
	}
	return b.String(), nil
}

// evalTruthy evaluates the truthiness of obj, propagating any exception raised
// (or internal error produced) by a user-defined __bool__ or __len__. The
// second return value is non-nil exactly when such a raise/error occurred, in
// which case the bool is meaningless and the caller must return the object.
// Non-instance values (and instances without __bool__/__len__) never raise, so
// the fast isTruthy path is reused for them.
func evalTruthy(ctx context.Context, obj object.Object, env *object.Environment) (bool, object.Object) {
	inst, ok := obj.(*object.Instance)
	if !ok {
		return isTruthy(obj), nil
	}
	if fn, ok := findDunderMethod(inst, "__bool__"); ok {
		result := applyFunctionWithContext(ctx, fn, prependSelf(inst, nil), object.Kwargs{}, inst.Class.Env)
		if propagates(result) {
			return false, result
		}
		if b, ok := result.(*object.Boolean); ok {
			return b.BoolValue(), nil
		}
		return false, errors.NewTypeErrorTagged("__bool__ should return bool, returned %s", getTypeName(result))
	}
	if fn, ok := findDunderMethod(inst, "__len__"); ok {
		result := applyFunctionWithContext(ctx, fn, prependSelf(inst, nil), object.Kwargs{}, inst.Class.Env)
		if propagates(result) {
			return false, result
		}
		n, errObj := checkLenResult(result)
		if errObj != nil {
			return false, errObj
		}
		return n != 0, nil
	}
	return true, nil
}

// checkLenResult validates what __len__ returned: an int (or bool) that is
// not negative, as Python requires.
func checkLenResult(result object.Object) (int64, object.Object) {
	switch v := result.(type) {
	case *object.Integer:
		if v.IntValue() < 0 {
			return 0, errors.NewValueError("__len__() should return >= 0")
		}
		return v.IntValue(), nil
	case *object.Boolean:
		return boolToInt64(v.BoolValue()), nil
	}
	return 0, errors.NewTypeErrorTagged("'%s' object cannot be interpreted as an integer", getTypeName(result))
}

// findDunderMethod looks up a dunder method in the instance's class hierarchy
func findDunderMethod(inst *object.Instance, method string) (object.Object, bool) {
	return inst.Class.LookupMember(method)
}

// findIterMethod finds what iterates an instance: its __iter__, or, under
// Python's sequence protocol, a __getitem__ called with 0, 1, 2, ... until it
// raises IndexError (getitemIterBuiltin, called with the instance as self).
func findIterMethod(inst *object.Instance) (object.Object, bool) {
	if fn, ok := inst.Class.LookupMember("__iter__"); ok {
		return fn, true
	}
	if _, ok := inst.Class.LookupMember("__getitem__"); ok {
		return getitemIterBuiltin, true
	}
	return nil, false
}

// getitemIterBuiltin is iter(obj) for an instance with __getitem__ and no
// __iter__: an iterator over obj[0], obj[1], ... ending at IndexError (or
// StopIteration); any other raise is yielded for the consumer to propagate.
var getitemIterBuiltin = &object.Builtin{HelpText: "iterate an instance through __getitem__"}

func init() { getitemIterBuiltin.Fn = getitemIter }

func getitemIter(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
	inst, ok := args[0].(*object.Instance)
	if !ok {
		return errors.NewTypeErrorTagged("'%s' object is not iterable", getTypeName(args[0]))
	}
	env := GetEnvFromContext(ctx)
	if env == nil {
		env = inst.Class.Env
	}
	var i int64
	done := false
	return object.NewIterator(func() (object.Object, bool) {
		if done {
			return nil, false
		}
		r := callDunderMethod(ctx, inst, "__getitem__", []object.Object{object.NewInteger(i)}, env)
		if r == nil {
			done = true
			return nil, false
		}
		end := false
		switch e := r.(type) {
		case *object.Exception:
			end = e.ExceptionType == object.ExceptionTypeIndexError || e.ExceptionType == object.ExceptionTypeStopIteration ||
				slices.Contains(e.TypeChain, object.ExceptionTypeIndexError)
		case *object.Error:
			end = e.ExceptionType == object.ExceptionTypeIndexError
		}
		if end {
			done = true
			return nil, false
		}
		i++
		return r, true
	})
}

// evalInfixFn is evalInfixExpression, set in init to break the
// initialization cycle with the builtins map (pow and divmod use it).
var evalInfixFn func(ctx context.Context, operator ast.Op, left, right object.Object, env *object.Environment) object.Object

func init() {
	evalTruthyFn = evalTruthy
	evalInfixFn = evalInfixExpression
	iterableToSliceCheckedFn = iterableToSliceChecked
	acceptInstanceIterableFn = acceptInstanceIterable
	isTruthyInstanceFn = func(inst *object.Instance) bool {
		if fn, ok := findDunderMethod(inst, "__bool__"); ok {
			result := applyFunctionWithContext(context.Background(), fn, prependSelf(inst, nil), object.Kwargs{}, inst.Class.Env)
			if b, ok := result.(*object.Boolean); ok {
				return b.BoolValue()
			}
		}
		if fn, ok := findDunderMethod(inst, "__len__"); ok {
			result := applyFunctionWithContext(context.Background(), fn, prependSelf(inst, nil), object.Kwargs{}, inst.Class.Env)
			if i, ok := result.(*object.Integer); ok {
				return i.IntValue() != 0
			}
		}
		return true
	}
}

// raisedExceptionCarrier is implemented by an import error that wraps an
// exception raised by a module's top-level code, so the import site can
// re-raise the original exception with its type intact instead of flattening it
// into an ImportError. The host's module loader implements this.
type raisedExceptionCarrier interface {
	RaisedException() *object.Exception
}

// importErrorToObject turns an import-callback error into the object to
// propagate: if the module raised an exception at import time, re-raise that
// original exception (Python semantics); otherwise report an ImportError with
// the given prefix message.
func importErrorToObject(err error, prefix string) object.Object {
	if carrier, ok := err.(raisedExceptionCarrier); ok {
		exc := carrier.RaisedException()
		exc.Raised = true
		return exc
	}
	if strings.HasPrefix(err.Error(), "unknown library: ") {
		// Python's ModuleNotFoundError, an ImportError subclass.
		return &object.Error{Message: prefix + ": " + err.Error(), ExceptionType: "ModuleNotFoundError"}
	}
	return errors.NewImportErrorTagged("%s: %s", prefix, err.Error())
}

func evalImportStatement(ctx context.Context, is *ast.ImportStatement, env *object.Environment) object.Object {
	importCallback := env.GetImportCallbackWithContext()
	if importCallback == nil {
		return errors.NewImportErrorTagged("%s at line %d", errors.ErrImportError, is.Token.Line)
	}
	if errObj := importOneModule(ctx, env, is.Name.Value(), is.GetAlias(), importCallback,
		fmt.Sprintf("%s at line %d", errors.ErrImportError, is.Token.Line)); errObj != nil {
		return errObj
	}

	for i, name := range is.GetAdditionalNames() {
		var alias *ast.Identifier
		if i < len(is.GetAdditionalAliases()) {
			alias = is.GetAdditionalAliases()[i]
		}
		if errObj := importOneModule(ctx, env, name.Value(), alias, importCallback, errors.ErrImportError); errObj != nil {
			return errObj
		}
	}

	return NULL
}

// importOneModule loads one module of an import statement and binds it:
// `import a.b` binds a, `import a.b as c` binds c, as Python does. A name
// already bound to something else (from datetime import datetime binds the
// class) is rebound to the module.
func importOneModule(ctx context.Context, env *object.Environment, name string, alias *ast.Identifier, importCallback func(context.Context, string) error, errPrefix string) object.Object {
	sb, err := runImportCallback(ctx, env, name, importCallback)
	if err != nil {
		return importErrorToObject(err, errPrefix)
	}
	if alias != nil {
		moduleObj := getModuleByPath(sb.root, name)
		if moduleObj == nil || !isModuleValue(moduleObj) {
			moduleObj = getModuleByPath(env, name)
		}
		sb.restore()
		if moduleObj != nil {
			env.Set(alias.Value(), moduleObj)
			if _, ok := moduleObj.(*object.Dict); ok {
				env.MarkImportedBinding(alias.Value())
			}
		}
		return nil
	}
	if env != sb.root {
		// The callback binds the module in the root scope; a function that
		// would see another value under the name binds it locally.
		first, _, _ := strings.Cut(name, ".")
		mod, ok := sb.root.Get(first)
		sb.restore()
		if ok && isModuleValue(mod) {
			if cur, _ := env.Get(first); cur != mod {
				env.Set(first, mod)
				env.MarkImportedBinding(first)
			}
		}
	}
	return nil
}

// shadowedImport is a root binding of a module's top-level name to a value
// that is not a module, set aside while the module loads.
type shadowedImport struct {
	root  *object.Environment
	name  string
	value object.Object
}

// restore puts the set-aside binding back.
func (s *shadowedImport) restore() {
	if s.value != nil {
		s.root.Set(s.name, s.value)
		s.value = nil
	}
}

// runImportCallback runs the import callback for name. The callback treats
// a module whose top-level name is already bound as imported, so a binding
// of that name in the root scope to something other than a module is set
// aside for the load, leaving the module bound there; the caller restores
// it or keeps the module. If the module cannot be loaded the binding is put
// back and the import succeeds as it did before, on the bound value.
func runImportCallback(ctx context.Context, env *object.Environment, name string, importCallback func(context.Context, string) error) (*shadowedImport, error) {
	sb := &shadowedImport{root: env.GetGlobal()}
	first, _, _ := strings.Cut(name, ".")
	if prev, ok := sb.root.Get(first); ok && !isModuleValue(prev) {
		sb.name, sb.value = first, prev
		sb.root.Delete(first)
	}
	if err := importCallback(ctx, name); err != nil {
		if sb.value != nil {
			sb.restore()
			return sb, nil
		}
		return sb, err
	}
	return sb, nil
}

// isModuleValue reports whether v can be a loaded module's binding.
func isModuleValue(v object.Object) bool {
	switch v.(type) {
	case *object.Dict, *object.Library, *object.Instance:
		return true
	}
	return false
}

// getModuleByPath gets a module from the environment, handling dotted paths
func getModuleByPath(env *object.Environment, name string) object.Object {
	// First try direct lookup
	if obj, ok := env.Get(name); ok {
		return obj
	}

	// For dotted paths, navigate from the root
	parts := strings.Split(name, ".")
	if len(parts) < 2 {
		return nil
	}

	// Get the root module
	rootObj, ok := env.Get(parts[0])
	if !ok {
		return nil
	}

	// Navigate through the path
	current := rootObj
	for i := 1; i < len(parts); i++ {
		dict, ok := current.(*object.Dict)
		if !ok {
			return nil
		}
		pair, ok := dict.GetByString(parts[i])
		if !ok {
			return nil
		}
		current = pair.Value
	}

	return current
}

func evalFromImportStatement(ctx context.Context, fis *ast.FromImportStatement, env *object.Environment) object.Object {
	importCallback := env.GetImportCallbackWithContext()
	if importCallback == nil {
		return errors.NewImportErrorTagged(errors.ErrImportError)
	}

	// Resolve the base module name, handling relative imports
	var baseModuleName string
	if fis.RelativeLevel > 0 {
		// Relative import: resolve based on current module
		currentModule := env.GetCurrentModule()
		if currentModule == "" {
			return errors.NewImportErrorTagged("%s: relative import outside of module context", errors.ErrImportError)
		}

		// Split current module path into parts
		parts := strings.Split(currentModule, ".")

		// Calculate how many levels we can go up
		// e.g., currentModule = "a.b.c", relativeLevel = 1 -> go up 1 level -> "a.b"
		// e.g., currentModule = "a.b.c", relativeLevel = 2 -> go up 2 levels -> "a"
		// e.g., currentModule = "a.b.c", relativeLevel = 3 -> error (can't go beyond root)
		if fis.RelativeLevel > len(parts) {
			return errors.NewImportErrorTagged("%s: relative import level %d exceeds module depth for '%s'", errors.ErrImportError, fis.RelativeLevel, currentModule)
		}

		// Strip the appropriate number of levels from the current module
		resolvedParts := parts[:len(parts)-fis.RelativeLevel]

		// Build the resolved base module name
		if fis.Module != nil {
			// from .module import X or from ..module import X
			baseModuleName = strings.Join(resolvedParts, ".") + "." + fis.Module.Value()
		} else {
			// from . import X or from .. import X (no additional module)
			// In this case, each name to import is a submodule of the parent
			baseModuleName = strings.Join(resolvedParts, ".")
			// If empty after stripping, it means we're at the package root - this is an error
			if baseModuleName == "" {
				return errors.NewImportErrorTagged("%s: relative import at package root has no target", errors.ErrImportError)
			}
		}
	} else {
		// Absolute import
		if fis.Module == nil {
			return errors.NewImportErrorTagged("%s: missing module name in from-import", errors.ErrImportError)
		}
		baseModuleName = fis.Module.Value()
	}

	// For "from . import X" (no module specified), we need to import each name as a submodule
	// For "from .module import X" (module specified), we import the module once
	if fis.Module == nil && fis.RelativeLevel > 0 {
		// "from . import X, Y" - each name is a submodule to import
		return evalFromImportMultipleSubmodules(ctx, fis, baseModuleName, env, importCallback)
	}

	// Standard from-import: import the module and extract names
	return evalFromImportStandard(ctx, fis, baseModuleName, env, importCallback)
}

// evalFromImportMultipleSubmodules handles "from . import X, Y" where each name is a submodule
func evalFromImportMultipleSubmodules(ctx context.Context, fis *ast.FromImportStatement, baseModule string, env *object.Environment, importCallback func(context.Context, string) error) object.Object {
	for i, name := range fis.Names {
		// Build the full module name: base + "." + name
		fullModuleName := baseModule + "." + name.Value()

		// Import the submodule
		err := importCallback(ctx, fullModuleName)
		if err != nil {
			return importErrorToObject(err, errors.ErrImportError)
		}

		// Get the imported submodule
		moduleObj, ok := env.Get(fullModuleName)
		if !ok {
			// Try getting from parent module
			parentObj, parentOk := env.Get(baseModule)
			if parentOk {
				switch p := parentObj.(type) {
				case *object.Dict:
					if pair, exists := p.GetByString(name.Value()); exists {
						moduleObj = pair.Value
						ok = true
					}
				}
			}
			if !ok {
				return errors.NewImportErrorTagged("%s: cannot import name '%s' from '%s'", errors.ErrImportError, name.Value(), baseModule)
			}
		}

		// Use alias if provided, otherwise use the original name
		bindName := name.Value()
		if fis.Aliases[i] != nil {
			bindName = fis.Aliases[i].Value()
		}

		env.Set(bindName, moduleObj)
		if _, ok := moduleObj.(*object.Dict); ok {
			env.MarkImportedBinding(bindName)
		}
	}

	return NULL
}

// evalFromImportStandard handles standard "from module import X, Y"
func evalFromImportStandard(ctx context.Context, fis *ast.FromImportStatement, moduleName string, env *object.Environment, importCallback func(context.Context, string) error) object.Object {
	// Check if module was already in the environment before importing
	// (e.g. user did `import json` before `from json import dumps`)
	_, wasPresent := env.Get(moduleName)

	// Import the module
	sb, err := runImportCallback(ctx, env, moduleName, importCallback)
	if err != nil {
		return importErrorToObject(err, errors.ErrImportError)
	}

	// Get the imported module from the environment. Where the name is bound
	// to something else (a class of the same name), the module is the one
	// the callback bound in the root scope.
	moduleObj, ok := env.Get(moduleName)
	if !ok || !isModuleValue(moduleObj) {
		if m := getModuleByPath(sb.root, moduleName); m != nil && isModuleValue(m) {
			moduleObj, ok = m, true
		}
	}
	sb.restore()
	if !ok {
		// Try getting just the first part for dotted imports
		parts := strings.Split(moduleName, ".")
		moduleObj, ok = env.Get(parts[0])
		if !ok {
			return errors.NewImportErrorTagged("%s: module '%s' not found after import", errors.ErrImportError, moduleName)
		}
		// Navigate to the sub-module
		for i := 1; i < len(parts); i++ {
			switch m := moduleObj.(type) {
			case *object.Dict:
				if pair, exists := m.GetByString(parts[i]); exists {
					moduleObj = pair.Value
				} else {
					return errors.NewImportErrorTagged("%s: cannot find '%s' in module '%s'", errors.ErrImportError, parts[i], strings.Join(parts[:i], "."))
				}
			default:
				return errors.NewImportErrorTagged("%s: '%s' is not a module", errors.ErrImportError, strings.Join(parts[:i], "."))
			}
		}
	}

	if fis.Star {
		bound, errObj := bindStarImport(moduleObj, moduleName, env)
		if errObj != nil {
			return errObj
		}
		if !wasPresent && !bound[moduleName] {
			env.Delete(moduleName)
		}
		return NULL
	}

	// Now extract the requested names from the module and bind them
	for i, name := range fis.Names {
		var value object.Object
		var found bool

		switch m := moduleObj.(type) {
		case *object.Dict:
			if pair, exists := m.GetByString(name.Value()); exists {
				value = pair.Value
				found = true
			}
		case *object.Library:
			// Check functions first
			if funcs := m.Functions(); funcs != nil {
				if fn, exists := funcs[name.Value()]; exists {
					value = fn
					found = true
				}
			}
			// Check constants
			if !found {
				if consts := m.Constants(); consts != nil {
					if c, exists := consts[name.Value()]; exists {
						value = c
						found = true
					}
				}
			}
		case *object.Instance:
			if field, exists := m.GetField(name.Value()); exists {
				value = field
				found = true
			}
		}

		if !found {
			return errors.NewImportErrorTagged("%s: cannot import name '%s' from '%s'", errors.ErrImportError, name.Value(), moduleName)
		}

		// Use alias if provided, otherwise use the original name
		bindName := name.Value()
		if fis.Aliases[i] != nil {
			bindName = fis.Aliases[i].Value()
		}

		env.Set(bindName, value)
		if _, ok := value.(*object.Dict); ok {
			env.MarkImportedBinding(bindName)
		}
	}

	// Remove the module from the environment (from X import Y should not make X available)
	// But only if the module was NOT already in the environment before this from-import.
	// This preserves modules that were explicitly imported (e.g. `import json` before `from json import dumps`).
	// For dotted imports (e.g. from a.b.c import X), only the full dotted name is deleted.
	// The root module (parts[0]) is NOT deleted as it may be needed by other imports.
	// IMPORTANT: Don't delete if one of the imported names (or aliases) matches the module name,
	// as that would delete the just-imported value (e.g. `from datetime import datetime`).
	if !wasPresent {
		shouldDelete := true
		for i, name := range fis.Names {
			bindName := name.Value()
			if fis.Aliases[i] != nil {
				bindName = fis.Aliases[i].Value()
			}
			if bindName == moduleName {
				shouldDelete = false
				break
			}
		}
		if shouldDelete {
			env.Delete(moduleName)
		}
	}

	return NULL
}

// bindStarImport binds the public names of a module for "from X import *": the
// names in its __all__ when it has one, otherwise every name that does not
// start with an underscore. It returns the names bound.
func bindStarImport(moduleObj object.Object, moduleName string, env *object.Environment) (map[string]bool, object.Object) {
	if env.GetGlobal() != env {
		return nil, errors.NewSyntaxError("import * only allowed at module level")
	}
	members := map[string]object.Object{}
	var order []string
	add := func(name string, value object.Object) {
		if _, dup := members[name]; !dup {
			order = append(order, name)
		}
		members[name] = value
	}
	switch m := moduleObj.(type) {
	case *object.Dict:
		for _, pair := range m.All() {
			if name, err := pair.Key.AsString(); err == nil {
				add(name, pair.Value)
			}
		}
	case *object.Library:
		for name, fn := range m.Functions() {
			add(name, fn)
		}
		for name, c := range m.Constants() {
			add(name, c)
		}
	case *object.Instance:
		m.RangeFields(func(name string, value object.Object) bool {
			add(name, value)
			return true
		})
	default:
		return nil, errors.NewImportErrorTagged("%s: '%s' is not a module", errors.ErrImportError, moduleName)
	}

	var names []string
	if all, ok := members["__all__"]; ok {
		list, errObj := all.AsList()
		if errObj != nil {
			return nil, errors.NewTypeErrorTagged("%s.__all__ must be a list or tuple of names", moduleName)
		}
		for _, item := range list {
			name, errObj := item.AsString()
			if errObj != nil {
				return nil, errors.NewTypeErrorTagged("%s.__all__ must contain only strings", moduleName)
			}
			if _, ok := members[name]; !ok {
				return nil, errors.NewAttributeErrorTagged("module '%s' has no attribute '%s'", moduleName, name)
			}
			names = append(names, name)
		}
	} else {
		for _, name := range order {
			if !strings.HasPrefix(name, "_") {
				names = append(names, name)
			}
		}
	}
	bound := make(map[string]bool, len(names))
	for _, name := range names {
		value := members[name]
		env.Set(name, value)
		if _, ok := value.(*object.Dict); ok {
			env.MarkImportedBinding(name)
		}
		bound[name] = true
	}
	return bound, nil
}

func evalInOperator(ctx context.Context, left, right object.Object, env *object.Environment) object.Object {
	switch container := right.(type) {
	case *object.List:
		for _, elem := range container.Elements {
			if left == elem {
				return TRUE
			}
			// Instances compare via __eq__ (a raising __eq__ propagates);
			// other types keep deep structural equality.
			if isInstanceOperand(left) || isInstanceOperand(elem) {
				eq, rerr := evalObjectsEqualChecked(ctx, left, elem, env)
				if rerr != nil {
					return rerr
				}
				if eq {
					return TRUE
				}
				continue
			}
			eq, rerr := objectsDeepEqual(ctx, left, elem)
			if rerr != nil {
				return rerr
			}
			if eq {
				return TRUE
			}
		}
		return FALSE
	case *object.Tuple:
		for _, elem := range container.Elements {
			if left == elem {
				return TRUE
			}
			if isInstanceOperand(left) || isInstanceOperand(elem) {
				eq, rerr := evalObjectsEqualChecked(ctx, left, elem, env)
				if rerr != nil {
					return rerr
				}
				if eq {
					return TRUE
				}
				continue
			}
			eq, rerr := objectsDeepEqual(ctx, left, elem)
			if rerr != nil {
				return rerr
			}
			if eq {
				return TRUE
			}
		}
		return FALSE
	case *object.Dict:
		key, rerr := evalHashKeyChecked(ctx, left)
		if rerr != nil {
			return rerr
		}
		_, ok := container.Lookup(key)
		return nativeBoolToBooleanObject(ok)
	case *object.String:
		if needle, ok := left.(*object.String); ok {
			return nativeBoolToBooleanObject(strings.Contains(container.StringValue(), needle.StringValue()))
		}
		return errors.NewTypeError("STRING", "non-string type")
	case *object.Bytes:
		// An integer in 0-255 checks for a byte value; a Bytes needle does
		// substring containment. Anything else is a type error.
		switch needle := boolAsInt(left).(type) {
		case *object.Integer:
			n := needle.IntValue()
			if n < 0 || n > 255 {
				return errors.NewValueError("byte must be in range(0, 256)")
			}
			target := byte(n)
			for _, b := range container.BytesValue() {
				if b == target {
					return TRUE
				}
			}
			return FALSE
		case *object.Bytes:
			return nativeBoolToBooleanObject(bytes.Contains(container.BytesValue(), needle.BytesValue()))
		}
		return errors.NewTypeError("INTEGER or BYTES", left.Type().String())
	case *object.DictKeys:
		key, rerr := evalHashKeyChecked(ctx, left)
		if rerr != nil {
			return rerr
		}
		_, ok := container.Dict.Lookup(key)
		return nativeBoolToBooleanObject(ok)
	case *object.DictValues:
		for _, pair := range container.Dict.All() {
			if left == pair.Value {
				return TRUE
			}
			if isInstanceOperand(left) || isInstanceOperand(pair.Value) {
				eq, rerr := evalObjectsEqualChecked(ctx, left, pair.Value, env)
				if rerr != nil {
					return rerr
				}
				if eq {
					return TRUE
				}
				continue
			}
			eq, rerr := objectsDeepEqual(ctx, left, pair.Value)
			if rerr != nil {
				return rerr
			}
			if eq {
				return TRUE
			}
		}
		return FALSE
	case *object.DictItems:
		var key, val object.Object
		switch l := left.(type) {
		case *object.Tuple:
			if len(l.Elements) == 2 {
				key, val = l.Elements[0], l.Elements[1]
			}
		case *object.List:
			if len(l.Elements) == 2 {
				key, val = l.Elements[0], l.Elements[1]
			}
		}
		if key != nil {
			keyStr, rerr := evalHashKeyChecked(ctx, key)
			if rerr != nil {
				return rerr
			}
			if pair, ok := container.Dict.Lookup(keyStr); ok {
				if val == pair.Value {
					return TRUE
				}
				if isInstanceOperand(val) || isInstanceOperand(pair.Value) {
					eq, rerr := evalObjectsEqualChecked(ctx, val, pair.Value, env)
					if rerr != nil {
						return rerr
					}
					if eq {
						return TRUE
					}
				} else {
					eq, rerr := objectsDeepEqual(ctx, val, pair.Value)
					if rerr != nil {
						return rerr
					}
					if eq {
						return TRUE
					}
				}
			}
		}
		return FALSE
	case *object.Set:
		key, rerr := evalHashKeyChecked(ctx, left)
		if rerr != nil {
			return rerr
		}
		return nativeBoolToBooleanObject(container.ContainsKeyed(key))
	case *object.FloatArray:
		if f, err := left.AsFloat(); err == nil {
			for _, v := range container.Data {
				if v == f {
					return TRUE
				}
			}
		}
		return FALSE
	case *object.Instance:
		if fn, ok := findDunderMethod(container, "__contains__"); ok {
			result := applyFunctionWithContext(ctx, fn, prependSelf(container, []object.Object{left}), object.Kwargs{}, container.Class.Env)
			if propagates(result) {
				return result
			}
			return nativeBoolToBooleanObject(isTruthy(result))
		}
		// No __contains__: fall back to iterating via __iter__, as Python
		// does. A generator is pulled only up to the first match.
		if container.Class == generatorClass {
			it := generatorIterator(ctx, container, env)
			for {
				e, more := it.Next()
				if !more {
					return FALSE
				}
				if propagates(e) {
					return e
				}
				eq, rerr := searchEqual(ctx, e, left, env)
				if rerr != nil {
					return rerr
				}
				if eq {
					return TRUE
				}
			}
		}
		elems, ok, rerr := iterableToSliceChecked(ctx, container, env)
		if rerr != nil {
			return rerr
		}
		if !ok {
			return errors.NewTypeError("iterable", right.Type().String())
		}
		for _, e := range elems {
			eq, rerr := searchEqual(ctx, e, left, env)
			if rerr != nil {
				return rerr
			}
			if eq {
				return TRUE
			}
		}
		return FALSE
	case *object.Class:
		// Membership on an enum class: member in Color.
		if container.IsEnum {
			for _, m := range container.EnumMembers {
				if m == left {
					return TRUE
				}
				if member, ok := m.(*object.Instance); ok {
					if mv, has := member.GetField("value"); has && mv.Inspect() == left.Inspect() {
						return TRUE
					}
				}
			}
			return FALSE
		}
		return errors.NewTypeError("iterable", right.Type().String())
	case *object.Iterator:
		if _, _, _, isRange := container.RangeObject(); isRange {
			switch v := left.(type) {
			case *object.Integer:
				return nativeBoolToBooleanObject(container.RangeContains(v.IntValue()))
			case *object.Boolean:
				return nativeBoolToBooleanObject(container.RangeContains(boolToInt64(v.BoolValue())))
			case *object.Float:
				f := v.FloatValue()
				return nativeBoolToBooleanObject(f == math.Trunc(f) && math.Abs(f) < 1<<62 && container.RangeContains(int64(f)))
			}
		}
		// Python consumes an iterator up to the first match.
		it := container.Iter()
		cc := newContextChecker(ctx)
		for {
			if err := cc.check(); err != nil {
				return err
			}
			e, ok := it.Next()
			if !ok {
				return FALSE
			}
			if propagates(e) {
				return e
			}
			eq, rerr := searchEqual(ctx, e, left, env)
			if rerr != nil {
				return rerr
			}
			if eq {
				return TRUE
			}
		}
	default:
		return errors.NewTypeError("iterable", right.Type().String())
	}
}

// evalIsOperator checks if two objects are the same instance (identity comparison)
func evalIsOperator(left, right object.Object) object.Object {
	// Special handling for None - there's only one None
	if left == NULL && right == NULL {
		return TRUE
	}
	if left == NULL || right == NULL {
		return FALSE
	}

	// Special handling for boolean singletons
	if left == TRUE && right == TRUE {
		return TRUE
	}
	if left == FALSE && right == FALSE {
		return TRUE
	}

	// Booleans: compare by value (like Python, True is always True)
	if l, ok := left.(*object.Boolean); ok {
		if r, ok := right.(*object.Boolean); ok {
			return nativeBoolToBooleanObject(l.BoolValue() == r.BoolValue())
		}
		return FALSE
	}

	// For immutable types like small integers and strings, Python caches them
	// so we check both pointer equality and value equality for these types
	switch l := left.(type) {
	case *object.Integer:
		if r, ok := right.(*object.Integer); ok {
			// Python caches small integers (-5 to 256)
			if l.IntValue() >= -5 && l.IntValue() <= 256 && l.IntValue() == r.IntValue() {
				return TRUE
			}
			// Otherwise check pointer equality
			return nativeBoolToBooleanObject(left == right)
		}
		return FALSE
	case *object.String:
		if r, ok := right.(*object.String); ok {
			// Python interns short strings
			if len(l.StringValue()) <= 20 && l.StringValue() == r.StringValue() {
				return TRUE
			}
			return nativeBoolToBooleanObject(left == right)
		}
		return FALSE
	}

	// For other types, check pointer equality
	return nativeBoolToBooleanObject(left == right)
}

// applyFinallyResult folds a finally block's outcome into the try statement's
// pending result. A return still overrides (kept as a ReturnValue marker so a
// later statement cannot replace it); an exception raised in finally replaces
// the in-flight one (Python semantics); break and continue propagate rather
// than being silently dropped. A finally that ends normally changes nothing.
func applyFinallyResult(result, finallyResult object.Object) object.Object {
	if finallyResult == nil {
		return result
	}
	switch finallyResult.(type) {
	case *object.ReturnValue, *object.Exception, *object.Error, *object.Break, *object.Continue:
		return finallyResult
	default:
		return result
	}
}

// applyProtectedFinallyResult runs cleanup for exceptions that must not be
// caught or replaced: SystemExit and security refusals. Whatever the finally
// block does, the protected exception keeps propagating — letting a raise in
// finally replace it would give a handler the chance to swallow an exit or a
// security refusal.
// isProtected reports whether result must pass every except clause and
// __exit__ untouched: SystemExit and security refusals (a PermissionError made
// by errors.NewPermissionError; scripts may not swallow a policy refusal, but
// an operating-system PermissionError is caught as in Python), and the errors
// that end the run (timeout,
// cancellation, memory-limit stop), after which a handler would only let the
// script keep running.
func isProtected(result object.Object) bool {
	if exc, ok := result.(*object.Exception); ok {
		return exc.IsSystemExit() || exc.IsSecurityRefusal()
	}
	return errors.IsRunStop(result)
}

func applyProtectedFinallyResult(result, finallyResult object.Object) object.Object {
	return result
}

// exceptionConstructorNames lists the builtin exception constructors accepted
// by the bare `raise Name` form (Python instantiates the class with no
// arguments when the raise operand is not already an exception instance).
var exceptionConstructorNames = []string{
	"Exception", "ValueError", "TypeError", "NameError", "ImportError",
	"StopIteration", "RuntimeError", "ZeroDivisionError", "IndexError",
	"KeyError", "AttributeError", "OSError",
}

// isExceptionConstructorName reports whether name is a builtin exception
// constructor accepted by the bare `raise Name` form.
func isExceptionConstructorName(name string) bool {
	for _, n := range exceptionConstructorNames {
		if n == name {
			return true
		}
	}
	return false
}

// isRaised reports whether obj is an exception that is actively propagating and
// must unwind the call stack. A constructed or caught exception value
// (ex.Raised == false) is NOT raised — it is an ordinary value. Internal
// *object.Error values always propagate and are handled separately by
// object.IsError. Use isRaised at expression-level guards (call arguments,
// operands, list/tuple/dict elements) where a bare exception may legitimately
// be a value rather than a propagating raise.
func isRaised(obj object.Object) bool {
	ex, ok := obj.(*object.Exception)
	return ok && ex.Raised
}

// propagates reports whether obj must be handed straight back to the caller:
// an internal error or a raised exception.
func propagates(obj object.Object) bool {
	return object.IsError(obj) || isRaised(obj)
}

// markRaised flags an exception as actively propagating and returns it. Safe to
// call on any object; non-exceptions are returned unchanged.
func markRaised(obj object.Object) object.Object {
	if ex, ok := obj.(*object.Exception); ok {
		ex.Raised = true
	}
	return obj
}

// isPropagatedError reports whether the slice returned by evalCompiledCallArgs
// or evalCompiledExpressions is the one-element sentinel those helpers return
// when evaluating a sub-expression produced a propagating value: an internal
// *object.Error or a raised *object.Exception. Callers use it to propagate that
// value instead of treating it as a real argument/element.
func isPropagatedError(vals []object.Object) bool {
	return len(vals) == 1 && (object.IsError(vals[0]) || isRaised(vals[0]))
}

// matchesExceptionType checks if an exception matches the specified exception type
// Supports: Exception (catches all), specific types (ValueError, TypeError, etc.),
// and dotted names (requests.HTTPError)
// errorExceptionType determines which Python exception type an *object.Error
// should be matched as by an except clause.
//
// Errors tagged at the point they were raised (see errors.NewZeroDivisionError)
// carry their type explicitly and are used as-is. Everything else falls back to
// inferring a type from the message text. That inference is a legacy heuristic:
// it only exists for errors that have not been tagged yet, and the right way to
// classify a new error is to set Error.ExceptionType where it is created rather
// than to add another pattern here. Anything unclassified is reported as a plain
// Exception, which `except Exception:` still catches.
func errorExceptionType(err *object.Error) string {
	if err.ExceptionType != "" {
		return err.ExceptionType
	}
	msg := err.Message
	switch {
	case strings.HasPrefix(msg, "type error:"), strings.Contains(msg, "type mismatch"):
		return object.ExceptionTypeTypeError
	case strings.Contains(msg, "value error"), strings.Contains(msg, "invalid value"):
		return object.ExceptionTypeValueError
	case strings.Contains(msg, "identifier not found"),
		strings.Contains(msg, "name") && strings.Contains(msg, "not defined"):
		return object.ExceptionTypeNameError
	case strings.HasPrefix(msg, errors.ErrImportError):
		return object.ExceptionTypeImportError
	}
	return object.ExceptionTypeException
}

func matchesExceptionType(ctx context.Context, exception object.Object, exceptTypeExpr ast.Expression, env *object.Environment) bool {
	// Get the exception type string
	var exceptionType string
	var chain []string
	if exc, ok := exception.(*object.Exception); ok {
		exceptionType = exc.ExceptionType
		if exceptionType == "" {
			exceptionType = "Exception" // Default to Exception if not set
		}
		chain = exc.TypeChain
	} else if _, ok := exception.(*object.Error); ok {
		// Errors are treated as generic exceptions
		exceptionType = "Exception"
	} else {
		return false
	}

	return matchesExceptionTypeExpr(ctx, exceptionType, exceptTypeExpr, env, chain)
}

// evalExceptTypeSideEffects evaluates the parts of an except-type expression
// that are not plain names or dotted names (which are matched structurally),
// so that a raise from e.g. `except (boom(), ValueError):` propagates. Returns
// the raised exception / internal error if one occurred, otherwise nil.
func evalExceptTypeSideEffects(ctx context.Context, expr ast.Expression, env *object.Environment) object.Object {
	switch e := expr.(type) {
	case *ast.Identifier:
		return nil // a bare name is matched structurally, not evaluated
	case *ast.IndexExpression:
		return nil // dotted name (requests.HTTPError) matched structurally
	case *ast.TupleLiteral:
		for _, elem := range e.Elements {
			if raised := evalExceptTypeSideEffects(ctx, elem, env); raised != nil {
				return raised
			}
		}
		return nil
	case *ast.ListLiteral:
		for _, elem := range e.Elements {
			if raised := evalExceptTypeSideEffects(ctx, elem, env); raised != nil {
				return raised
			}
		}
		return nil
	default:
		// Any other expression (a call, operator, etc.) is evaluated for its
		// side effects; only a raise or internal error is propagated. Such
		// except types are rare, so the expression is compiled on the spot.
		result := compileExpr(expr)(ctx, env)
		if propagates(result) {
			return result
		}
		return nil
	}
}

func matchesExceptionTypeExpr(ctx context.Context, exceptionType string, exceptTypeExpr ast.Expression, env *object.Environment, chain []string) bool {
	switch expr := exceptTypeExpr.(type) {
	case *ast.Identifier:
		// A name bound to an exception type or a tuple of them (E = KeyError,
		// errs = (KeyError, IndexError)) matches what it holds; other names
		// match by name.
		if env != nil {
			if val, ok := env.Get(expr.Value()); ok {
				if matched, isType := matchesExceptionValue(exceptionType, val, chain); isType {
					return matched
				}
			}
		}
		return matchesNamedExceptionTypeChain(exceptionType, expr.Value(), chain)
	case *ast.IndexExpression:
		// A dotted name (re.error, json.JSONDecodeError) or a subscript
		// (types[1]) matches the exception class it evaluates to. A dotted
		// name that is not one (requests.HTTPError is a name) matches on its
		// last component.
		if env != nil {
			if val := evalExceptTypeIndex(ctx, expr, env); val != nil && !propagates(val) {
				if matched, isType := matchesExceptionValue(exceptionType, val, chain); isType {
					return matched
				}
			}
		}
		dotted := buildDottedName(expr)
		parts := strings.Split(dotted, ".")
		return matchesNamedExceptionTypeChain(exceptionType, parts[len(parts)-1], chain)
	case *ast.TupleLiteral:
		for _, elem := range expr.Elements {
			if matchesExceptionTypeExpr(ctx, exceptionType, elem, env, chain) {
				return true
			}
		}
		return false
	case *ast.ListLiteral:
		for _, elem := range expr.Elements {
			if matchesExceptionTypeExpr(ctx, exceptionType, elem, env, chain) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// evalExceptTypeIndex evaluates an except type written as a dotted name or
// subscript, compiling its parts once (they are cached on the node).
func evalExceptTypeIndex(ctx context.Context, expr *ast.IndexExpression, env *object.Environment) object.Object {
	slots := expr.TargetSlots()
	left := cachedExpr(&slots.Left, expr.Left)(ctx, env)
	if propagates(left) {
		return left
	}
	index := cachedExpr(&slots.Index, expr.Index)(ctx, env)
	if propagates(index) {
		return index
	}
	return evalIndexExpression(ctx, left, index, expr.IsDotAccess)
}

// matchesExceptionValue matches an exception against a value used as an
// except type: an exception type, or a tuple of them. isType is false when
// val is neither.
func matchesExceptionValue(exceptionType string, val object.Object, chain []string) (matched, isType bool) {
	switch v := val.(type) {
	case *object.Builtin:
		name, ok := exceptionClassName(v)
		return ok && matchesNamedExceptionTypeChain(exceptionType, name, chain), ok
	case *object.Class:
		// A user exception class: its raised exceptions carry its name in
		// their type chain.
		if exceptionNameOf(v) == "" {
			return false, false
		}
		return matchesNamedExceptionTypeChain(exceptionType, v.Name, chain), true

	case *object.Tuple:
		for _, elem := range v.Elements {
			m, ok := matchesExceptionValue(exceptionType, elem, chain)
			if !ok {
				return false, false
			}
			if m {
				matched = true
			}
		}
		return matched, true
	}
	return false, false
}

// exceptionParents gives the parent of each built-in exception type that has
// one besides Exception, so except clauses and isinstance() follow Python's
// hierarchy (except LookupError catches KeyError).
var exceptionParents = map[string]string{
	object.ExceptionTypeKeyError:          "LookupError",
	object.ExceptionTypeIndexError:        "LookupError",
	object.ExceptionTypeZeroDivisionError: "ArithmeticError",
	"OverflowError":                       "ArithmeticError",
	"FileNotFoundError":                   "OSError",
	"FileExistsError":                     "OSError",
	"IsADirectoryError":                   "OSError",
	"NotADirectoryError":                  "OSError",
	"PermissionError":                     "OSError",
	"TimeoutError":                        "OSError",
	"ConnectionError":                     "OSError",
	"ModuleNotFoundError":                 "ImportError",
	"RecursionError":                      "RuntimeError",
	"NotImplementedError":                 "RuntimeError",
	"UnicodeError":                        "ValueError",
	"UnicodeEncodeError":                  "UnicodeError",
	"UnicodeDecodeError":                  "UnicodeError",
	"IndentationError":                    "SyntaxError",
	"FrozenInstanceError":                 "AttributeError",
	"UnboundLocalError":                   "NameError",
	"JSONDecodeError":                     "ValueError",
	"StatisticsError":                     "ValueError",
	"InvalidOperation":                    "ArithmeticError",
	"DivisionByZero":                      "ZeroDivisionError",
}

// matchesNamedExceptionTypeChain reports whether an exception of type
// exceptionType is caught by "except expectedType", following the built-in
// hierarchy and a user exception class's TypeChain: except ValueError must
// catch an exception raised as class MyError(ValueError).
func matchesNamedExceptionTypeChain(exceptionType, expectedType string, chain []string) bool {
	switch expectedType {
	case "BaseException":
		return true
	case "Exception":
		// Everything but a raised BaseException itself and GeneratorExit
		// (which close() raises in a generator) derives from Exception.
		return exceptionType != "BaseException" && exceptionType != exceptionTypeGeneratorExit
	}
	for t := exceptionType; t != ""; t = exceptionParents[t] {
		if t == expectedType {
			return true
		}
	}
	for _, c := range chain {
		for t := c; t != ""; t = exceptionParents[t] {
			if t == expectedType {
				return true
			}
		}
	}
	return false
}

// buildDottedName constructs a dotted name from nested IndexExpression nodes
// e.g., requests.HTTPError becomes "requests.HTTPError"
func buildDottedName(expr *ast.IndexExpression) string {
	parts := []string{}

	// Walk the chain of index expressions
	current := ast.Expression(expr)
	for {
		if idx, ok := current.(*ast.IndexExpression); ok {
			// Get the rightmost part
			if str, ok := idx.Index.(*ast.StringLiteral); ok {
				parts = append([]string{str.Value}, parts...)
			}
			current = idx.Left
		} else if ident, ok := current.(*ast.Identifier); ok {
			// Base identifier
			parts = append([]string{ident.Value()}, parts...)
			break
		} else {
			break
		}
	}

	return strings.Join(parts, ".")
}

// assignmentExceptionError wraps an object.Exception so it can travel through
// the Go error interface returned by assignToExpression.
type assignmentExceptionError struct{ ex *object.Exception }

func (e *assignmentExceptionError) Error() string { return e.ex.Message }

func raisedAssignmentError(exceptionType, message string) error {
	return &assignmentExceptionError{
		ex: &object.Exception{
			Message:       message,
			ExceptionType: exceptionType,
		},
	}
}

// hashKeyAssignError converts a propagating object produced while hashing an
// assignment/del target key (a raised exception or internal error from
// evalHashKeyChecked) into the Go error that assignToExpression and
// deleteFromExpression return, preserving exception type information.
func hashKeyAssignError(rerr object.Object) error {
	return objectToAssignError(rerr)
}

// objectError carries an *object.Error through the Go error returned by
// assignToExpression and deleteFromExpression unchanged, so its exception
// type, position and run-stop status reach the script as they were.
type objectError struct{ err *object.Error }

func (e *objectError) Error() string { return e.err.Message }

// objectToAssignError converts a propagating object (a raised exception or
// an internal error) into the Go error assignToExpression and
// deleteFromExpression return, keeping its exception type.
func objectToAssignError(obj object.Object) error {
	switch o := obj.(type) {
	case *object.Exception:
		return &assignmentExceptionError{ex: o}
	case *object.Error:
		return &objectError{err: o}
	}
	return fmt.Errorf("assignment error")
}

func evalSliceObjectWithContext(ctx context.Context, node *ast.SliceExpression, env *object.Environment) (*object.Slice, object.Object) {
	sliceObj := &object.Slice{}

	if node.Start != nil {
		startObj := cachedExpr(&node.TargetSlots().Start, node.Start)(ctx, env)
		if propagates(startObj) {
			return nil, startObj
		}
		start, has, err := sliceBound(startObj)
		if err != nil {
			return nil, err
		}
		if has {
			sliceObj.Start = object.NewInteger(start)
		}
	}

	if node.End != nil {
		endObj := cachedExpr(&node.TargetSlots().End, node.End)(ctx, env)
		if propagates(endObj) {
			return nil, endObj
		}
		end, has, err := sliceBound(endObj)
		if err != nil {
			return nil, err
		}
		if has {
			sliceObj.End = object.NewInteger(end)
		}
	}

	if node.GetStep() != nil {
		stepObj := cachedExpr(&node.TargetSlots().Step, node.GetStep())(ctx, env)
		if propagates(stepObj) {
			return nil, stepObj
		}
		step, has, err := sliceBound(stepObj)
		if err != nil {
			return nil, err
		}
		if has {
			if step == 0 {
				return nil, sliceStepZeroError()
			}
			sliceObj.Step = object.NewInteger(step)
		}
	}

	return sliceObj, nil
}

func sliceDeleteIndices(length, start, end, step int64, hasStart, hasEnd, hasStep bool) []int64 {
	if !hasStep {
		step = 1
	}

	indices := []int64{}

	if step < 0 {
		if !hasStart {
			start = length - 1
		} else if start < 0 {
			start = length + start
		}
		if !hasEnd {
			end = -1
		} else if end < 0 {
			end = length + end
		}

		if start >= length {
			start = length - 1
		}
		if start < 0 {
			start = -1
		}
		if end >= length {
			end = length - 1
		}

		for i := start; i > end; i += step {
			if i >= 0 && i < length {
				indices = append(indices, i)
			}
		}
		return indices
	}

	if !hasStart {
		start = 0
	} else if start < 0 {
		start = length + start
		if start < 0 {
			start = 0
		}
	}
	if !hasEnd {
		end = length
	} else if end < 0 {
		end = length + end
		if end < 0 {
			end = 0
		}
	}

	if start < 0 {
		start = 0
	}
	if end > length {
		end = length
	}
	if start > end {
		start = end
	}

	for i := start; i < end; i += step {
		indices = append(indices, i)
	}

	return indices
}

func deleteListIndices(listObj *object.List, indices []int64) {
	if len(indices) == 0 {
		return
	}

	toDelete := make(map[int64]struct{}, len(indices))
	for _, idx := range indices {
		toDelete[idx] = struct{}{}
	}

	newElements := make([]object.Object, 0, len(listObj.Elements)-len(toDelete))
	for i, elem := range listObj.Elements {
		if _, shouldDelete := toDelete[int64(i)]; shouldDelete {
			continue
		}
		newElements = append(newElements, elem)
	}
	listObj.Elements = newElements
}

func deleteFromExpression(ctx context.Context, expr ast.Expression, env *object.Environment) error {
	switch target := expr.(type) {
	case *ast.Identifier:
		if _, ok := env.Get(target.Value()); !ok {
			return &objectError{err: errors.NewIdentifierError(target.Value())}
		}
		env.Delete(target.Value())
		return nil
	case *ast.IndexExpression:
		obj := cachedExpr(&target.TargetSlots().Left, target.Left)(ctx, env)
		if object.IsError(obj) {
			return &objectError{err: obj.(*object.Error)}
		}
		if isRaised(obj) {
			return &assignmentExceptionError{ex: obj.(*object.Exception)}
		}

		index := cachedExpr(&target.TargetSlots().Index, target.Index)(ctx, env)
		if object.IsError(index) {
			return &objectError{err: index.(*object.Error)}
		}
		if isRaised(index) {
			return &assignmentExceptionError{ex: index.(*object.Exception)}
		}

		switch o := obj.(type) {
		case *object.List:
			var i int64
			switch idx := index.(type) {
			case *object.Integer:
				i = idx.IntValue()
			case *object.Boolean:
				i = boolToInt64(idx.BoolValue())
			default:
				return raisedAssignmentError(object.ExceptionTypeTypeError,
					fmt.Sprintf("list indices must be integers or slices, not %s", getTypeName(index)))
			}
			length := int64(len(o.Elements))
			if i < 0 {
				i += length
			}
			if i < 0 || i >= length {
				return raisedAssignmentError(object.ExceptionTypeIndexError, "list assignment index out of range")
			}
			o.Elements = append(o.Elements[:i], o.Elements[i+1:]...)
			return nil
		case *object.Dict:
			key, rerr := evalHashKeyChecked(ctx, index)
			if rerr != nil {
				return hashKeyAssignError(rerr)
			}
			if _, ok := o.Lookup(key); !ok {
				return &assignmentExceptionError{ex: object.NewKeyError(index, object.ValueRepr(index))}
			}
			o.Delete(key)
			return nil
		case *object.Instance:
			if !target.IsDotAccess {
				if delitem, ok := o.Class.Methods["__delitem__"]; ok {
					result := applyFunctionWithContext(ctx, delitem, []object.Object{obj, index}, object.Kwargs{}, nil)
					if object.IsError(result) {
						return &objectError{err: result.(*object.Error)}
					}
					if isRaised(result) {
						return &assignmentExceptionError{ex: result.(*object.Exception)}
					}
					return nil
				}
				return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object does not support item deletion", getTypeName(obj)))
			}
			key, ok := index.(*object.String)
			if !ok {
				return raisedAssignmentError(object.ExceptionTypeTypeError, "attribute name must be string")
			}
			if delattr, ok := o.Class.LookupMember("__delattr__"); ok {
				result := applyFunctionWithContext(ctx, delattr, []object.Object{obj, key}, object.Kwargs{}, nil)
				if object.IsError(result) {
					return &objectError{err: result.(*object.Error)}
				}
				if isRaised(result) {
					return &assignmentExceptionError{ex: result.(*object.Exception)}
				}
				return nil
			}
			if _, exists := o.GetField(key.StringValue()); exists {
				o.DeleteField(key.StringValue())
				o.InvalidateBoundMethod(key.StringValue())
				return nil
			}
			if findPropertyInClass(key.StringValue(), o.Class) != nil {
				return raisedAssignmentError(object.ExceptionTypeAttributeError, fmt.Sprintf("can't delete attribute '%s'", key.StringValue()))
			}
			return &assignmentExceptionError{ex: attributeError(o, key.StringValue()).(*object.Exception)}
		case *object.Class:
			key, ok := index.(*object.String)
			if !ok {
				return raisedAssignmentError(object.ExceptionTypeTypeError, "attribute name must be string")
			}
			if !o.Mutable {
				return immutableTypeError(key.StringValue(), o.Name)
			}
			if _, exists := o.Methods[key.StringValue()]; !exists {
				return &assignmentExceptionError{ex: attributeError(o, key.StringValue()).(*object.Exception)}
			}
			delete(o.Methods, key.StringValue())
			o.InvalidateLookupCache()
			return nil
		default:
			return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object doesn't support item deletion", getTypeName(obj)))
		}
	case *ast.SliceExpression:
		obj := cachedExpr(&target.TargetSlots().Left, target.Left)(ctx, env)
		if object.IsError(obj) {
			return &objectError{err: obj.(*object.Error)}
		}
		if isRaised(obj) {
			return &assignmentExceptionError{ex: obj.(*object.Exception)}
		}

		sliceObj, errObj := evalSliceObjectWithContext(ctx, target, env)
		if errObj != nil {
			if exc, ok := errObj.(*object.Exception); ok {
				return &assignmentExceptionError{ex: exc}
			}
			return objectToAssignError(errObj)
		}

		switch o := obj.(type) {
		case *object.List:
			var start, end, step int64
			hasStart := sliceObj.Start != nil
			hasEnd := sliceObj.End != nil
			hasStep := sliceObj.Step != nil
			if hasStart {
				start = sliceObj.Start.IntValue()
			}
			if hasEnd {
				end = sliceObj.End.IntValue()
			}
			if hasStep {
				step = sliceObj.Step.IntValue()
			}
			deleteListIndices(o, sliceDeleteIndices(int64(len(o.Elements)), start, end, step, hasStart, hasEnd, hasStep))
			return nil
		case *object.Instance:
			if delitem, ok := o.Class.Methods["__delitem__"]; ok {
				result := applyFunctionWithContext(ctx, delitem, []object.Object{obj, sliceObj}, object.Kwargs{}, nil)
				if object.IsError(result) {
					return &objectError{err: result.(*object.Error)}
				}
				if isRaised(result) {
					return &assignmentExceptionError{ex: result.(*object.Exception)}
				}
				return nil
			}
			return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object does not support item deletion", getTypeName(obj)))
		default:
			return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object does not support item deletion", getTypeName(obj)))
		}
	default:
		return raisedAssignmentError("SyntaxError", "cannot delete expression")
	}
}

// assignToSliceExpression implements slice assignment: l[start:end] =
// values splices the list (length may change), and stepped slices replace
// element-by-element with a length match required, as in Python.
func assignToSliceExpression(ctx context.Context, target *ast.SliceExpression, value object.Object, env *object.Environment) error {
	obj := fixErrorPos(ctx, cachedExpr(&target.TargetSlots().Left, target.Left)(ctx, env), target.Left.Line())
	if object.IsError(obj) {
		return &objectError{err: obj.(*object.Error)}
	}
	if isRaised(obj) {
		return &assignmentExceptionError{ex: obj.(*object.Exception)}
	}

	sliceObj, errObj := evalSliceObjectWithContext(ctx, target, env)
	if errObj != nil {
		if exc, ok := errObj.(*object.Exception); ok {
			return &assignmentExceptionError{ex: exc}
		}
		return objectToAssignError(errObj)
	}

	// An instance's __setitem__ gets the value as given.
	if o, ok := obj.(*object.Instance); ok {
		if setitem, ok := o.Class.Methods["__setitem__"]; ok {
			result := applyFunctionWithContext(ctx, setitem, []object.Object{obj, sliceObj, value}, object.Kwargs{}, nil)
			if object.IsError(result) {
				return &objectError{err: result.(*object.Error)}
			}
			if isRaised(result) {
				return &assignmentExceptionError{ex: result.(*object.Exception)}
			}
			return nil
		}
		return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object does not support item assignment", getTypeName(obj)))
	}

	var values []object.Object
	switch v := value.(type) {
	case *object.List:
		values = v.Elements
	case *object.Tuple:
		values = v.Elements
	default:
		return raisedAssignmentError(object.ExceptionTypeTypeError, "can only assign an iterable")
	}

	switch o := obj.(type) {
	case *object.List:
		return assignListSlice(o, sliceObj, values)
	default:
		return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("'%s' object does not support item assignment", getTypeName(obj)))
	}
}

// assignListSlice splices values into a list at a slice, as l[a:b] = values.
func assignListSlice(o *object.List, sliceObj *object.Slice, values []object.Object) error {
	{
		var step int64 = 1
		hasStep := sliceObj.Step != nil
		if hasStep {
			step = sliceObj.Step.IntValue()
			if step == 0 {
				return raisedAssignmentError(object.ExceptionTypeValueError, "slice step cannot be zero")
			}
		}
		length := int64(len(o.Elements))
		if step == 1 {
			start, end := resolveListSliceBounds(length, sliceObj)
			merged := make([]object.Object, 0, length-int64(end-start)+int64(len(values)))
			merged = append(merged, o.Elements[:start]...)
			merged = append(merged, values...)
			merged = append(merged, o.Elements[end:]...)
			o.Elements = merged
			return nil
		}
		var rawStart, rawEnd int64
		if sliceObj.Start != nil {
			rawStart = sliceObj.Start.IntValue()
		}
		if sliceObj.End != nil {
			rawEnd = sliceObj.End.IntValue()
		}
		positions := sliceDeleteIndices(length, rawStart, rawEnd, step, sliceObj.Start != nil, sliceObj.End != nil, hasStep)
		if int64(len(values)) != int64(len(positions)) {
			return raisedAssignmentError(object.ExceptionTypeValueError,
				fmt.Sprintf("attempt to assign sequence of size %d to extended slice of size %d", len(values), len(positions)))
		}
		for i, pos := range positions {
			o.Elements[pos] = values[i]
		}
		return nil
	}
}

// resolveListSliceBounds clamps a step-1 slice's start/end against the list
// length the way Python does (used by slice assignment).
func resolveListSliceBounds(length int64, sliceObj *object.Slice) (int64, int64) {
	start, end := int64(0), length
	if sliceObj.Start != nil {
		start = sliceObj.Start.IntValue()
		if start < 0 {
			start += length
			if start < 0 {
				start = 0
			}
		}
	}
	if sliceObj.End != nil {
		end = sliceObj.End.IntValue()
		if end < 0 {
			end += length
			if end < 0 {
				end = 0
			}
		}
	}
	if end > length {
		end = length
	}
	if start > end {
		start = end
	}
	return start, end
}

func assignToExpression(ctx context.Context, expr ast.Expression, value object.Object, env *object.Environment) error {
	switch left := expr.(type) {
	case *ast.Identifier:
		// Fast path: use cached slot index with name validation.
		if cached := left.SlotCache.Load(); cached > 0 {
			if env.SetCachedSlot(int(cached-1), left.Value(), value) {
				return nil
			}
		}
		env.Set(left.Value(), value)
		// Cache the slot index for future writes.
		if left.SlotCache.Load() == 0 {
			if idx, ok := env.GetSlotIndex(left.Value()); ok {
				left.SlotCache.Store(int32(idx + 1))
			}
		}
		return nil
	case *ast.IndexExpression:
		if err := assignToNestedFloatArrayIndex(ctx, left, value, env); err != nil {
			if err == errNotNestedFloatArrayAssignment {
				// Fall through to regular assignment handling.
			} else {
				return err
			}
		} else {
			return nil
		}
		obj := fixErrorPos(ctx, cachedExpr(&left.TargetSlots().Left, left.Left)(ctx, env), left.Left.Line())
		if isRaised(obj) {
			return &assignmentExceptionError{ex: obj.(*object.Exception)}
		}
		if object.IsError(obj) {
			return &objectError{err: obj.(*object.Error)}
		}
		index := cachedExpr(&left.TargetSlots().Index, left.Index)(ctx, env)
		if isRaised(index) {
			return &assignmentExceptionError{ex: index.(*object.Exception)}
		}
		if object.IsError(index) {
			return &objectError{err: index.(*object.Error)}
		}
		return assignIndexValue(ctx, left.IsDotAccess, obj, index, value)
	case *ast.SliceExpression:
		return assignToSliceExpression(ctx, left, value, env)
	case *ast.TupleLiteral:
		return assignUnpackTargets(ctx, left.Elements, value, env)
	case *ast.ListLiteral:
		return assignUnpackTargets(ctx, left.Elements, value, env)
	default:
		return raisedAssignmentError("SyntaxError", "cannot assign to expression")
	}
}

// assignUnpackTargets destructures value into a tuple/list assignment target,
// recursing through assignToExpression so nested groups, indexes, slices and
// identifiers all bind as leaves, as in Python: (a, (b, c)) = (1, (2, 3)).
func assignUnpackTargets(ctx context.Context, targets []ast.Expression, value object.Object, env *object.Environment) error {
	var elements []object.Object
	switch v := value.(type) {
	case *object.List:
		elements = v.Elements
	case *object.Tuple:
		elements = v.Elements
	default:
		elems, ok, rerr := iterableToSliceChecked(ctx, value, env)
		if rerr != nil {
			return objectToAssignError(rerr)
		}
		if !ok {
			return raisedAssignmentError(object.ExceptionTypeTypeError,
				fmt.Sprintf("cannot unpack non-iterable %s object", getTypeName(value)))
		}
		elements = elems
	}
	// A starred target ((a, *rest) = ...) collects the surplus into a list.
	starIdx := -1
	for i, target := range targets {
		if _, ok := target.(*ast.StarredElement); ok {
			if starIdx >= 0 {
				return raisedAssignmentError(object.ExceptionTypeTypeError, "multiple starred expressions in assignment")
			}
			starIdx = i
		}
	}
	if starIdx >= 0 {
		after := len(targets) - starIdx - 1
		if len(elements) < starIdx+after {
			return raisedAssignmentError(object.ExceptionTypeValueError,
				fmt.Sprintf("not enough values to unpack (expected at least %d, got %d)", starIdx+after, len(elements)))
		}
		for i := 0; i < starIdx; i++ {
			if err := assignToExpression(ctx, targets[i], elements[i], env); err != nil {
				return err
			}
		}
		restEnd := len(elements) - after
		rest := make([]object.Object, restEnd-starIdx)
		copy(rest, elements[starIdx:restEnd])
		if err := assignToExpression(ctx, targets[starIdx].(*ast.StarredElement).Value, &object.List{Elements: rest}, env); err != nil {
			return err
		}
		for i := 0; i < after; i++ {
			if err := assignToExpression(ctx, targets[starIdx+1+i], elements[restEnd+i], env); err != nil {
				return err
			}
		}
		return nil
	}
	if len(elements) != len(targets) {
		if len(elements) > len(targets) {
			return raisedAssignmentError(object.ExceptionTypeValueError,
				fmt.Sprintf("too many values to unpack (expected %d, got %d)", len(targets), len(elements)))
		}
		return raisedAssignmentError(object.ExceptionTypeValueError,
			fmt.Sprintf("not enough values to unpack (expected %d, got %d)", len(targets), len(elements)))
	}
	for i, target := range targets {
		if err := assignToExpression(ctx, target, elements[i], env); err != nil {
			return err
		}
	}
	return nil
}

var errNotNestedFloatArrayAssignment = fmt.Errorf("not nested float_array assignment")

func assignToNestedFloatArrayIndex(ctx context.Context, expr *ast.IndexExpression, value object.Object, env *object.Environment) error {
	rowExpr, ok := expr.Left.(*ast.IndexExpression)
	if !ok {
		return errNotNestedFloatArrayAssignment
	}

	baseObj := fixErrorPos(ctx, cachedExpr(&rowExpr.TargetSlots().Left, rowExpr.Left)(ctx, env), rowExpr.Left.Line())
	if object.IsError(baseObj) {
		return &objectError{err: baseObj.(*object.Error)}
	}
	fa, ok := baseObj.(*object.FloatArray)
	if !ok || !fa.Is2D() {
		return errNotNestedFloatArrayAssignment
	}

	rowIndexObj := fixErrorPos(ctx, cachedExpr(&rowExpr.TargetSlots().Index, rowExpr.Index)(ctx, env), rowExpr.Index.Line())
	if object.IsError(rowIndexObj) {
		return &objectError{err: rowIndexObj.(*object.Error)}
	}
	rowIndex, ok := rowIndexObj.(*object.Integer)
	if !ok {
		return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array index must be integer")
	}

	colIndexObj := fixErrorPos(ctx, cachedExpr(&expr.TargetSlots().Index, expr.Index)(ctx, env), expr.Index.Line())
	if object.IsError(colIndexObj) {
		return &objectError{err: colIndexObj.(*object.Error)}
	}
	colIndex, ok := colIndexObj.(*object.Integer)
	if !ok {
		return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array index must be integer")
	}

	return assignNestedFloatArrayValue(fa, rowIndex, colIndex, value)
}

// assignNestedFloatArrayValue stores value at fa[row][col] of a 2-D float
// array from already-evaluated indices.
func assignNestedFloatArrayValue(fa *object.FloatArray, rowIndex, colIndex *object.Integer, value object.Object) error {
	row := rowIndex.IntValue()
	rows := int64(fa.Rows())
	if row < 0 {
		row += rows
	}
	if row < 0 || row >= rows {
		return raisedAssignmentError(object.ExceptionTypeIndexError, "float_array assignment index out of range")
	}

	col := colIndex.IntValue()
	cols := int64(fa.Cols())
	if col < 0 {
		col += cols
	}
	if col < 0 || col >= cols {
		return raisedAssignmentError(object.ExceptionTypeIndexError, "float_array assignment index out of range")
	}

	f, err := value.AsFloat()
	if err != nil {
		return raisedAssignmentError(object.ExceptionTypeTypeError, "float_array element must be a number")
	}
	fa.Data[int(row)*fa.Cols()+int(col)] = f
	return nil
}

// findPropertyInClass walks the class hierarchy looking for a Property descriptor.
func findPropertyInClass(name string, class *object.Class) *object.Property {
	if fn, ok := class.LookupMember(name); ok {
		if prop, ok := fn.(*object.Property); ok {
			return prop
		}
	}
	return nil
}

func setForVariables(variables []ast.Expression, value object.Object, env *object.Environment) error {
	if len(variables) == 1 {
		return setForVariable(variables[0], value, env)
	}
	return unpackForVariables(variables, value, env)
}

// unpackForVariables unpacks value into the targets, one item each; a
// single target in a group (for (a,) in ...) still unpacks.
func unpackForVariables(variables []ast.Expression, value object.Object, env *object.Environment) error {
	// Flat unpacking: a, b in ...
	var elements []object.Object
	switch v := value.(type) {
	case *object.Tuple:
		elements = v.Elements
	case *object.List:
		elements = v.Elements
	default:
		// Any other iterable unpacks per iteration too: for a, b in ["xy"].
		elems, ok := object.IterableToSlice(value)
		if !ok {
			return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("cannot unpack non-iterable %s object", getTypeName(value)))
		}
		elements = elems
	}

	if len(elements) > len(variables) {
		return raisedAssignmentError(object.ExceptionTypeValueError, fmt.Sprintf("too many values to unpack (expected %d, got %d)", len(variables), len(elements)))
	}
	if len(elements) < len(variables) {
		return raisedAssignmentError(object.ExceptionTypeValueError, fmt.Sprintf("not enough values to unpack (expected %d, got %d)", len(variables), len(elements)))
	}

	for i, varExpr := range variables {
		if err := setForVariable(varExpr, elements[i], env); err != nil {
			return err
		}
	}
	return nil
}

// setForTargets assigns a nested for-loop target group. Groups containing a
// starred name (for a, (b, *c) in ...) collect the surplus into a list; the
// plain flat case stays on the setForVariables hot path.
func setForTargets(variables []ast.Expression, value object.Object, env *object.Environment) error {
	for starIdx, varExpr := range variables {
		if _, ok := varExpr.(*ast.StarredElement); !ok {
			continue
		}
		var elements []object.Object
		switch v := value.(type) {
		case *object.Tuple:
			elements = v.Elements
		case *object.List:
			elements = v.Elements
		default:
			elems, ok := object.IterableToSlice(value)
			if !ok {
				return raisedAssignmentError(object.ExceptionTypeTypeError, fmt.Sprintf("cannot unpack non-iterable %s object", getTypeName(value)))
			}
			elements = elems
		}
		star := varExpr.(*ast.StarredElement)
		after := len(variables) - starIdx - 1
		if len(elements) < starIdx+after {
			return raisedAssignmentError(object.ExceptionTypeValueError, fmt.Sprintf("not enough values to unpack (expected at least %d, got %d)", starIdx+after, len(elements)))
		}
		for i := 0; i < starIdx; i++ {
			if err := setForVariable(variables[i], elements[i], env); err != nil {
				return err
			}
		}
		restEnd := len(elements) - after
		rest := make([]object.Object, restEnd-starIdx)
		copy(rest, elements[starIdx:restEnd])
		if err := setForVariable(star.Value, &object.List{Elements: rest}, env); err != nil {
			return err
		}
		for i := 0; i < after; i++ {
			if err := setForVariable(variables[starIdx+1+i], elements[restEnd+i], env); err != nil {
				return err
			}
		}
		return nil
	}
	return unpackForVariables(variables, value, env)
}

// setForVariable assigns a single for-loop target expression to a value.
// Supports identifiers and nested tuple/list unpacking, e.g. for a, (b, c) in ...
func setForVariable(varExpr ast.Expression, value object.Object, env *object.Environment) error {
	switch target := varExpr.(type) {
	case *ast.Identifier:
		setIdentifierFast(target, value, env)
		return nil
	case *ast.TupleLiteral:
		return setForTargets(target.Elements, value, env)
	case *ast.ListLiteral:
		return setForTargets(target.Elements, value, env)
	default:
		return raisedAssignmentError("SyntaxError", "for loop variables must be identifiers")
	}
}

func setIdentifierFast(target *ast.Identifier, value object.Object, env *object.Environment) {
	if cached := target.SlotCache.Load(); cached > 0 {
		if env.SetCachedSlot(int(cached-1), target.Value(), value) {
			return
		}
	}
	env.Set(target.Value(), value)
	if target.SlotCache.Load() == 0 {
		if idx, ok := env.GetSlotIndex(target.Value()); ok {
			target.SlotCache.Store(int32(idx + 1))
		}
	}
}

// acceptInstanceIterableFn is set in init() to break the initialization
// cycle between the builtins map and the evaluator (see evalTruthyFn).
var acceptInstanceIterableFn func(ctx context.Context, obj object.Object) (object.Object, object.Object)

// callIter calls an instance's __iter__ method fn and returns the iterator
// it gives: a native iterator, or a script iterator (an instance with
// __next__) wrapped as one. Anything else is Python's TypeError.
func callIter(ctx context.Context, inst *object.Instance, fn object.Object, env *object.Environment) (*object.Iterator, object.Object) {
	// A generator is its own iterator: resume it directly rather than
	// through __iter__ and a __next__ method call per element.
	if inst.Class == generatorClass {
		return generatorIterator(ctx, inst, env), nil
	}
	iterObj := applyFunctionWithContext(ctx, fn, prependSelf(inst, nil), object.Kwargs{}, env)
	if propagates(iterObj) {
		return nil, iterObj
	}
	switch it := iterObj.(type) {
	case *object.Iterator:
		return it, nil
	case *object.Instance:
		return instanceToIterator(ctx, it, env), nil
	}
	return nil, &object.Exception{
		Message:       fmt.Sprintf("iter() returned non-iterator of type '%s'", getTypeName(iterObj)),
		ExceptionType: object.ExceptionTypeTypeError,
		Raised:        true,
	}
}

// acceptInstanceIterable validates one enumerate/zip argument. Materialized
// builtin iterables and raw iterators pass through unchanged: the zip and
// enumerate iterators pull iterator inputs lazily (so infinite iterators such
// as itertools.cycle work, as in Python) and pass a yielded error or raised
// exception straight to the consumer. Class instances get __iter__ called
// now (a raise there surfaces at construction, like Python) and the
// resulting iterator is likewise pulled lazily. It returns (nil, nil) when
// the object is not an iterable type at all, so the caller reports its usual
// type error.
func acceptInstanceIterable(ctx context.Context, obj object.Object) (object.Object, object.Object) {
	switch o := obj.(type) {
	case *object.List, *object.Tuple, *object.String, *object.FloatArray, *object.Iterator,
		*object.Bytes, *object.Set, *object.Dict, *object.DictKeys, *object.DictValues, *object.DictItems:
		return obj, nil
	case *object.Instance:
		if fn, has := findIterMethod(o); has {
			env := GetEnvFromContext(ctx)
			iter, errObj := callIter(ctx, o, fn, env)
			if errObj != nil {
				return nil, errObj
			}
			return iter, nil
		}
		elems, ok, rerr := iterableToSliceChecked(ctx, obj, GetEnvFromContext(ctx))
		if rerr != nil {
			return nil, rerr
		}
		if !ok {
			return nil, nil
		}
		return &object.List{Elements: elems}, nil
	default:
		return nil, nil
	}
}

// iterableToSliceCheckedFn is set in init() to break the initialization
// cycle between the builtins map and the evaluator (see evalTruthyFn).
var iterableToSliceCheckedFn func(ctx context.Context, obj object.Object, env *object.Environment) ([]object.Object, bool, object.Object)

// iterableToSliceChecked materializes an iterable into a slice of elements for
// builtins that accept any iterable (list, tuple, sorted, map, ...). Class
// instances run the full iterator protocol exactly like a for-loop: __iter__
// must return an iterator, __next__ runs to StopIteration, and a raised
// exception or internal error (from the protocol itself or yielded as an
// element) propagates as the third return. Non-instance types defer to
// object.IterableToSlice; ok=false without a raise means "not iterable" and
// the caller reports its usual type error.
func iterableToSliceChecked(ctx context.Context, obj object.Object, env *object.Environment) ([]object.Object, bool, object.Object) {
	if iter, isIter := obj.(*object.Iterator); isIter {
		if iter.Infinite() {
			return nil, false, errors.NewInfiniteIteratorError()
		}
		// A raw iterator may yield raised exceptions or internal errors
		// (e.g. wrapped user iterators); check every element while pulling.
		// Context is checked periodically so an infinite user iterator stays
		// cancellable by timeout, like a for-loop over it would be.
		elements := []object.Object{}
		cc := newContextChecker(ctx)
		for {
			if err := cc.check(); err != nil {
				return nil, false, err
			}
			val, hasNext := iter.Next()
			if !hasNext {
				break
			}
			if propagates(val) {
				return nil, false, val
			}
			if errObj := appendElement(&elements, val); errObj != nil {
				return nil, false, errObj
			}
		}
		return elements, true, nil
	}
	inst, isInst := obj.(*object.Instance)
	if !isInst {
		// Strings and bytes expand to one object per character or byte, far
		// larger than the value itself, so check the expanded size first.
		switch v := obj.(type) {
		case *object.String:
			if errObj := checkElementCount(len(v.StringValue())); errObj != nil {
				return nil, false, errObj
			}
		case *object.Bytes:
			if errObj := checkElementCount(v.Len()); errObj != nil {
				return nil, false, errObj
			}
		}
		elems, ok := object.IterableToSlice(obj)
		return elems, ok, nil
	}
	if inst.Class == generatorClass {
		// A generator expression not yet started is collected in one loop.
		if st, ok := inst.NativeData.(*genState); ok && st.plan.drain != nil && !st.done && st.cursor == st.plan.start {
			elems, errObj := st.plan.drain(ctx, st)
			if errObj != nil {
				return nil, false, errObj
			}
			return elems, true, nil
		}
	}
	fn, has := findIterMethod(inst)
	if !has {
		return nil, false, nil
	}
	iter, errObj := callIter(ctx, inst, fn, env)
	if errObj != nil {
		return nil, false, errObj
	}
	elements := []object.Object{}
	cc := newContextChecker(ctx)
	for {
		if err := cc.check(); err != nil {
			return nil, false, err
		}
		val, hasNext := iter.Next()
		if !hasNext {
			break
		}
		if propagates(val) {
			return nil, false, val
		}
		if errObj := appendElement(&elements, val); errObj != nil {
			return nil, false, errObj
		}
	}
	return elements, true, nil
}

// instanceToIterator wraps an instance with __next__ as an object.Iterator.
//
// End-of-iteration is signalled ONLY by a StopIteration exception (or a nil
// result) → (nil, false). Any other raised exception or internal *object.Error
// from __next__ is a real failure and must propagate out of the for-loop, so it
// is yielded as the "next" element with ok=true; the loop driver detects the
// error/raise before binding and returns it. Previously these were mapped to
// end-of-iteration, which either looped forever (a raised value the body didn't
// consume) or silently ended the loop (an internal error such as a NameError).
func instanceToIterator(ctx context.Context, inst *object.Instance, env *object.Environment) *object.Iterator {
	return object.NewIterator(func() (object.Object, bool) {
		result := callDunderMethod(ctx, inst, "__next__", nil, env)
		if result == nil {
			return nil, false
		}
		// StopIteration signals normal end of iteration.
		if exc, ok := result.(*object.Exception); ok && exc.ExceptionType == object.ExceptionTypeStopIteration {
			return nil, false
		}
		// A raised exception or an internal error propagates: yield it so the
		// loop driver can detect and return it.
		if propagates(result) {
			return result, true
		}
		return result, true
	})
}

func iterateObject(ctx context.Context, obj object.Object, fn func(object.Object) object.Object) object.Object {
	switch o := obj.(type) {
	case *object.Class:
		// Enum classes iterate their members, in definition order.
		if !o.IsEnum {
			return errors.NewTypeError("iterable", obj.Type().String())
		}
		for _, m := range o.EnumMembers {
			if err := fn(m); err != nil {
				return err
			}
		}
	case *object.List:
		for _, el := range o.Elements {
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.Tuple:
		for _, el := range o.Elements {
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.Iterator:
		o = o.Iter()
		for {
			el, ok := o.Next()
			if !ok {
				break
			}
			// A user __next__ that raised (or errored) yields the exception as
			// the element; propagate it instead of feeding it to the body.
			if propagates(el) {
				return el
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.Dict:
		iter := o.CreateIterator()
		for {
			el, ok := iter.Next()
			if !ok {
				break
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.DictKeys:
		iter := o.CreateIterator()
		for {
			el, ok := iter.Next()
			if !ok {
				break
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.DictValues:
		iter := o.CreateIterator()
		for {
			el, ok := iter.Next()
			if !ok {
				break
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.DictItems:
		iter := o.CreateIterator()
		for {
			el, ok := iter.Next()
			if !ok {
				break
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.Set:
		iter := o.CreateIterator()
		for {
			el, ok := iter.Next()
			if !ok {
				break
			}
			if err := fn(el); err != nil {
				return err
			}
		}
	case *object.String:
		for _, ch := range o.StringValue() {
			if err := fn(object.NewRuneString(ch)); err != nil {
				return err
			}
		}
	case *object.Bytes:
		for _, b := range o.BytesValue() {
			if err := fn(object.NewInteger(int64(b))); err != nil {
				return err
			}
		}
	case *object.FloatArray:
		if o.Is2D() {
			rows := o.Rows()
			cols := o.Cols()
			for i := 0; i < rows; i++ {
				off := i * cols
				rowData := make([]float64, cols)
				copy(rowData, o.Data[off:off+cols])
				row := object.NewFloatArray1D(rowData)
				if err := fn(row); err != nil {
					return err
				}
			}
		} else {
			for _, v := range o.Data {
				if err := fn(object.NewFloat(v)); err != nil {
					return err
				}
			}
		}
	case *object.Instance:
		if iterFn, ok := findIterMethod(o); ok {
			iter, errObj := callIter(ctx, o, iterFn, nil)
			if errObj != nil {
				return errObj
			}
			for {
				el, ok := iter.Next()
				if !ok {
					break
				}
				// Propagate a raised exception / internal error yielded by a
				// user __next__ instead of feeding it to the body.
				if propagates(el) {
					return el
				}
				if err := fn(el); err != nil {
					return err
				}
			}
		} else {
			return errors.NewTypeError("iterable", obj.Type().String())
		}
	default:
		return errors.NewTypeError("iterable", obj.Type().String())
	}
	return nil
}

// checkFormatCode checks a format code and flags against the value's type,
// as Python's int, float and str __format__ do.
func checkFormatCode(obj object.Object, code rune, sign, align rune, zFlag, hasPrecision, grouping bool, groupSep string) object.Object {
	if grouping {
		// Python: ',' only with decimal codes; '_' also with b, o, x, X.
		bad := "bcoxXns"
		if groupSep == "_" {
			bad = "cns"
		}
		if code != 0 && strings.ContainsRune(bad, code) || code == 0 && obj.Type() == object.STRING_OBJ {
			c := code
			if c == 0 {
				c = 's'
			}
			return formatSpecError("Cannot specify '%s' with '%c'.", groupSep, c)
		}
	}
	var allowed string
	switch obj.(type) {
	case *object.Integer, *object.Boolean:
		allowed = "bcdoxXneEfFgG%"
		if zFlag {
			return formatSpecError("Negative zero coercion (z) not allowed in integer format specifier")
		}
		if hasPrecision && (code == 0 || strings.ContainsRune("bcdoxXn", code)) {
			return formatSpecError("Precision not allowed in integer format specifier")
		}
	case *object.Float:
		allowed = "neEfFgG%"
		if zFlag {
			return formatSpecError("Negative zero coercion (z) is not supported")
		}
	case *object.String:
		allowed = "s"
		if sign != 0 {
			return formatSpecError("Sign not allowed in string format specifier")
		}
		if align == '=' {
			return formatSpecError("'=' alignment not allowed in string format specifier")
		}
	default:
		return nil
	}
	if code != 0 && !strings.ContainsRune(allowed, code) {
		return formatSpecError("Unknown format code '%c' for object of type '%s'", code, getTypeName(obj))
	}
	return nil
}

func formatSpecError(format string, args ...any) object.Object {
	return &object.Exception{Message: fmt.Sprintf(format, args...), ExceptionType: object.ExceptionTypeValueError, Raised: true}
}

// formatWithSpec formats obj with spec as Python's format() does, raising
// ValueError for a malformed spec or a format code the value's type does not
// support.
func formatWithSpec(obj object.Object, spec string) (string, object.Object) {
	if spec == "" {
		switch v := obj.(type) {
		case *object.Integer:
			return strconv.FormatInt(v.IntValue(), 10), nil
		case *object.Float:
			return object.FloatStr(v.FloatValue()), nil
		}
		return obj.Inspect(), nil
	}

	// Parse the format spec:
	// [[fill]align][sign][z][#][0][width][grouping][.precision][type]
	// Types: b c d o x X n e E f F g G s %; align: < > ^ =; grouping: , _

	var fill rune = ' '
	var align rune
	var sign rune // '+', '-', or ' '
	var zero bool
	var width int
	var precision int = -1
	var grouping bool
	groupSep := ","
	var alt bool
	var typeChar byte

	n, i := len(spec), 0
	isAlign := func(c byte) bool { return c == '<' || c == '>' || c == '^' || c == '=' }
	// The fill may be any character, including a multi-byte one.
	if r, size := utf8.DecodeRuneInString(spec); size < n && isAlign(spec[size]) {
		fill, align, i = r, rune(spec[size]), size+1
	} else if isAlign(spec[0]) {
		align, i = rune(spec[0]), 1
	}

	// Sign (+, -, space)
	if i < n && (spec[i] == '+' || spec[i] == '-' || spec[i] == ' ') {
		sign = rune(spec[i])
		i++
	}

	zFlag := i < n && spec[i] == 'z'
	if zFlag {
		i++
	}

	// Alternate form: 0x/0o/0b prefixes
	if i < n && spec[i] == '#' {
		alt = true
		i++
	}

	// Zero padding
	if i < n && spec[i] == '0' && align == 0 {
		zero = true
		i++
	}

	// Width
	for i < n && spec[i] >= '0' && spec[i] <= '9' {
		width = width*10 + int(spec[i]-'0')
		if int64(width) > absoluteMaxBytes {
			return "", object.NewMemoryError("format width too large")
		}
		i++
	}
	if width > 0 {
		if errObj := checkWidth("formatted value", int64(width)); errObj != nil {
			return "", errObj
		}
	}

	// Grouping
	if i < n && (spec[i] == ',' || spec[i] == '_') {
		grouping = true
		groupSep = spec[i : i+1]
		i++
	}

	// Precision
	if i < n && spec[i] == '.' {
		i++
		precision = 0
		start := i
		for i < n && spec[i] >= '0' && spec[i] <= '9' {
			precision = precision*10 + int(spec[i]-'0')
			if int64(precision) > absoluteMaxBytes {
				return "", object.NewMemoryError("format precision too large")
			}
			i++
		}
		if precision > 0 {
			if errObj := checkWidth("formatted value", int64(precision)); errObj != nil {
				return "", errObj
			}
		}
		if i == start {
			return "", formatSpecError("Format specifier missing precision")
		}
	}

	// Type
	if i < n {
		code, size := utf8.DecodeRuneInString(spec[i:])
		if i+size < n {
			return "", formatSpecError("Invalid format specifier '%s' for object of type '%s'", spec, getTypeName(obj))
		}
		if errObj := checkFormatCode(obj, code, sign, align, zFlag, precision >= 0, grouping, groupSep); errObj != nil {
			return "", errObj
		}
		typeChar = spec[i]
	} else if errObj := checkFormatCode(obj, 0, sign, align, zFlag, precision >= 0, grouping, groupSep); errObj != nil {
		return "", errObj
	}

	// With any spec a bool formats as its int value (only format(True, "")
	// gives "True"), and 'n' is 'd' or 'g' (no locale grouping).
	if b, ok := obj.(*object.Boolean); ok {
		obj = object.NewInteger(0)
		if b.BoolValue() {
			obj = object.NewInteger(1)
		}
	}
	if typeChar == 'n' {
		typeChar = 'd'
		if obj.Type() == object.FLOAT_OBJ {
			typeChar = 'g'
		}
	}
	if typeChar == 'c' {
		if intVal, err := obj.AsInt(); err == nil {
			obj = object.NewString(string(rune(intVal)))
			typeChar = 's'
		}
	}
	if typeChar == 'x' || typeChar == 'X' || typeChar == 'o' || typeChar == 'b' {
		if intVal, err := obj.AsInt(); err == nil {
			sep := ""
			if grouping {
				sep = groupSep
			}
			return formatIntBase(intVal, typeChar, sign, alt, sep, zero, width, fill, align), nil
		}
	}

	// Format the value
	var formatted string
	effType := typeChar
	if fv, ok := obj.(*object.Float); ok && strings.IndexByte("fFeEgG%", typeChar) >= 0 {
		// inf and nan read as Python spells them (INF and NAN for the
		// upper-case types), not Go's +Inf and NaN.
		if v := fv.FloatValue(); math.IsInf(v, 0) || math.IsNaN(v) {
			formatted = applySign(nonFiniteStr(v, typeChar == 'F' || typeChar == 'E' || typeChar == 'G'), !(v < 0), sign)
			if typeChar == '%' {
				formatted += "%"
			}
			effType = 0xFF
		}
	}
	switch effType {
	case 0xFF:
	case 'd', 0:
		if typeChar == 0 && obj.Type() == object.FLOAT_OBJ {
			// No type char with float: use 'g' or precision
			if floatVal, ok := numericFloatValue(obj); ok {
				if precision >= 0 {
					formatted = pyFormatGeneral(floatVal, precision, false, alt, true)
				} else {
					formatted = object.FloatStr(floatVal)
				}
				formatted = applySign(formatted, floatVal >= 0, sign)
			} else {
				formatted = obj.Inspect()
			}
		} else if typeChar == 0 && obj.Type() == object.STRING_OBJ {
			// No type char with string: apply precision as truncation
			if s, err := obj.AsString(); err == nil {
				formatted = s
				if precision >= 0 {
					runes := []rune(formatted)
					if len(runes) > precision {
						formatted = string(runes[:precision])
					}
				}
			} else {
				formatted = obj.Inspect()
			}
		} else if intVal, err := obj.AsInt(); err == nil {
			if zero && width > 0 {
				// The sign counts toward the width: +06d on 42 is +00042.
				padWidth := width
				if intVal >= 0 && (sign == '+' || sign == ' ') {
					padWidth--
				}
				formatted = formatZeroPaddedInt(intVal, padWidth)
				formatted = applySign(formatted, intVal >= 0, sign)
			} else {
				formatted = strconv.FormatInt(intVal, 10)
				formatted = applySign(formatted, intVal >= 0, sign)
			}
		} else {
			formatted = obj.Inspect()
		}
	case 'f', 'F':
		if floatVal, ok := numericFloatValue(obj); ok {
			prec := 6
			if precision >= 0 {
				prec = precision
			}
			formatted = strconv.FormatFloat(floatVal, 'f', prec, 64)
			formatted = applySign(formatted, floatVal >= 0, sign)
		} else {
			formatted = obj.Inspect()
		}
	case 'e':
		if floatVal, ok := numericFloatValue(obj); ok {
			prec := 6
			if precision >= 0 {
				prec = precision
			}
			formatted = strconv.FormatFloat(floatVal, 'e', prec, 64)
			formatted = applySign(formatted, floatVal >= 0, sign)
		} else {
			formatted = obj.Inspect()
		}
	case 'E':
		if floatVal, ok := numericFloatValue(obj); ok {
			prec := 6
			if precision >= 0 {
				prec = precision
			}
			formatted = strings.ToUpper(strconv.FormatFloat(floatVal, 'e', prec, 64))
			formatted = applySign(formatted, floatVal >= 0, sign)
		} else {
			formatted = obj.Inspect()
		}
	case 'g', 'G':
		if floatVal, ok := numericFloatValue(obj); ok {
			prec := precision
			if prec < 0 {
				// Python's default of 6 significant digits.
				prec = 6
			}
			formatted = pyFormatGeneral(floatVal, prec, typeChar == 'G', alt, false)
			formatted = applySign(formatted, floatVal >= 0, sign)
		} else {
			formatted = obj.Inspect()
		}
	case 's':
		if s, err := obj.AsString(); err == nil {
			formatted = s
		} else {
			formatted = obj.Inspect()
		}
		if precision >= 0 {
			runes := []rune(formatted)
			if len(runes) > precision {
				formatted = string(runes[:precision])
			}
		}
	case '%':
		if floatVal, ok := numericFloatValue(obj); ok {
			prec := 6
			if precision >= 0 {
				prec = precision
			}
			formatted = strconv.FormatFloat(floatVal*100, 'f', prec, 64) + "%"
			formatted = applySign(formatted, floatVal >= 0, sign)
		} else {
			formatted = obj.Inspect()
		}
	default:
		formatted = obj.Inspect()
	}

	// Apply thousands grouping
	if grouping && (typeChar == 'd' || typeChar == 0) {
		if obj.Type() == object.FLOAT_OBJ {
			// Group the integer part and keep the fraction, like Python's
			// format(x, ",").
			if floatVal, ok := numericFloatValue(obj); ok {
				commaStr := formatWithCommas(int64(floatVal))
				frac := ""
				digits := object.FloatStr(math.Abs(floatVal))
				if idx := strings.IndexByte(digits, '.'); idx >= 0 {
					frac = digits[idx:]
				}
				commaStr = applySign(commaStr+frac, floatVal >= 0, sign)
				formatted = commaStr
			}
		} else if intVal, err := obj.AsInt(); err == nil {
			commaStr := formatWithCommas(intVal)
			commaStr = applySign(commaStr, intVal >= 0, sign)
			formatted = commaStr
		}
		if groupSep != "," {
			formatted = strings.ReplaceAll(formatted, ",", groupSep)
		}
	} else if grouping && (typeChar == 'f' || typeChar == 'F') {
		parts := strings.SplitN(formatted, ".", 2)
		if intVal, err := strconv.ParseInt(strings.TrimLeft(parts[0], "-"), 10, 64); err == nil {
			commaInt := formatWithCommas(intVal)
			if strings.HasPrefix(parts[0], "-") {
				commaInt = "-" + commaInt
			}
			if len(parts) == 2 {
				formatted = commaInt + "." + parts[1]
			} else {
				formatted = commaInt
			}
			if groupSep != "," {
				formatted = strings.ReplaceAll(formatted, ",", groupSep)
			}
		}
	}

	// Apply width and alignment (use rune-aware length for Unicode)
	if width > 0 && len([]rune(formatted)) < width {
		padding := width - len([]rune(formatted))
		switch align {
		case '<':
			formatted = formatted + strings.Repeat(string(fill), padding)
		case '=':
			// Padding goes between the sign and the digits: +   2.00.
			if len(formatted) > 0 && (formatted[0] == '+' || formatted[0] == '-' || formatted[0] == ' ') {
				formatted = formatted[:1] + strings.Repeat(string(fill), padding) + formatted[1:]
			} else {
				formatted = strings.Repeat(string(fill), padding) + formatted
			}
		case '>':
			formatted = strings.Repeat(string(fill), padding) + formatted
		case '^':
			left := padding / 2
			right := padding - left
			formatted = strings.Repeat(string(fill), left) + formatted + strings.Repeat(string(fill), right)
		default:
			// Default alignment: right for numbers, left for strings
			if zero {
				// Already handled in the type formatting above for integers/hex/oct/bin
				// For floats, apply zero padding (preserving sign)
				if obj.Type() == object.FLOAT_OBJ {
					if len(formatted) > 0 && (formatted[0] == '+' || formatted[0] == '-' || formatted[0] == ' ') {
						formatted = string(formatted[0]) + strings.Repeat("0", padding) + formatted[1:]
					} else {
						formatted = strings.Repeat("0", padding) + formatted
					}
				} else if obj.Type() == object.STRING_OBJ || typeChar == 's' {
					// A 0 flag on a string fills with zeros, left-aligned.
					formatted = formatted + strings.Repeat("0", padding)
				} else {
					formatted = strings.Repeat(" ", padding) + formatted
				}
			} else if obj.Type() == object.STRING_OBJ || typeChar == 's' {
				formatted = formatted + strings.Repeat(string(fill), padding)
			} else {
				formatted = strings.Repeat(string(fill), padding) + formatted
			}
		}
	}

	return formatted, nil
}

// applySign prepends a sign character to a formatted number string.
// sign: '+' always show sign, ' ' show space for positive, 0 means no sign prefix.
// The formatted string may already have a '-' prefix for negative numbers.
func applySign(formatted string, positive bool, sign rune) string {
	if !positive {
		return formatted // already has '-'
	}
	switch sign {
	case '+':
		return "+" + formatted
	case ' ':
		return " " + formatted
	}
	return formatted
}

// formatWithCommas formats an integer with thousands separators
func formatWithCommas(n int64) string {
	if n < 0 {
		return "-" + formatWithCommas(-n)
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}
	var result strings.Builder
	start := len(s) % 3
	if start > 0 {
		result.WriteString(s[:start])
	}
	for i := start; i < len(s); i += 3 {
		if i > 0 || start > 0 {
			result.WriteByte(',')
		}
		result.WriteString(s[i : i+3])
	}
	return result.String()
}

func formatZeroPaddedInt(n int64, width int) string {
	if width <= 0 {
		return strconv.FormatInt(n, 10)
	}
	if n < 0 {
		digits := strconv.FormatInt(-n, 10)
		if len(digits)+1 >= width {
			return "-" + digits
		}
		return "-" + strings.Repeat("0", width-len(digits)-1) + digits
	}
	digits := strconv.FormatInt(n, 10)
	if len(digits) >= width {
		return digits
	}
	return strings.Repeat("0", width-len(digits)) + digits
}

// formatIntBase formats n for the x, X, o and b codes as Python does: sign,
// then the 0x/0o/0b prefix when alt is set, then the digits, grouped in fours
// by sep ("_") when given. Zero padding and '=' alignment go between the
// prefix and the digits; other alignments pad the whole result.
func formatIntBase(n int64, code byte, sign rune, alt bool, sep string, zero bool, width int, fill rune, align rune) string {
	head := ""
	u := uint64(n)
	if n < 0 {
		head, u = "-", uint64(-n)
	} else if sign == '+' || sign == ' ' {
		head = string(sign)
	}
	if alt {
		head += "0" + string(code)
	}
	base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'b': 2}[code]
	digits := strconv.FormatUint(u, base)
	if code == 'X' {
		digits = strings.ToUpper(digits)
	}
	group := func(d string) string {
		if sep == "" {
			return d
		}
		var b strings.Builder
		for i, c := range d {
			if i > 0 && (len(d)-i)%4 == 0 {
				b.WriteString(sep)
			}
			b.WriteRune(c)
		}
		return b.String()
	}
	body := group(digits)
	if zero || align == '=' {
		pad := '0'
		if !zero {
			pad = fill
		}
		if pad == '0' && sep != "" {
			// Zero padding is grouped like the digits: find the fewest
			// digits d whose grouped length, d + (d-1)/4, fills the width.
			target := width - len(head)
			d := max(len(digits), target*4/5)
			for d+(d-1)/4 < target {
				d++
			}
			if d > len(digits) {
				digits = strings.Repeat("0", d-len(digits)) + digits
				body = group(digits)
			}
		} else if n := width - len(head) - len([]rune(body)); n > 0 {
			body = strings.Repeat(string(pad), n) + body
		}
		return head + body
	}
	return padFormatted(head+body, width, fill, align, false)
}

// padFormatted pads s to width with fill; numbers default to the right.
func padFormatted(s string, width int, fill rune, align rune, leftDefault bool) string {
	padding := width - len([]rune(s))
	if padding <= 0 {
		return s
	}
	switch {
	case align == '<' || (align == 0 && leftDefault):
		return s + strings.Repeat(string(fill), padding)
	case align == '^':
		left := padding / 2
		return strings.Repeat(string(fill), left) + s + strings.Repeat(string(fill), padding-left)
	}
	return strings.Repeat(string(fill), padding) + s
}

func matchPattern(ctx context.Context, subject object.Object, pattern ast.Expression, capturedVars map[string]object.Object, env *object.Environment) (object.Object, object.Object) {
	switch p := pattern.(type) {
	case *ast.OrPattern:
		for _, alt := range p.Patterns {
			matched, val := matchPattern(ctx, subject, alt, capturedVars, env)
			if propagates(matched) {
				return matched, NULL
			}
			if matched == TRUE {
				return TRUE, val
			}
		}
		return FALSE, NULL

	case *ast.AsPattern:
		matched, _ := matchPattern(ctx, subject, p.Pattern, capturedVars, env)
		if matched != TRUE {
			return matched, NULL
		}
		capturedVars[p.Name.Value()] = subject
		return TRUE, subject

	case *ast.Identifier:
		// Wildcard pattern
		if p.Value() == "_" {
			return TRUE, subject
		}

		// All other identifiers are capture variables (always match)
		// Bind the captured value to the identifier name
		capturedVars[p.Value()] = subject
		return TRUE, subject

	case *ast.CallExpression:
		return matchClassPattern(ctx, subject, p, capturedVars, env)

	case *ast.IntegerLiteral:
		switch s := subject.(type) {
		case *object.Integer:
			if s.IntValue() == p.Value {
				return TRUE, subject
			}
		case *object.Float, *object.Boolean, *object.Instance:
			// Literal patterns compare with ==: case 1 matches 1.0, True
			// and an IntEnum member.
			return matchValue(ctx, subject, object.NewInteger(p.Value), env)
		}
		return FALSE, NULL

	case *ast.FloatLiteral:
		switch s := subject.(type) {
		case *object.Float:
			if s.FloatValue() == p.Value {
				return TRUE, subject
			}
		case *object.Integer, *object.Boolean, *object.Instance:
			return matchValue(ctx, subject, object.NewFloat(p.Value), env)
		}
		return FALSE, NULL

	case *ast.StringLiteral:
		switch s := subject.(type) {
		case *object.String:
			if s.StringValue() == p.Value {
				return TRUE, subject
			}
		case *object.Instance:
			// A str subclass such as a StrEnum member compares with ==.
			return matchValue(ctx, subject, object.NewString(p.Value), env)
		}
		return FALSE, NULL

	case *ast.BytesLiteral:
		return matchValue(ctx, subject, compileExpr(p)(ctx, env), env)

	case *ast.IndexExpression, *ast.PrefixExpression:
		// Value patterns: a dotted name (case Color.RED) or a negative
		// number, evaluated in the enclosing scope and compared with ==.
		if ix, ok := p.(*ast.IndexExpression); ok && !ix.IsDotAccess {
			break
		}
		val := compileExpr(p)(ctx, env)
		if propagates(val) {
			return val, NULL
		}
		return matchValue(ctx, subject, val, env)

	case *ast.Boolean:
		if boolObj, ok := subject.(*object.Boolean); ok {
			if boolObj.BoolValue() == p.Value {
				return TRUE, subject
			}
		}
		return FALSE, NULL

	case *ast.None:
		if subject == NULL {
			return TRUE, subject
		}
		return FALSE, NULL

	case *ast.DictLiteral:
		// Structural matching for dictionaries
		dictObj, ok := subject.(*object.Dict)
		if !ok {
			return FALSE, NULL
		}

		// Match all keys in pattern
		var matchedKeys []string // for a **rest capture
		for _, patternPair := range p.Pairs {
			if patternPair.Key == nil {
				// **rest: the remaining items, in a new dict.
				rest := object.NewDict()
				for canonical, pair := range dictObj.All() {
					if !slices.Contains(matchedKeys, canonical) {
						rest.Store(canonical, pair.Key, pair.Value)
					}
				}
				if ident, ok := patternPair.Value.(*ast.Identifier); ok && ident.Value() != "_" {
					capturedVars[ident.Value()] = rest
				}
				continue
			}
			// Mapping-pattern keys are value expressions evaluated at match
			// time in the enclosing scope (PEP 634), so variables are visible.
			// Mapping patterns are rare, so the key expression is compiled
			// on the spot rather than cached on the pattern node.
			keyObj := compileExpr(patternPair.Key)(ctx, env)
			if propagates(keyObj) {
				return keyObj, NULL
			}

			keyStr, rerr := evalHashKeyChecked(ctx, keyObj)
			if rerr != nil {
				return rerr, NULL
			}
			dictPair, exists := dictObj.Lookup(keyStr)
			if !exists {
				return FALSE, NULL
			}
			matchedKeys = append(matchedKeys, keyStr)

			// If pattern value is an identifier (not _), it's a capture variable
			if ident, ok := patternPair.Value.(*ast.Identifier); ok && ident.Value() != "_" {
				// Store the captured value
				capturedVars[ident.Value()] = dictPair.Value
			} else {
				// Otherwise, it must match exactly
				matched, _ := matchPattern(ctx, dictPair.Value, patternPair.Value, capturedVars, env)
				if propagates(matched) {
					return matched, NULL
				}
				if matched == FALSE {
					return FALSE, NULL
				}
			}
		}

		return TRUE, subject

	case *ast.ListLiteral:
		return matchSequencePattern(ctx, subject, p.Elements, capturedVars, env)

	case *ast.TupleLiteral:
		return matchSequencePattern(ctx, subject, p.Elements, capturedVars, env)
	}
	return &object.Error{Message: fmt.Sprintf("unsupported pattern type: %T", pattern)}, NULL
}

// matchValue matches a literal or value pattern: subject == value, with the
// == operator's semantics.
func matchValue(ctx context.Context, subject, value object.Object, env *object.Environment) (object.Object, object.Object) {
	res := evalInfixExpression(ctx, ast.OpEq, subject, value, env)
	if propagates(res) {
		return res, NULL
	}
	eq, errObj := evalTruthy(ctx, res, env)
	if errObj != nil {
		return errObj, NULL
	}
	if eq {
		return TRUE, subject
	}
	return FALSE, NULL
}

// matchSequencePattern matches [a, b] / (a, b) / a, *rest patterns against a
// list or tuple (strings, bytes and mappings are not sequences here, as in
// Python). One starred name collects the middle elements as a list.
func matchSequencePattern(ctx context.Context, subject object.Object, patterns []ast.Expression, capturedVars map[string]object.Object, env *object.Environment) (object.Object, object.Object) {
	var elements []object.Object
	switch s := subject.(type) {
	case *object.List:
		elements = s.Elements
	case *object.Tuple:
		elements = s.Elements
	default:
		return FALSE, NULL
	}
	star := -1
	for i, pat := range patterns {
		if _, ok := pat.(*ast.StarredElement); ok {
			if star >= 0 {
				return errors.NewSyntaxError("multiple starred names in sequence pattern"), NULL
			}
			star = i
		}
	}
	if star < 0 && len(elements) != len(patterns) || star >= 0 && len(elements) < len(patterns)-1 {
		return FALSE, NULL
	}
	for i, pat := range patterns {
		elem := object.Object(nil)
		switch {
		case star < 0 || i < star:
			elem = elements[i]
		case i == star:
			if ident, ok := pat.(*ast.StarredElement).Value.(*ast.Identifier); ok && ident.Value() != "_" {
				rest := elements[star : len(elements)-(len(patterns)-1-star)]
				capturedVars[ident.Value()] = &object.List{Elements: append([]object.Object(nil), rest...)}
			}
			continue
		default:
			elem = elements[len(elements)-(len(patterns)-i)]
		}
		matched, _ := matchPattern(ctx, elem, pat, capturedVars, env)
		if propagates(matched) {
			return matched, NULL
		}
		if matched == FALSE {
			return FALSE, NULL
		}
	}
	return TRUE, subject
}

// builtinSelfMatchTypes are the built-in types whose class pattern takes one
// positional sub-pattern matched against the subject itself: case int(n).
var builtinSelfMatchTypes = map[string]bool{
	"bool": true, "bytearray": true, "bytes": true, "dict": true, "float": true,
	"frozenset": true, "int": true, "list": true, "set": true, "str": true, "tuple": true,
}

// matchClassPattern matches Cls(), Cls(p1, p2) and Cls(attr=p): an isinstance
// check, then positional sub-patterns against the attributes the class's
// __match_args__ names (a dataclass's fields when it has none), and keyword
// sub-patterns against the named attributes. A missing attribute fails the
// match.
func matchClassPattern(ctx context.Context, subject object.Object, p *ast.CallExpression, capturedVars map[string]object.Object, env *object.Environment) (object.Object, object.Object) {
	if p.GetArgsUnpack() != nil || p.GetKwargsUnpack() != nil {
		return errors.NewSyntaxError("unpacking is not allowed in class patterns"), NULL
	}
	ident, _ := p.Function.(*ast.Identifier)
	var cls object.Object
	var isInst bool
	if ident != nil && builtinSelfMatchTypes[ident.Value()] {
		// Built-in type patterns (case int():) check the type by name
		// without resolving it, as before class patterns took
		// sub-patterns: a name lookup per case is the cost of a match.
		isInst = isinstanceOfTypeName(subject, ident.Value())
	} else {
		if ident != nil {
			cls = evalIdentifier(ident, env)
		} else {
			cls = compileExpr(p.Function)(ctx, env)
		}
		if propagates(cls) {
			return cls, NULL
		}
		c, isClass := cls.(*object.Class)
		if inst, ok := subject.(*object.Instance); ok && isClass {
			for k := inst.Class; k != nil && !isInst; k = k.BaseClass {
				isInst = k == c
			}
		} else {
			r := builtins["isinstance"].Fn(ctx, object.NewKwargs(nil), subject, cls)
			if propagates(r) {
				return errors.NewTypeErrorTagged("called match pattern must be a class"), NULL
			}
			isInst = r == TRUE
		}
	}
	if !isInst {
		return FALSE, NULL
	}

	if len(p.Arguments) > 0 {
		class, _ := cls.(*object.Class)
		if class == nil {
			ident, _ := p.Function.(*ast.Identifier)
			if ident == nil || !builtinSelfMatchTypes[ident.Value()] {
				return errors.NewTypeErrorTagged("%s() accepts 0 positional sub-patterns (%d given)", getTypeName(cls), len(p.Arguments)), NULL
			}
			if len(p.Arguments) > 1 {
				return errors.NewTypeErrorTagged("%s() accepts 1 positional sub-pattern (%d given)", ident.Value(), len(p.Arguments)), NULL
			}
			matched, _ := matchPattern(ctx, subject, p.Arguments[0], capturedVars, env)
			if matched != TRUE {
				return matched, NULL
			}
		} else {
			names, errObj := classMatchArgs(class)
			if errObj != nil {
				return errObj, NULL
			}
			if len(p.Arguments) > len(names) {
				return errors.NewTypeErrorTagged("%s() accepts %d positional sub-pattern%s (%d given)", class.Name, len(names), plural(len(names)), len(p.Arguments)), NULL
			}
			for i, pat := range p.Arguments {
				if matched := matchAttributePattern(ctx, subject, names[i], pat, capturedVars, env); matched != TRUE {
					return matched, NULL
				}
			}
		}
	}

	keywords := p.GetKeywords()
	if len(keywords) > 0 {
		names := make([]string, 0, len(keywords))
		for name := range keywords {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if matched := matchAttributePattern(ctx, subject, name, keywords[name], capturedVars, env); matched != TRUE {
				return matched, NULL
			}
		}
	}
	return TRUE, subject
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// matchAttributePattern matches the subject's attribute name against a
// sub-pattern; a missing attribute is no match.
func matchAttributePattern(ctx context.Context, subject object.Object, name string, pat ast.Expression, capturedVars map[string]object.Object, env *object.Environment) object.Object {
	val := getAttribute(ctx, subject, name)
	if isAttributeError(val) {
		return FALSE
	}
	if propagates(val) {
		return val
	}
	matched, _ := matchPattern(ctx, val, pat, capturedVars, env)
	return matched
}

// classMatchArgs is a class's __match_args__ (searched through its bases):
// the attribute names its positional sub-patterns match. A dataclass
// without one uses its fields, as Python's @dataclass generates it.
func classMatchArgs(class *object.Class) ([]string, object.Object) {
	for c := class; c != nil; c = c.BaseClass {
		v, ok := c.Methods["__match_args__"]
		if !ok {
			continue
		}
		var elems []object.Object
		switch t := v.(type) {
		case *object.Tuple:
			elems = t.Elements
		case *object.List:
			elems = t.Elements
		default:
			return nil, errors.NewTypeErrorTagged("%s.__match_args__ must be a tuple (got %s)", class.Name, getTypeName(v))
		}
		names := make([]string, len(elems))
		for i, e := range elems {
			s, ok := e.(*object.String)
			if !ok {
				return nil, errors.NewTypeErrorTagged("__match_args__ elements must be strings (got %s)", getTypeName(e))
			}
			names[i] = s.StringValue()
		}
		return names, nil
	}
	for c := class; c != nil; c = c.BaseClass {
		if _, generated := c.Methods["__init__"].(*object.Builtin); generated && len(c.FieldNames) > 0 {
			return c.FieldNames, nil
		}
	}
	return nil, nil
}

func getTypeName(obj object.Object) string {
	return object.PythonTypeName(obj)
}

// percentFloatArg converts a %f/%e/%g operand to float64; bool counts as an
// int (True is 1.0), as in Python.
func percentFloatArg(val object.Object) (float64, object.Object) {
	if b, ok := val.(*object.Boolean); ok {
		return float64(boolToInt64(b.BoolValue())), nil
	}
	return val.AsFloat()
}

// nonFiniteStr is how Python formats an infinity or NaN: inf, -inf, nan (in
// capitals for the upper-case format types).
func nonFiniteStr(v float64, upper bool) string {
	s := "nan"
	if math.IsInf(v, 1) {
		s = "inf"
	} else if math.IsInf(v, -1) {
		s = "-inf"
	}
	if upper {
		s = strings.ToUpper(s)
	}
	return s
}

// pyFormatGeneral formats v with Python's 'g' rules at prec significant
// digits: fixed notation when the exponent is in [-4, prec), else
// scientific, trailing zeros removed unless alt ('#'). noType is the format
// with a precision and no type letter, which switches to scientific one
// exponent sooner and keeps at least one fractional digit (format(3.0,
// '.3') is 3.0).
func pyFormatGeneral(v float64, prec int, upper, alt, noType bool) string {
	if math.IsInf(v, 0) || math.IsNaN(v) {
		return nonFiniteStr(v, upper)
	}
	if prec == 0 {
		prec = 1
	}
	sci := strconv.FormatFloat(v, 'e', prec-1, 64)
	exp, _ := strconv.Atoi(sci[strings.IndexByte(sci, 'e')+1:])
	limit := prec
	if noType {
		limit = prec - 1
	}
	var out string
	if exp >= -4 && exp < limit {
		out = strconv.FormatFloat(v, 'f', max(prec-1-exp, 0), 64)
		if !alt {
			if strings.IndexByte(out, '.') >= 0 {
				out = strings.TrimRight(strings.TrimRight(out, "0"), ".")
			}
			if noType && strings.IndexByte(out, '.') < 0 {
				out += ".0"
			}
		} else if strings.IndexByte(out, '.') < 0 {
			out += "."
		}
	} else {
		mant, e := sci[:strings.IndexByte(sci, 'e')], sci[strings.IndexByte(sci, 'e'):]
		if !alt {
			if strings.IndexByte(mant, '.') >= 0 {
				mant = strings.TrimRight(strings.TrimRight(mant, "0"), ".")
			}
		} else if strings.IndexByte(mant, '.') < 0 {
			mant += "."
		}
		out = mant + e
	}
	if upper {
		out = strings.ToUpper(out)
	}
	return out
}

func isSetAlgebraOp(op ast.Op) bool {
	return op == ast.OpBitAnd || op == ast.OpBitOr || op == ast.OpSub || op == ast.OpBitXor
}

// setAlgebraOperands converts the operands of a set operator on a dict keys
// or items view to sets; nil sets (and no error) when the other operand is
// not iterable, leaving the caller's unsupported-operand error.
func setAlgebraOperands(ctx context.Context, left, right object.Object, env *object.Environment) (*object.Set, *object.Set, object.Object) {
	toSet := func(o object.Object) (*object.Set, object.Object) {
		if s, ok := o.(*object.Set); ok {
			return s, nil
		}
		elems, ok, rerr := iterableToSliceChecked(ctx, o, env)
		if rerr != nil || !ok {
			return nil, rerr
		}
		s := object.NewSetSized(min(len(elems), object.SetSmallMax))
		for _, e := range elems {
			if err := evalSetAdd(ctx, s, e); err != nil {
				return nil, err
			}
		}
		return s, nil
	}
	ls, errObj := toSet(left)
	if errObj != nil || ls == nil {
		return nil, nil, errObj
	}
	rs, errObj := toSet(right)
	if errObj != nil || rs == nil {
		return nil, nil, errObj
	}
	return ls, rs, nil
}

// pyFloatDivmod is Python's float divmod: the floor quotient and the
// remainder with the divisor's sign, computed from fmod so that 1 // 0.1 is
// 9.0 and divmod(1e22, 3) has a remainder of 1.0. b must not be zero.
func pyFloatDivmod(a, b float64) (float64, float64) {
	mod := math.Mod(a, b)
	div := (a - mod) / b
	if mod != 0 {
		if (b < 0) != (mod < 0) {
			mod += b
			div -= 1
		}
	} else {
		mod = math.Copysign(0, b)
	}
	var floordiv float64
	if div != 0 {
		floordiv = math.Floor(div)
		if div-floordiv > 0.5 {
			floordiv++
		}
	} else {
		floordiv = math.Copysign(0, a/b)
	}
	return floordiv, mod
}
