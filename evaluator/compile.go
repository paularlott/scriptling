package evaluator

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unsafe"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
)

// compileNode returns a closure that evaluates node.
//
// The evaluator is a tree of closures: the AST is walked once, here, and every
// node becomes a small function that already holds its children's closures
// and the decisions that never change (which fast path applies, which
// operator, which slot). Running a program is calling the root closure, so
// there is no per-node type switch at run time. The closure tree is built
// once per *ast.Program and cached on it (see EvalWithContext), shared like
// the parsed program itself.
func compileNode(node ast.Node) object.EvalFn {
	switch n := node.(type) {
	case *ast.Program:
		return compileProgramNode(n)
	case *ast.BlockStatement:
		return compileBlock(n)
	case *ast.ExpressionStatement:
		return compileExpressionStatement(n)
	case *ast.AssignStatement:
		return compileAssign(n)
	case *ast.ReturnStatement:
		return compileReturn(n)
	case *ast.IfStatement:
		return compileIf(n)
	case *ast.WhileStatement:
		return compileWhile(n)
	case *ast.ForStatement:
		return compileFor(n)
	case *ast.Identifier:
		if n.Value() == "yield" {
			// `yield` parses as a name in expression position (it is a
			// soft keyword); using it as one is always a mistake here.
			return func(ctx context.Context, env *object.Environment) object.Object {
				return errors.NewSyntaxError("yield inside an expression is not supported (use it as a statement, or as the whole value of an assignment: x = yield v)")
			}
		}
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalIdentifier(n, env)
		}
	case *ast.IntegerLiteral:
		value := n.Value
		return func(ctx context.Context, env *object.Environment) object.Object {
			return object.NewInteger(value)
		}
	case *ast.FloatLiteral:
		value := n.Value
		return func(ctx context.Context, env *object.Environment) object.Object {
			return object.NewFloat(value)
		}
	case *ast.StringLiteral:
		// evalStringLiteral reads the node's boxed-value cache, so the node
		// itself is captured.
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalStringLiteral(n)
		}
	case *ast.Boolean:
		value := n.Value
		return func(ctx context.Context, env *object.Environment) object.Object {
			return nativeBoolToBooleanObject(value)
		}
	case *ast.None:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return NULL
		}
	case *ast.InfixExpression:
		return compileInfix(n)
	case *ast.PrefixExpression:
		return compilePrefix(n)
	case *ast.ConditionalExpression:
		return compileConditional(n)
	case *ast.ChainedComparison:
		return compileChainedComparison(n)
	case *ast.IndexExpression:
		return compileIndex(n)
	case *ast.CallExpression:
		return compileCall(n)
	case *ast.MethodCallExpression:
		return compileMethodCall(n)
	case *ast.FunctionStatement:
		return compileFunctionStatement(n)
	case *ast.Lambda:
		return compileLambda(n)
	case *ast.ListLiteral:
		return compileListLiteral(n)
	case *ast.DictLiteral:
		return compileDictLiteral(n)
	case *ast.SetLiteral:
		return compileSetLiteral(n)
	case *ast.TupleLiteral:
		return compileTupleLiteral(n)
	case *ast.ListComprehension:
		return compileListComprehension(n)
	case *ast.DictComprehension:
		return compileDictComprehension(n)
	case *ast.SetComprehension:
		return compileSetComprehension(n)
	case *ast.AugmentedAssignStatement:
		return compileAugmentedAssign(n)
	case *ast.MultipleAssignStatement:
		return compileMultipleAssign(n)
	case *ast.SliceExpression:
		return compileSlice(n)
	case *ast.FStringLiteral:
		return compileFString(n)
	case *ast.BreakStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return object.BREAK
		}
	case *ast.ContinueStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return object.CONTINUE
		}
	case *ast.AnnotatedAssignStatement:
		return compileAnnotatedAssign(n)
	case *ast.StarredElement:
		// Inside a display: the display's compilation splices the iterable;
		// compiling the element itself just evaluates the inner value.
		return compileExpr(n.Value)
	case *ast.YieldStatement:
		// Safety net: the generator plan builder intercepts legal yields;
		// one reaching ordinary compilation is outside any function.
		return func(ctx context.Context, env *object.Environment) object.Object {
			return errors.NewSyntaxError("yield outside a generator function is not supported")
		}
	case *ast.PassStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return NULL
		}
	case *ast.BytesLiteral:
		value := n.Value
		return func(ctx context.Context, env *object.Environment) object.Object {
			if errObj := object.CheckAllocFor("bytes literal", int64(len(value))); errObj != nil {
				return errObj
			}
			return object.NewBytes(value)
		}
	case *ast.WalrusExpression:
		return compileWalrus(n)
	case *ast.DelStatement:
		return compileDel(n)
	case *ast.GlobalStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalGlobalStatement(n, env)
		}
	case *ast.NonlocalStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalNonlocalStatement(n, env)
		}
	case *ast.AssertStatement:
		return compileAssert(n)
	case *ast.RaiseStatement:
		return compileRaise(n)
	case *ast.WithStatement:
		return compileWith(n)
	case *ast.TryStatement:
		return compileTry(n)
	case *ast.MatchStatement:
		return compileMatch(n)
	case *ast.ImportStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalImportStatement(ctx, n, env)
		}
	case *ast.FromImportStatement:
		return func(ctx context.Context, env *object.Environment) object.Object {
			return evalFromImportStatement(ctx, n, env)
		}
	case *ast.ClassStatement:
		return compileClass(n)
	default:
		// Every node type the parser produces has a case above; reaching
		// here means a new node type was added without a compiled form.
		return func(ctx context.Context, env *object.Environment) object.Object {
			return errors.NewError("internal error: no compiled form for %T", n)
		}
	}
}

// cachedExpr returns the compiled form of e, compiling it on first use and
// caching it in slot. It serves the helpers that reach a sub-expression
// through an AST node at run time rather than through a closure built at
// compile time: assignment and deletion targets such as d[k] = v. Compiling
// only reads the immutable AST, so two goroutines racing on first use build
// equivalent closures and one store wins.
func cachedExpr(slot *ast.CompiledSlot, e ast.Expression) object.EvalFn {
	return cachedNode(slot, e)
}

// cachedNode is cachedExpr for any node.
func cachedNode(slot *ast.CompiledSlot, n ast.Node) object.EvalFn {
	if fn, ok := slot.Load().(object.EvalFn); ok && fn != nil {
		return fn
	}
	fn := compileNode(n)
	slot.Store(fn)
	return fn
}

// compileDefaults compiles each parameter default once, at definition time.
func compileDefaults(defaults map[string]ast.Expression) map[string]object.EvalFn {
	if len(defaults) == 0 {
		return nil
	}
	out := make(map[string]object.EvalFn, len(defaults))
	for name, e := range defaults {
		out[name] = compileExpr(e)
	}
	return out
}

// resolveDefaults evaluates each parameter default once, in parameter order,
// at definition time, as Python does: the default is bound to the value the
// expression produces when the def runs, not re-evaluated against a possibly
// mutated defining scope at call time. The result is index-aligned with
// parameters; nil marks a parameter without a default. The second return is
// non-nil when a default raises and must propagate out of the definition.
func resolveDefaults(ctx context.Context, env *object.Environment, parameters []*ast.Identifier, compiled map[string]object.EvalFn) ([]object.Object, object.Object) {
	if len(compiled) == 0 {
		return nil, nil
	}
	out := make([]object.Object, len(parameters))
	for i, param := range parameters {
		fn, ok := compiled[param.Value()]
		if !ok {
			continue
		}
		val := fn(ctx, env)
		if propagates(val) {
			return nil, val
		}
		out[i] = val
	}
	return out, nil
}

// fixErrorPos gives an Error with a zero line or empty file the position of
// the node being evaluated, so error reports name the statement that failed.
func fixErrorPos(ctx context.Context, obj object.Object, line int) object.Object {
	switch obj.(type) {
	case *object.Error, *object.Exception:
		stampPos(ctx, obj, line)
	}
	return obj
}

// compileExpr and compileStmt are the same thing with narrower parameter
// types, so call sites read clearly.
func compileExpr(e ast.Expression) object.EvalFn { return compileNode(e) }

func compileStmt(s ast.Statement) object.EvalFn { return compileNode(s) }

// compileProgram returns the root closure for a program. It is called at most
// once per *ast.Program: the result is cached on the program via SetCompiled
// and shared like the cached parse itself. Compilation only reads the AST,
// which is immutable after parsing, so two goroutines compiling the same
// program concurrently is safe.
func compileProgram(program *ast.Program) object.EvalFn {
	return compileNode(program)
}

// compileProgramNode compiles the program's statement list. Slot setup and the
// per-statement result handling happen at run time.
func compileProgramNode(n *ast.Program) object.EvalFn {
	stmts := make([]object.EvalFn, len(n.Statements))
	lines := make([]int, len(n.Statements))
	for i, statement := range n.Statements {
		stmts[i] = compileStmt(statement)
		lines[i] = statement.Line()
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		// Set up slots for top-level variables to enable fast slot-based access.
		if slotIndex, slotNames := analyzeTopLevelLocals(n); slotIndex != nil {
			if !env.HasSlots() {
				env.SetupSlots(slotIndex, slotNames)
			} else {
				env.ExtendSlots(slotIndex, slotNames)
			}
		}

		var result object.Object = NULL
		cc := newContextChecker(ctx)

		for i := range stmts {
			if err := cc.check(); err != nil {
				return err
			}

			result = stmts[i](ctx, env)

			switch result := result.(type) {
			case *object.ReturnValue:
				val := result.Value
				releaseReturnValue(result)
				return val
			case *object.Error:
				if result.Line == 0 {
					result.Line = lines[i]
				}
				if result.File == "" {
					result.File = GetSourceFileFromContext(ctx)
				}
				return result
			case *object.Exception:
				// A genuinely raised, uncaught exception propagates out of the
				// program as the Exception itself so callers (handleResult, the
				// module-import path) keep its type and can re-raise or report it
				// faithfully. A bare exception *value* (e.g. a final expression
				// `ValueError("x")`) is an ordinary result and flows through
				// unchanged.
				if result.ExceptionType == object.ExceptionTypeSystemExit || result.Raised {
					stampRaised(result, lines[i])
					noteUncaught(ctx, result)
					return result
				}
			}
		}

		return result
	}
}

// compileBlock compiles a block's statement list. The result-type switch and
// the context checker run per statement at run time.
func compileBlock(n *ast.BlockStatement) object.EvalFn {
	stmts := make([]object.EvalFn, len(n.Statements))
	lines := make([]int, len(n.Statements))
	for i, statement := range n.Statements {
		stmts[i] = compileStmt(statement)
		lines[i] = statement.Line()
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		var result object.Object = NULL
		cc := newContextChecker(ctx)

		for i := range stmts {
			if err := cc.check(); err != nil {
				return err
			}

			result = stmts[i](ctx, env)

			// Fast path: most statements return NULL, a value, or a simple type.
			// Avoid the type switch overhead for the common case.
			switch r := result.(type) {
			case *object.Null:
				// Most common: statement returns NULL, continue
			case *object.Integer, *object.String, *object.Float, *object.Boolean,
				*object.List, *object.Dict, *object.Tuple, *object.Set,
				*object.Function, *object.LambdaFunction, *object.Builtin,
				*object.Instance, *object.Class, *object.BoundMethod,
				*object.FloatArray:
				// Normal value, continue
			case *object.ReturnValue:
				return result
			case *object.Error:
				if r.Line == 0 {
					r.Line = lines[i]
				}
				if r.File == "" {
					r.File = GetSourceFileFromContext(ctx)
				}
				return r
			case nil:
				// nil result, continue
			default:
				// Handle control-flow signals and raised exceptions. A raised
				// exception unwinds the block; a bare exception *value* produced as
				// a statement result is an ordinary value and does not.
				rt := r.Type()
				if rt == object.RETURN_OBJ || rt == object.BREAK_OBJ || rt == object.CONTINUE_OBJ {
					return result
				}
				if rt == object.EXCEPTION_OBJ {
					if ex, ok := r.(*object.Exception); ok && ex.Raised {
						stampRaised(ex, lines[i])
						return result
					}
				}
			}
		}

		return result
	}
}

func compileExpressionStatement(n *ast.ExpressionStatement) object.EvalFn {
	expr := compileExpr(n.Expression)
	line := n.Expression.Line()
	return func(ctx context.Context, env *object.Environment) object.Object {
		return fixErrorPos(ctx, expr(ctx, env), line)
	}
}

// compileAssign converts an assignment statement.
func compileAssign(n *ast.AssignStatement) object.EvalFn {
	// Every target kind (identifier, index, attribute) goes through
	// assignToExpression; only the value expression is compiled here.
	value := compileExpr(n.Value)
	return func(ctx context.Context, env *object.Environment) object.Object {
		val := value(ctx, env)
		if propagates(val) {
			return val
		}
		// Targets bind left to right, as in Python: a = b = 5 assigns a, then b.
		if err := assignToExpression(ctx, n.Left, val, env); err != nil {
			return assignErrorToObject(err)
		}
		for c := n.Chained; c != nil; c = c.Chained {
			if err := assignToExpression(ctx, c.Left, val, env); err != nil {
				return assignErrorToObject(err)
			}
		}
		return NULL
	}
}

// compileAnnotatedAssign compiles an annotated assignment: the annotation
// is recorded on the AST (class bodies surface it to @dataclass) and never
// evaluated; the value assigns as usual, or the statement is a no-op.
func compileAnnotatedAssign(n *ast.AnnotatedAssignStatement) object.EvalFn {
	if n.Value == nil {
		return func(ctx context.Context, env *object.Environment) object.Object {
			return NULL
		}
	}
	value := compileExpr(n.Value)
	target := n.Target
	return func(ctx context.Context, env *object.Environment) object.Object {
		val := value(ctx, env)
		if propagates(val) {
			return val
		}
		if err := assignToExpression(ctx, target, val, env); err != nil {
			return assignErrorToObject(err)
		}
		return NULL
	}
}

func compileReturn(n *ast.ReturnStatement) object.EvalFn {
	var value object.EvalFn
	if n.ReturnValue != nil {
		value = compileExpr(n.ReturnValue)
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		val := object.Object(NULL)
		if value != nil {
			val = value(ctx, env)
			if propagates(val) {
				return val
			}
		}
		return acquireReturnValue(env, val)
	}
}

func compileIf(n *ast.IfStatement) object.EvalFn {
	cond := compileExpr(n.Condition)
	then := compileStmt(n.Consequence)
	elifConds := make([]object.EvalFn, len(n.ElifClauses))
	elifBodies := make([]object.EvalFn, len(n.ElifClauses))
	for i, elifClause := range n.ElifClauses {
		elifConds[i] = compileExpr(elifClause.Condition)
		elifBodies[i] = compileStmt(elifClause.Consequence)
	}
	var els object.EvalFn
	if n.Alternative != nil {
		els = compileStmt(n.Alternative)
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		condition := cond(ctx, env)
		if propagates(condition) {
			return condition
		}

		truthy, errObj := evalTruthy(ctx, condition, env)
		if errObj != nil {
			return errObj
		}
		if truthy {
			return then(ctx, env)
		}

		// Check elif clauses
		for i := range elifConds {
			condition := elifConds[i](ctx, env)
			if propagates(condition) {
				return condition
			}
			elifTruthy, errObj := evalTruthy(ctx, condition, env)
			if errObj != nil {
				return errObj
			}
			if elifTruthy {
				return elifBodies[i](ctx, env)
			}
		}

		// Check else clause
		if els != nil {
			return els(ctx, env)
		}

		return NULL
	}
}

// loopAction classifies what a loop does after one run of its body.
type loopAction uint8

const (
	loopNext  loopAction = iota // run the next iteration
	loopBreak                   // leave the loop, skipping any else clause
	loopExit                    // return the result from the loop at once
)

// loopResult classifies a loop body's result and returns the value the loop
// should carry forward: errors, return values and exceptions exit the loop
// with that value; break leaves it with NULL; continue and ordinary values
// run the next iteration, with continue normalised to NULL.
//
// It switches on the concrete type rather than calling Type() so that it
// stays within the inliner's budget: it runs once per loop iteration.
func loopResult(result object.Object) (loopAction, object.Object) {
	switch result.(type) {
	case nil:
		return loopNext, result
	case *object.Error, *object.ReturnValue, *object.Exception:
		return loopExit, result
	case *object.Break:
		return loopBreak, NULL
	case *object.Continue:
		return loopNext, NULL
	}
	return loopNext, result
}

func compileWhile(n *ast.WhileStatement) object.EvalFn {
	cond := compileExpr(n.Condition)
	body := compileStmt(n.Body)
	// Errors from the body take the body node's own line when they have none.
	bodyLine := n.Body.Line()
	var els object.EvalFn
	elseLine := 0
	if n.Else != nil {
		els = compileStmt(n.Else)
		elseLine = n.Else.Line()
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		var result object.Object = NULL
		cc := newContextChecker(ctx)
		broke := false

		for {
			if err := cc.check(); err != nil {
				return err
			}

			condition := cond(ctx, env)
			if propagates(condition) {
				return condition
			}

			truthy, errObj := evalTruthy(ctx, condition, env)
			if errObj != nil {
				return errObj
			}
			if !truthy {
				break
			}

			var act loopAction
			act, result = loopResult(fixErrorPos(ctx, body(ctx, env), bodyLine))
			switch act {
			case loopExit:
				return result
			case loopBreak:
				broke = true
				return NULL
			}
		}

		if !broke && els != nil {
			return fixErrorPos(ctx, els(ctx, env), elseLine)
		}
		return result
	}
}

// compileFastRangeParts resolves the static shape of the `for x in range(...)`
// fast path at compile time: single identifier variable, no else clause, and a
// non-overflowing call to something spelled `range`. The shadowing check
// (whether `range` has been rebound in the environment) is dynamic and stays
// in the closure.
func compileFastRangeParts(n *ast.ForStatement) (*ast.Identifier, []object.EvalFn) {
	if len(n.Variables) != 1 || n.Else != nil {
		return nil, nil
	}
	target, ok := n.Variables[0].(*ast.Identifier)
	if !ok {
		return nil, nil
	}
	call, ok := n.Iterable.(*ast.CallExpression)
	if !ok || call.HasOverflow() {
		return nil, nil
	}
	fnIdent, ok := call.Function.(*ast.Identifier)
	if !ok || fnIdent.Value() != "range" {
		return nil, nil
	}
	args := make([]object.EvalFn, len(call.Arguments))
	for i, arg := range call.Arguments {
		args[i] = compileExpr(arg)
	}
	return target, args
}

// callMakesGenerator returns, for a loop header of the form f(...) or
// name.method(...), a function reporting whether that callee is currently a
// generator function: a call to one always returns a new generator. It
// returns nil for any other header.
func callMakesGenerator(iterable ast.Expression) func(env *object.Environment) bool {
	switch call := iterable.(type) {
	case *ast.CallExpression:
		if ident, ok := call.Function.(*ast.Identifier); ok {
			name := ident.Value()
			return func(env *object.Environment) bool {
				val, _ := env.Get(name)
				fn, ok := val.(*object.Function)
				return ok && fn.GeneratorPlan != nil
			}
		}
	case *ast.MethodCallExpression:
		if ident, ok := call.Receiver.(*ast.Identifier); ok {
			receiver, method := ident.Value(), call.Method.Value()
			return func(env *object.Environment) bool {
				val, _ := env.Get(receiver)
				inst, ok := val.(*object.Instance)
				if !ok {
					return false
				}
				fn := plainInstanceMethod(inst, method)
				return fn != nil && fn.GeneratorPlan != nil
			}
		}
	}
	return nil
}

// closeLoopGenerator closes the generator a loop header created when the
// loop left it unfinished. An error from the generator's cleanup is dropped,
// as Python drops one raised while a generator is being freed.
func closeLoopGenerator(ctx context.Context, env *object.Environment, iterableVal object.Object, fresh func(env *object.Environment) bool) {
	g, ok := iterableVal.(*object.Instance)
	if !ok || g.Class != generatorClass {
		return
	}
	if st, _ := g.NativeData.(*genState); st == nil || st.done || !fresh(env) {
		return
	}
	generatorCloseRun(ctx, g, env)
}

// compileRangeArgs evaluates range()'s compiled argument expressions. It
// returns ok=false when the arguments do not fit the fast path (wrong count
// or non-integer at runtime), sending the caller to the generic iteration
// path.
func compileRangeArgs(args []object.EvalFn) func(ctx context.Context, env *object.Environment) (start, stop, step int64, errObj object.Object, ok bool) {
	return func(ctx context.Context, env *object.Environment) (int64, int64, int64, object.Object, bool) {
		if len(args) < 1 || len(args) > 3 {
			return 0, 0, 0, nil, false
		}

		values := [3]int64{}
		for i := range args {
			evaluated := args[i](ctx, env)
			if propagates(evaluated) {
				return 0, 0, 0, evaluated, true
			}
			intObj, isInt := evaluated.(*object.Integer)
			if !isInt {
				return 0, 0, 0, nil, false
			}
			values[i] = intObj.IntValue()
		}

		switch len(args) {
		case 1:
			return 0, values[0], 1, nil, true
		case 2:
			return values[0], values[1], 1, nil, true
		default:
			if values[2] == 0 {
				return 0, 0, 0, errors.NewValueError("range() arg 3 must not be zero"), true
			}
			return values[0], values[1], values[2], nil, true
		}
	}
}

func compileFor(n *ast.ForStatement) object.EvalFn {
	body := compileStmt(n.Body)
	var els object.EvalFn
	if n.Else != nil {
		els = compileStmt(n.Else)
	}
	iterable := compileExpr(n.Iterable)
	rangeTarget, rangeArgFns := compileFastRangeParts(n)
	var rangeArgs func(ctx context.Context, env *object.Environment) (int64, int64, int64, object.Object, bool)
	if rangeTarget != nil {
		rangeArgs = compileRangeArgs(rangeArgFns)
	}

	// run is the loop over an evaluated iterable.
	run := func(ctx context.Context, env *object.Environment, iterableVal object.Object) object.Object {
		var result object.Object = NULL
		broke := false

		// Fast path: for k, v in d.items() — bind each pair's key/value straight
		// into the two loop variables, skipping the per-iteration Tuple that
		// DictItems.CreateIterator would allocate only for setForVariables to
		// unpack and discard. Only the 2-variable form qualifies; everything else
		// (1 var, 3+ vars, non-DictItems) falls through to the generic path.
		if di, ok := iterableVal.(*object.DictItems); ok && len(n.Variables) == 2 {
			// Snapshot keys (in insertion order) so body mutations (e.g. del
			// d[k]) can't corrupt the range, matching DictItems.CreateIterator's
			// view semantics.
			keys := di.Dict.OrderedKeys()
			cc := newContextChecker(ctx)
			for _, key := range keys {
				pair, ok := di.Dict.Lookup(key)
				if !ok {
					continue // key deleted during iteration — view skips it
				}
				if err := cc.check(); err != nil {
					return err
				}
				if err := setForVariable(n.Variables[0], pair.Key, env); err != nil {
					return assignErrorToObject(err)
				}
				if err := setForVariable(n.Variables[1], pair.Value, env); err != nil {
					return assignErrorToObject(err)
				}
				var act loopAction
				act, result = loopResult(body(ctx, env))
				switch act {
				case loopExit:
					return result
				case loopBreak:
					return NULL // broke=True: skip else, return NULL
				}
			}
			if els != nil {
				return els(ctx, env)
			}
			return result
		}

		// Handle Iterator objects and Views
		var iter *object.Iterator
		switch o := iterableVal.(type) {
		case *object.Class:
			if o.IsEnum {
				iter = object.NewIterator(sliceWalk(o.EnumMembers))
			}
		case *object.Iterator:
			iter = o.Iter()
		case *object.Dict:
			iter = o.CreateIterator()
		case *object.DictKeys:
			iter = o.CreateIterator()
		case *object.DictValues:
			iter = o.CreateIterator()
		case *object.DictItems:
			iter = o.CreateIterator()
		case *object.Set:
			iter = o.CreateIterator()
		case *object.Instance:
			if fn, ok := findIterMethod(o); ok {
				var errObj object.Object
				if iter, errObj = callIter(ctx, o, fn, env); errObj != nil {
					return errObj
				}
			} else {
				return errors.NewTypeError("iterable", iterableVal.Type().String())
			}
		}

		if iter != nil {
			cc := newContextChecker(ctx)
			for {
				// Check context periodically in loops for responsiveness
				if err := cc.check(); err != nil {
					return err
				}

				element, hasNext := iter.Next()
				if !hasNext {
					break
				}

				// A raised exception or internal error yielded by the iterator
				// (e.g. a user __next__ that raised something other than
				// StopIteration) propagates out of the for-loop as in Python.
				if propagates(element) {
					return element
				}

				if err := setForVariables(n.Variables, element, env); err != nil {
					return assignErrorToObject(err)
				}

				var act loopAction
				act, result = loopResult(body(ctx, env))
				switch act {
				case loopExit:
					return result
				case loopBreak:
					broke = true
					goto forDone
				}
			}
			goto forDone
		}

		// Get elements to iterate over based on type
		{
			var elements []object.Object
			switch o := iterableVal.(type) {
			case *object.List:
				elements = o.Elements
			case *object.Tuple:
				elements = o.Elements
			case *object.FloatArray:
				if o.Is2D() {
					rows := o.Rows()
					cols := o.Cols()
					cc := newContextChecker(ctx)
					for i := 0; i < rows; i++ {
						if err := cc.check(); err != nil {
							return err
						}
						off := i * cols
						rowData := make([]float64, cols)
						copy(rowData, o.Data[off:off+cols])
						element := object.NewFloatArray1D(rowData)
						if err := setForVariables(n.Variables, element, env); err != nil {
							return assignErrorToObject(err)
						}
						var act loopAction
						act, result = loopResult(body(ctx, env))
						switch act {
						case loopExit:
							return result
						case loopBreak:
							broke = true
							goto forDone
						}
					}
					goto forDone
				}
				cc := newContextChecker(ctx)
				for _, v := range o.Data {
					if err := cc.check(); err != nil {
						return err
					}
					element := object.NewFloat(v)
					if err := setForVariables(n.Variables, element, env); err != nil {
						return assignErrorToObject(err)
					}
					var act loopAction
					act, result = loopResult(body(ctx, env))
					switch act {
					case loopExit:
						return result
					case loopBreak:
						broke = true
						goto forDone
					}
				}
				goto forDone
			case *object.String:
				// Iterate over string runes lazily to avoid pre-allocating all characters
				cc := newContextChecker(ctx)
				for _, char := range o.StringValue() {
					if err := cc.check(); err != nil {
						return err
					}

					element := object.NewRuneString(char)
					if err := setForVariables(n.Variables, element, env); err != nil {
						return assignErrorToObject(err)
					}

					var act loopAction
					act, result = loopResult(body(ctx, env))
					switch act {
					case loopExit:
						return result
					case loopBreak:
						broke = true
						goto forDone
					}
				}
				goto forDone
			case *object.Bytes:
				// Iterate as integer byte values 0-255, matching Python's bytes iteration.
				cc := newContextChecker(ctx)
				for _, b := range o.BytesValue() {
					if err := cc.check(); err != nil {
						return err
					}

					element := object.NewInteger(int64(b))
					if err := setForVariables(n.Variables, element, env); err != nil {
						return assignErrorToObject(err)
					}

					var act loopAction
					act, result = loopResult(body(ctx, env))
					switch act {
					case loopExit:
						return result
					case loopBreak:
						broke = true
						goto forDone
					}
				}
				goto forDone
			default:
				return errors.NewTypeError("iterable", iterableVal.Type().String())
			}

			// Single loop for all iterable types
			cc := newContextChecker(ctx)
			for _, element := range elements {
				if err := cc.check(); err != nil {
					return err
				}

				if err := setForVariables(n.Variables, element, env); err != nil {
					return assignErrorToObject(err)
				}

				var act loopAction
				act, result = loopResult(body(ctx, env))
				switch act {
				case loopExit:
					return result
				case loopBreak:
					broke = true
					goto forDone
				}
			}
		}

	forDone:
		if !broke && els != nil {
			return els(ctx, env)
		}
		return result
	}
	// A generator made by the loop header itself (for x in gen():) has no
	// other owner, so a loop that stops early closes it, running its finally
	// blocks at once as Python does when the generator is freed.
	ownsGenerator := callMakesGenerator(n.Iterable)

	return func(ctx context.Context, env *object.Environment) object.Object {
		// Fast range path. Everything static about the shape was resolved at
		// compile time; the shadowing check is dynamic.
		if rangeTarget != nil {
			if _, shadowed := env.Get("range"); !shadowed {
				start, stop, step, errObj, ok := rangeArgs(ctx, env)
				if ok {
					if errObj != nil {
						return errObj
					}
					var result object.Object = NULL
					cc := newContextChecker(ctx)
					for i := start; ; i += step {
						if step > 0 {
							if i >= stop {
								break
							}
						} else if i <= stop {
							break
						}

						if err := cc.check(); err != nil {
							return err
						}

						setIdentifierFast(rangeTarget, object.NewInteger(i), env)
						var act loopAction
						act, result = loopResult(body(ctx, env))
						switch act {
						case loopExit:
							return result
						case loopBreak:
							return NULL // broke: skip else, return NULL
						}
					}
					return result
				}
			}
		}

		iterableVal := iterable(ctx, env)
		if propagates(iterableVal) {
			return iterableVal
		}
		result := run(ctx, env, iterableVal)
		if ownsGenerator != nil {
			closeLoopGenerator(ctx, env, iterableVal, ownsGenerator)
		}
		return result
	}
}

// compileInfix converts an infix expression. The branch order matters:
// short-circuit first, then the unboxed integer fast path,
// then the string-concatenation chain, then the general path. IntFast and the
// concat chain's shape are static parser annotations, so they are tested at
// compile time; the fast paths themselves still run at runtime and fall back
// to the general path.
func compileInfix(n *ast.InfixExpression) object.EvalFn {
	op := n.Operator
	if op == ast.OpAnd || op == ast.OpOr {
		left := compileExpr(n.Left)
		right := compileExpr(n.Right)
		isAnd := op == ast.OpAnd
		return func(ctx context.Context, env *object.Environment) object.Object {
			l := left(ctx, env)
			if propagates(l) {
				return l
			}

			leftTruthy, errObj := evalTruthy(ctx, l, env)
			if errObj != nil {
				return errObj
			}
			if isAnd {
				if !leftTruthy {
					return l
				}
			} else if leftTruthy {
				return l
			}
			return right(ctx, env)
		}
	}

	intFast := compileIntInfix(n)
	useConcat := false
	var concatLeaves []object.EvalFn
	if op == ast.OpAdd {
		if leftExpr, ok := n.Left.(*ast.InfixExpression); ok && leftExpr.Operator == ast.OpAdd {
			useConcat = true
			concatLeaves = flattenConcatChain(n)
		}
	}
	left := compileExpr(n.Left)
	right := compileExpr(n.Right)
	return func(ctx context.Context, env *object.Environment) object.Object {
		if intFast != nil {
			if result, ok := intFast(env); ok {
				return result
			}
		}
		if useConcat {
			return evalConcatChain(ctx, env, concatLeaves)
		}
		// General path: evaluate both sides
		l := left(ctx, env)
		if propagates(l) {
			return l
		}
		r := right(ctx, env)
		if propagates(r) {
			return r
		}
		return evalInfixExpression(ctx, op, l, r, env)
	}
}

// flattenConcatChain collects the operands of a `+` chain left to right, the
// same flattening concatFolder.walk does at run time.
func flattenConcatChain(expr ast.Expression) []object.EvalFn {
	var leaves []object.EvalFn
	var walk func(e ast.Expression)
	walk = func(e ast.Expression) {
		if infix, ok := e.(*ast.InfixExpression); ok && infix.Operator == ast.OpAdd {
			walk(infix.Left)
			walk(infix.Right)
			return
		}
		leaves = append(leaves, compileExpr(e))
	}
	walk(expr)
	return leaves
}

// evalConcatChain is concatFolder over pre-compiled operands. The folding
// rules are identical: a leading run of strings is joined through one buffer;
// the first non-string operand closes the run and folding continues through
// evalInfixExpression. A propagating value (an error, or an exception being
// raised) stops the walk and is returned, so `name + ": " + f()` raises what
// f() raised; it was once folded as an operand and surfaced as a TypeError.
func evalConcatChain(ctx context.Context, env *object.Environment, leaves []object.EvalFn) object.Object {
	var buf strings.Builder
	buffed := false
	var acc object.Object

	for _, leaf := range leaves {
		val := leaf(ctx, env)
		if propagates(val) {
			return val
		}
		if acc != nil {
			acc = evalInfixExpression(ctx, ast.OpAdd, acc, val, env)
			if propagates(acc) {
				return acc
			}
			continue
		}
		if s, ok := val.(*object.String); ok {
			buf.WriteString(s.StringValue())
			buffed = true
			continue
		}
		// First non-string operand: close off the string run, then fold normally.
		if buffed {
			acc = object.NewString(buf.String())
			buf.Reset()
			buffed = false
			acc = evalInfixExpression(ctx, ast.OpAdd, acc, val, env)
			if propagates(acc) {
				return acc
			}
		} else {
			acc = val
		}
	}

	if acc != nil {
		return acc
	}
	return object.NewString(buf.String())
}

func compilePrefix(n *ast.PrefixExpression) object.EvalFn {
	op := n.Operator
	right := compileExpr(n.Right)
	return func(ctx context.Context, env *object.Environment) object.Object {
		r := right(ctx, env)
		if propagates(r) {
			return r
		}
		return evalPrefixExpression(ctx, op, r, env)
	}
}

func compileConditional(n *ast.ConditionalExpression) object.EvalFn {
	cond := compileExpr(n.Condition)
	trueExpr := compileExpr(n.TrueExpr)
	falseExpr := compileExpr(n.FalseExpr)
	return func(ctx context.Context, env *object.Environment) object.Object {
		condition := cond(ctx, env)
		if propagates(condition) {
			return condition
		}

		truthy, errObj := evalTruthy(ctx, condition, env)
		if errObj != nil {
			return errObj
		}
		if truthy {
			return trueExpr(ctx, env)
		}
		return falseExpr(ctx, env)
	}
}

// compileChainedComparison compiles a < b <= c (and in/is chains): operands
// evaluate left to right, each at most once, and the chain stops at the
// first false comparison — later operands are never evaluated. The middle
// value carries forward, exactly as in Python.
func compileChainedComparison(n *ast.ChainedComparison) object.EvalFn {
	first := compileExpr(n.First)
	type link struct {
		op ast.Op
		fn object.EvalFn
	}
	links := make([]link, len(n.Links))
	for i, l := range n.Links {
		links[i] = link{op: l.Op, fn: compileExpr(l.Operand)}
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		left := first(ctx, env)
		if propagates(left) {
			return left
		}
		for _, l := range links {
			right := l.fn(ctx, env)
			if propagates(right) {
				return right
			}
			// Integer fast path for ordering/equality links — the loop-guard
			// idiom (0 <= i < n) is hot, and evalInfixExpression's full
			// dispatch would dominate it. Membership/identity links (in, is)
			// take the general path.
			if li, lok := left.(*object.Integer); lok {
				if ri, rok := right.(*object.Integer); rok {
					if holds, isValueOp := intLinkHolds(l.op, li.IntValue(), ri.IntValue()); isValueOp {
						if !holds {
							return FALSE
						}
						left = right
						continue
					}
				}
			}
			result := evalInfixExpression(ctx, l.op, left, right, env)
			if propagates(result) {
				return result
			}
			if result != TRUE {
				return FALSE
			}
			left = right
		}
		return TRUE
	}
}

// intLinkHolds evaluates one ordering/equality chain link between two
// integers. isValueOp is false for membership/identity operators, whose
// links must use the general comparison path.
func intLinkHolds(op ast.Op, l, r int64) (holds, isValueOp bool) {
	switch op {
	case ast.OpLt:
		return l < r, true
	case ast.OpLte:
		return l <= r, true
	case ast.OpGt:
		return l > r, true
	case ast.OpGte:
		return l >= r, true
	case ast.OpEq:
		return l == r, true
	case ast.OpNeq:
		return l != r, true
	}
	return false, false
}

func compileIndex(n *ast.IndexExpression) object.EvalFn {
	left := compileExpr(n.Left)
	index := compileExpr(n.Index)
	isDot := n.IsDotAccess
	// Whether the dot-access fast path can apply is a static property: the
	// index must be a string literal naming the attribute.
	dotName, hasDotName := "", false
	if isDot {
		if lit, ok := n.Index.(*ast.StringLiteral); ok {
			dotName = lit.Value
			hasDotName = true
		}
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		leftVal := left(ctx, env)
		if propagates(leftVal) {
			return leftVal
		}
		// Fast path for obj.attr on an instance whose field exists: this is
		// the first thing evalInstanceIndexExpression would do, so answering
		// it here only skips the generic dispatch. A property descriptor or a
		// missing field falls through to the full path unchanged.
		if hasDotName {
			if inst, ok := leftVal.(*object.Instance); ok {
				if val, ok := inst.GetField(dotName); ok {
					if _, isProp := val.(*object.Property); !isProp {
						return val
					}
				}
			}
		}
		indexVal := index(ctx, env)
		if propagates(indexVal) {
			return indexVal
		}
		return evalIndexExpression(ctx, leftVal, indexVal, isDot)
	}
}

// compileExprs compiles a list of child expressions, preserving order.
func compileExprs(exps []ast.Expression) []object.EvalFn {
	if len(exps) == 0 {
		return nil
	}
	fns := make([]object.EvalFn, len(exps))
	for i, e := range exps {
		fns[i] = compileExpr(e)
	}
	return fns
}

// compileKeywords compiles a call's keyword-argument values into parallel
// slices of names and value closures, in the order the keywords were written
// (order), as Python evaluates and passes them. A call built without that
// order takes its keywords sorted by name, which is at least deterministic.
func compileKeywords(kws map[string]ast.Expression, order []string) ([]string, []object.EvalFn) {
	if len(kws) == 0 {
		return nil, nil
	}
	names := order
	if len(names) != len(kws) {
		names = make([]string, 0, len(kws))
		for k := range kws {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	fns := make([]object.EvalFn, len(names))
	for i, k := range names {
		fns[i] = compileExpr(kws[k])
	}
	return names, fns
}

// evalKeywordValues evaluates a call's keyword values into a buffer borrowed
// from the per-root arg-buffer free-list: release it with object.ReleaseArgs.
// On a propagating value the buffer is already released and the value is
// returned as the second result.
func evalKeywordValues(ctx context.Context, env *object.Environment, kwFns []object.EvalFn) ([]object.Object, object.Object) {
	vals := object.AcquireArgs(env, len(kwFns))
	for i, vfn := range kwFns {
		val := vfn(ctx, env)
		if propagates(val) {
			object.ReleaseArgs(env, vals)
			return nil, val
		}
		vals[i] = val
	}
	return vals, nil
}

// unpackedKeywords builds the Kwargs of a call with a **dict unpack: the
// call's own keywords, then the dict's entries. A dict entry naming one of
// the call's keywords is Python's TypeError.
func unpackedKeywords(names []string, vals []object.Object, dict *object.Dict) (object.Kwargs, object.Object) {
	var b object.KwargsBuilder
	b.Grow(len(names) + dict.Len())
	for i, name := range names {
		b.Set(name, vals[i])
	}
	for _, pair := range dict.All() {
		if _, ok := pair.Key.(*object.String); !ok {
			return object.Kwargs{}, errors.NewTypeErrorTagged("keywords must be strings, not %s", getTypeName(pair.Key))
		}
		name := pair.StringKey()
		if slices.Contains(names, name) {
			return object.Kwargs{}, duplicateKeywordError(name)
		}
		b.Set(name, pair.Value)
	}
	return b.Kwargs(), nil
}

func duplicateKeywordError(name string) object.Object {
	return errors.NewTypeErrorTagged("got multiple values for keyword argument '%s'", name)
}

// evalCompiledCallArgs evaluates a call's compiled arguments into a buffer
// from the pooled per-root free-list. The returned slice is BORROWED: the caller must
// call object.ReleaseArgs(env, args) once the callee has returned.
func evalCompiledCallArgs(ctx context.Context, env *object.Environment, argFns []object.EvalFn) []object.Object {
	n := len(argFns)
	if n == 0 {
		return nil
	}
	result := object.AcquireArgs(env, n)
	for i := range argFns {
		evaluated := argFns[i](ctx, env)
		if propagates(evaluated) {
			object.ReleaseArgs(env, result)
			return []object.Object{evaluated}
		}
		result[i] = evaluated
	}
	return result
}

// applyCompiledBuiltinFast calls a builtin with positional arguments only.
func applyCompiledBuiltinFast(ctx context.Context, env *object.Environment, fn *object.Builtin, argFns []object.EvalFn) object.Object {
	args := evalCompiledCallArgs(ctx, env, argFns)
	if isPropagatedError(args) {
		return args[0]
	}
	ctxWithEnv := SetEnvInContext(ctx, env)
	res := fn.Fn(ctxWithEnv, object.Kwargs{}, args...)
	object.ReleaseArgs(env, args)
	return checkResult(res)
}

// compileCall converts a call expression. The identifier-callee fast section
// (callee location cache, per-arity user-function fast paths, builtins by
// name) applies only to non-overflowing calls, and both of those properties
// are static, so the section is chosen at compile time. Everything the old
// code resolved at run time — the callee's value and type, the location cache,
// keyword and unpack evaluation — stays in the closure.
func compileCall(n *ast.CallExpression) object.EvalFn {
	argFns := compileExprs(n.Arguments)
	kwNames, kwFns := compileKeywords(n.GetKeywords(), n.GetKeywordOrder())
	unpackFns := compileExprs(n.GetArgsUnpack())
	unpackAt := n.GetArgsUnpackAt()
	var kwargsUnpackFn object.EvalFn
	if e := n.GetKwargsUnpack(); e != nil {
		kwargsUnpackFn = compileExpr(e)
	}
	callee := compileExpr(n.Function)

	// general handles every call shape: keywords, unpacks and any callee. fnFn
	// supplies the callee when it must still be evaluated (nil means the
	// callee object was already resolved by the caller).
	general := func(ctx context.Context, env *object.Environment, function object.Object, fnFn object.EvalFn) object.Object {
		if fnFn != nil {
			function = fnFn(ctx, env)
			if propagates(function) {
				return function
			}
		}

		var args []object.Object
		if unpackAt != nil {
			// Out-of-order unpacks (f(*xs, b)): arguments evaluate in
			// source order, positionals and unpacks interleaved, as Python
			// does. The result is a fresh slice (not pooled).
			var errObj object.Object
			args, errObj = mergeUnpackedArgsInOrder(ctx, env, argFns, unpackFns, unpackAt)
			if errObj != nil {
				return errObj
			}
		} else {
			args = evalCompiledCallArgs(ctx, env, argFns)
			if isPropagatedError(args) {
				return args[0]
			}
			// args is borrowed from the per-root arg-buffer free-list; release it on
			// every return path from here. (If *unpack append below grows args into a
			// fresh backing, the original pooled buffer is still released correctly; the
			// grown backing is simply not pooled — a rare case.)
			defer object.ReleaseArgs(env, args)
		}

		// kwVals is borrowed like args. It is released below once the callee
		// has bound it or it has been copied into a map; an error return
		// before then simply leaves the buffer to the garbage collector.
		var kwVals []object.Object
		if len(kwFns) > 0 {
			var failed object.Object
			if kwVals, failed = evalKeywordValues(ctx, env, kwFns); failed != nil {
				return failed
			}
		}

		if len(unpackFns) > 0 && unpackAt == nil {
			var errObj object.Object
			args, errObj = appendUnpackedArgs(ctx, env, args, unpackFns)
			if errObj != nil {
				return errObj
			}
		}

		var keywords object.Kwargs
		if kwargsUnpackFn != nil {
			kwargsVal := kwargsUnpackFn(ctx, env)
			if propagates(kwargsVal) {
				return kwargsVal
			}
			kwargsVal = object.UnwrapBuiltin(kwargsVal)
			dict, ok := kwargsVal.(*object.Dict)
			if !ok {
				return errors.NewTypeErrorTagged("argument after ** must be a mapping, not %s", getTypeName(kwargsVal))
			}
			var dupErr object.Object
			if keywords, dupErr = unpackedKeywords(kwNames, kwVals, dict); dupErr != nil {
				return dupErr
			}
		} else if len(kwVals) > 0 {
			// Functions, lambdas and classes bind their keywords straight
			// from the slices; every other callee takes an owned Kwargs.
			kw := kwArgs{names: kwNames, values: kwVals}
			var res object.Object
			switch fn := function.(type) {
			case *object.Function:
				res = applyUserFunctionKw(ctx, fn, args, object.Kwargs{}, kw, env)
			case *object.LambdaFunction:
				res = applyLambdaFunctionKw(ctx, fn, args, object.Kwargs{}, kw)
			case *object.Class:
				res = createInstanceKw(ctx, fn, args, object.Kwargs{}, kw, env)
			}
			if res != nil {
				object.ReleaseArgs(env, kwVals)
				return res
			}
			keywords = object.NewKwargsFrom(kwNames, kwVals)
		}
		object.ReleaseArgs(env, kwVals)

		return applyFunctionWithContext(ctx, function, args, keywords, env)
	}

	if !n.HasOverflow() {
		if ident, ok := n.Function.(*ast.Identifier); ok {
			name := ident.Value()
			return func(ctx context.Context, env *object.Environment) object.Object {
				if val, found := resolveCallee(n, name, env); found {
					switch fn := val.(type) {
					case *object.Function:
						// Fast paths for common arg counts: avoid slice allocation.
						// KeywordOnlyStart must be 0: these paths fill every
						// parameter positionally, which would silently accept
						// positional calls for keyword-only parameters.
						nargs := len(argFns)
						nparams := len(fn.Parameters)
						if fn.Variadic == nil && fn.Kwargs == nil && len(fn.DefaultValues) == 0 && fn.KeywordOnlyStart == 0 && nargs == nparams && nargs <= 3 {
							switch nargs {
							case 1:
								a0 := argFns[0](ctx, env)
								if object.IsError(a0) {
									return a0
								}
								return applyUserFunctionDirect(ctx, fn, a0)
							case 2:
								a0 := argFns[0](ctx, env)
								if object.IsError(a0) {
									return a0
								}
								a1 := argFns[1](ctx, env)
								if object.IsError(a1) {
									return a1
								}
								return applyUserFunction2(ctx, fn, a0, a1)
							case 3:
								a0 := argFns[0](ctx, env)
								if object.IsError(a0) {
									return a0
								}
								a1 := argFns[1](ctx, env)
								if object.IsError(a1) {
									return a1
								}
								a2 := argFns[2](ctx, env)
								if object.IsError(a2) {
									return a2
								}
								return applyUserFunctionN(ctx, fn, a0, a1, a2)
							}
						}
						args := evalCompiledCallArgs(ctx, env, argFns)
						if isPropagatedError(args) {
							return args[0]
						}
						res := applyUserFunction(ctx, fn, args, object.Kwargs{}, env)
						object.ReleaseArgs(env, args)
						return res
					case *object.Builtin:
						// Use the existing fast builtin path
						return applyCompiledBuiltinFast(ctx, env, fn, argFns)
					case *object.LambdaFunction:
						args := evalCompiledCallArgs(ctx, env, argFns)
						if isPropagatedError(args) {
							return args[0]
						}
						res := applyLambdaFunctionWithContext(ctx, fn, args, object.Kwargs{}, env)
						object.ReleaseArgs(env, args)
						return res
					}
					// Class or other callable - fall through to general path
					// (no overflow here, so keywords and unpacks are empty).
					return general(ctx, env, val, nil)
				}
				// Not in env - try fast builtins by name
				if builtin, ok := builtins[name]; ok {
					return applyCompiledBuiltinFast(ctx, env, builtin, argFns)
				}
				// Not found: the general path evaluates the callee expression
				// and produces the identifier error from there.
				return general(ctx, env, nil, callee)
			}
		}
	}

	return func(ctx context.Context, env *object.Environment) object.Object {
		return general(ctx, env, nil, callee)
	}
}

// compileMethodCall converts a method call. The receiver, the method name and
// the argument list are compiled once; every dispatch decision (dict get,
// dict callable, string upper/lower, plain instance methods, generic path)
// depends on the evaluated receiver and stays in the closure. The overflow
// flag is a static parser annotation, so its tests fold at compile time.
func compileMethodCall(n *ast.MethodCallExpression) object.EvalFn {
	receiver := compileExpr(n.Receiver)
	name := n.Method.Value()
	argFns := compileExprs(n.Arguments)
	kwNames, kwFns := compileKeywords(n.GetKeywords(), n.GetKeywordOrder())
	unpackFns := compileExprs(n.GetArgsUnpack())
	unpackAt := n.GetArgsUnpackAt()
	var kwargsUnpackFn object.EvalFn
	if e := n.GetKwargsUnpack(); e != nil {
		kwargsUnpackFn = compileExpr(e)
	}
	hasOverflow := n.HasOverflow()

	general := func(ctx context.Context, env *object.Environment) object.Object {
		obj := receiver(ctx, env)
		if propagates(obj) {
			return obj
		}

		// Fast path for the hottest production payload access pattern:
		// dict.get(key) and dict.get(key, default) without kwargs or unpacking.
		if dict, ok := obj.(*object.Dict); ok && name == "get" &&
			!dictCallableMethodExists(dict, "get") &&
			!hasOverflow &&
			(len(argFns) == 1 || len(argFns) == 2) {
			return evalFastDictGetCompiled(ctx, dict, argFns, env)
		}

		if dict, ok := obj.(*object.Dict); ok &&
			!hasOverflow &&
			dictCallableMethodExists(dict, name) {
			return evalFastDictCallableMethodCompiled(ctx, dict, name, argFns, env)
		}

		// Fast path for the most common string method calls in hot loops.
		if len(argFns) == 0 && !hasOverflow {
			if str, ok := obj.(*object.String); ok {
				switch name {
				case "upper":
					return object.NewString(fastStringUpper(str.StringValue()))
				case "lower":
					return object.NewString(fastStringLower(str.StringValue()))
				}
			}
		}

		// Fast path for plain instance method calls, the object-oriented
		// equivalent of compileCall's per-arity paths.
		if inst, ok := obj.(*object.Instance); ok && !hasOverflow {
			if result, handled := tryEvalInstanceMethodFastCompiled(ctx, inst, name, argFns, env); handled {
				return result
			}
		}

		args := evalCompiledCallArgs(ctx, env, argFns)
		if isPropagatedError(args) {
			return args[0]
		}
		// args is borrowed from the per-root arg-buffer free-list; release on return.
		defer object.ReleaseArgs(env, args)

		// Evaluate keyword arguments
		var keywords object.Kwargs
		if len(kwFns) > 0 {
			kwVals, failed := evalKeywordValues(ctx, env, kwFns)
			if failed != nil {
				return failed
			}
			// A method defined as a plain function on the instance's class
			// binds its keywords straight from the slices.
			if inst, ok := obj.(*object.Instance); ok && len(unpackFns) == 0 && kwargsUnpackFn == nil {
				if fn := plainInstanceMethod(inst, name); fn != nil {
					res := applyUserFunctionKw(ctx, fn, prependSelf(inst, args), object.Kwargs{}, kwArgs{names: kwNames, values: kwVals}, env)
					object.ReleaseArgs(env, kwVals)
					return res
				}
			}
			keywords = object.NewKwargsFrom(kwNames, kwVals)
			object.ReleaseArgs(env, kwVals)
		}

		// Handle *args unpacking (supports multiple)
		if len(unpackFns) > 0 {
			if unpackAt != nil {
				// Out-of-order unpacks: evaluate in source order (see the
				// call-site twin in compileCall).
				var errObj object.Object
				args, errObj = mergeUnpackedArgsInOrder(ctx, env, argFns, unpackFns, unpackAt)
				if errObj != nil {
					return errObj
				}
			} else {
				var errObj object.Object
				args, errObj = appendUnpackedArgs(ctx, env, args, unpackFns)
				if errObj != nil {
					return errObj
				}
			}
		}

		// Handle **kwargs unpacking
		if kwargsUnpackFn != nil {
			kwargsVal := kwargsUnpackFn(ctx, env)
			if propagates(kwargsVal) {
				return kwargsVal
			}
			kwargsVal = object.UnwrapBuiltin(kwargsVal)
			if dict, ok := kwargsVal.(*object.Dict); ok {
				var b object.KwargsBuilder
				b.Grow(keywords.Len() + dict.Len())
				for name, v := range keywords.All() {
					b.Set(name, v)
				}
				for _, pair := range dict.All() {
					if str, ok := pair.Key.(*object.String); ok {
						if keywords.Has(str.StringValue()) {
							return duplicateKeywordError(str.StringValue())
						}
						b.Set(str.StringValue(), pair.Value)
					} else {
						return errors.NewTypeErrorTagged("keywords must be strings, not %s", getTypeName(pair.Key))
					}
				}
				keywords = b.Kwargs()
			} else {
				return errors.NewTypeErrorTagged("argument after ** must be a mapping, not %s", getTypeName(kwargsVal))
			}
		}

		return callStringMethodWithKeywords(ctx, obj, name, args, keywords, env)
	}

	// super().name(...) without star-unpacks: call the base class's method
	// directly instead of building a Super object. The universal type() method
	// is left to the general path.
	if superCall := parameterlessSuperCall(n.Receiver); superCall != nil &&
		name != "type" && len(unpackFns) == 0 && kwargsUnpackFn == nil {
		superFn := builtins["super"]
		return func(ctx context.Context, env *object.Environment) object.Object {
			if res, handled := evalSuperMethodCall(ctx, env, superCall, superFn, name, argFns, kwNames, kwFns); handled {
				return res
			}
			return general(ctx, env)
		}
	}
	return general
}

// parameterlessSuperCall returns e when it is the call super() with no
// arguments of any kind, else nil.
func parameterlessSuperCall(e ast.Expression) *ast.CallExpression {
	call, ok := e.(*ast.CallExpression)
	if !ok || len(call.Arguments) != 0 || call.HasOverflow() {
		return nil
	}
	if ident, ok := call.Function.(*ast.Identifier); !ok || ident.Value() != "super" {
		return nil
	}
	return call
}

// evalSuperMethodCall runs super().name(args, keywords) the way the super
// builtin followed by callSuperMethod would, without allocating the Super
// object. It reports handled=false, having evaluated nothing, whenever the
// general path must decide instead: super rebound by the script, any error
// the builtin would raise, or a method no base class defines.
func evalSuperMethodCall(ctx context.Context, env *object.Environment, superCall *ast.CallExpression, superFn *object.Builtin, name string, argFns []object.EvalFn, kwNames []string, kwFns []object.EvalFn) (object.Object, bool) {
	if val, found := resolveCallee(superCall, "super", env); found {
		if b, ok := val.(*object.Builtin); !ok || b != superFn {
			return nil, false
		}
	}
	clsObj, ok := env.Get("__class__")
	if !ok {
		return nil, false
	}
	cls, ok := clsObj.(*object.Class)
	if !ok || cls.BaseClass == nil {
		return nil, false
	}
	selfObj, ok := env.Get("self")
	if !ok {
		return nil, false
	}
	inst, ok := selfObj.(*object.Instance)
	if !ok {
		return nil, false
	}
	for c := inst.Class; c != cls; c = c.BaseClass {
		if c == nil {
			return nil, false
		}
	}
	member, ok := cls.BaseClass.LookupMember(name)
	if !ok {
		return nil, false
	}
	// Only a plain function is called here; static and class methods,
	// builtins and anything else go through the general path.
	fn, ok := member.(*object.Function)
	if !ok {
		return nil, false
	}
	if len(kwFns) == 0 {
		if res, handled := applyMethodFastCompiled(ctx, fn, inst, argFns, env); handled {
			return res, true
		}
	}

	args := evalCompiledCallArgs(ctx, env, argFns)
	if isPropagatedError(args) {
		return args[0], true
	}
	var kw kwArgs
	if len(kwFns) > 0 {
		kwVals, failed := evalKeywordValues(ctx, env, kwFns)
		if failed != nil {
			object.ReleaseArgs(env, args)
			return failed, true
		}
		kw = kwArgs{names: kwNames, values: kwVals}
	}
	res := applyUserFunctionKw(ctx, fn, prependSelf(inst, args), object.Kwargs{}, kw, env)
	object.ReleaseArgs(env, kw.values)
	object.ReleaseArgs(env, args)
	return res, true
}

// plainInstanceMethod returns the function a call to inst.name(...) runs when
// it is an ordinary method: a plain function on the class, not shadowed by an
// instance field. It returns nil for anything else (static and class methods,
// properties, builtins, missing names).
func plainInstanceMethod(inst *object.Instance, name string) *object.Function {
	if _, shadowed := inst.GetField(name); shadowed {
		return nil
	}
	if member, ok := inst.Class.LookupMember(name); ok {
		if fn, ok := member.(*object.Function); ok {
			return fn
		}
	}
	return nil
}

// evalFastDictGetCompiled is dict.get(key[, default]) without building an
// argument slice.
func evalFastDictGetCompiled(ctx context.Context, dict *object.Dict, argFns []object.EvalFn, env *object.Environment) object.Object {
	keyObj := argFns[0](ctx, env)
	if propagates(keyObj) {
		return keyObj
	}

	var defaultObj object.Object = NULL
	if len(argFns) == 2 {
		defaultObj = argFns[1](ctx, env)
		if propagates(defaultObj) {
			return defaultObj
		}
	}

	if keyStr, ok := keyObj.(*object.String); ok {
		if pair, exists := dict.Lookup(object.DictStringKey(keyStr.StringValue())); exists {
			return pair.Value
		}
		return defaultObj
	}

	key, rerr := evalHashKeyChecked(ctx, keyObj)
	if rerr != nil {
		return rerr
	}
	if pair, exists := dict.Lookup(key); exists {
		return pair.Value
	}
	return defaultObj
}

// evalFastDictCallableMethodCompiled calls a callable stored in a dict under
// method, as d.method(args).
func evalFastDictCallableMethodCompiled(ctx context.Context, dict *object.Dict, method string, argFns []object.EvalFn, env *object.Environment) object.Object {
	pair, ok := dict.GetByString(method)
	if !ok {
		return attributeError(dict, method)
	}

	args := evalCompiledCallArgs(ctx, env, argFns)
	if isPropagatedError(args) {
		return args[0]
	}
	// args is borrowed from the per-root arg-buffer free-list; release on return.
	defer object.ReleaseArgs(env, args)

	switch fn := pair.Value.(type) {
	case *object.Builtin:
		ctxWithEnv := SetEnvInContext(ctx, env)
		return checkResult(fn.Fn(ctxWithEnv, object.NewKwargs(nil), args...))
	case *object.Function:
		return applyFunctionWithContext(ctx, fn, args, object.Kwargs{}, env)
	case *object.LambdaFunction:
		return applyFunctionWithContext(ctx, fn, args, object.Kwargs{}, env)
	case *object.Class:
		return applyFunctionWithContext(ctx, fn, args, object.Kwargs{}, env)
	default:
		return notCallableError(fn)
	}
}

// tryEvalInstanceMethodFastCompiled is tryEvalInstanceMethodFast over
// pre-compiled arguments, with the method name supplied directly.
func tryEvalInstanceMethodFastCompiled(ctx context.Context, inst *object.Instance, name string, argFns []object.EvalFn, env *object.Environment) (object.Object, bool) {
	// An instance field of the same name shadows the class method and is called
	// without self, so leave that to callInstanceMethod.
	if _, shadowed := inst.GetField(name); shadowed {
		return nil, false
	}
	member, ok := inst.Class.LookupMember(name)
	if !ok {
		return nil, false
	}
	// Only plain functions: staticmethod, classmethod, property and bound
	// methods all bind their first argument differently.
	fn, ok := member.(*object.Function)
	if !ok {
		return nil, false
	}
	if fn.Variadic != nil || fn.Kwargs != nil || len(fn.DefaultValues) != 0 || fn.KeywordOnlyStart != 0 {
		return nil, false
	}
	nargs := len(argFns)
	if nargs > 3 {
		return nil, false
	}
	// Parameters include self, and every one must map to a slot so the argument
	// can be written directly.
	if len(fn.Parameters) != nargs+1 || len(fn.ParamSlotIndexes) != nargs+1 {
		return nil, false
	}

	switch nargs {
	case 0:
		return applyUserFunctionDirect(ctx, fn, inst), true
	case 1:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		return applyUserFunction2(ctx, fn, inst, a0), true
	case 2:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		a1 := argFns[1](ctx, env)
		if object.IsError(a1) {
			return a1, true
		}
		return applyUserFunctionN(ctx, fn, inst, a0, a1), true
	default:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		a1 := argFns[1](ctx, env)
		if object.IsError(a1) {
			return a1, true
		}
		a2 := argFns[2](ctx, env)
		if object.IsError(a2) {
			return a2, true
		}
		return applyUserFunctionN(ctx, fn, inst, a0, a1, a2), true
	}
}

// applyMethodFastCompiled calls fn with self and up to three pre-compiled
// positional arguments through the per-arity paths, when fn's signature lets
// every argument go straight into a parameter slot. It repeats the tail of
// tryEvalInstanceMethodFastCompiled on purpose: having that function call this
// one instead measured 1-2.5% slower on plain method calls.
func applyMethodFastCompiled(ctx context.Context, fn *object.Function, inst *object.Instance, argFns []object.EvalFn, env *object.Environment) (object.Object, bool) {
	if fn.Variadic != nil || fn.Kwargs != nil || len(fn.DefaultValues) != 0 || fn.KeywordOnlyStart != 0 {
		return nil, false
	}
	nargs := len(argFns)
	if nargs > 3 {
		return nil, false
	}
	// Parameters include self, and every one must map to a slot so the argument
	// can be written directly.
	if len(fn.Parameters) != nargs+1 || len(fn.ParamSlotIndexes) != nargs+1 {
		return nil, false
	}

	switch nargs {
	case 0:
		return applyUserFunctionDirect(ctx, fn, inst), true
	case 1:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		return applyUserFunction2(ctx, fn, inst, a0), true
	case 2:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		a1 := argFns[1](ctx, env)
		if object.IsError(a1) {
			return a1, true
		}
		return applyUserFunctionN(ctx, fn, inst, a0, a1), true
	default:
		a0 := argFns[0](ctx, env)
		if object.IsError(a0) {
			return a0, true
		}
		a1 := argFns[1](ctx, env)
		if object.IsError(a1) {
			return a1, true
		}
		a2 := argFns[2](ctx, env)
		if object.IsError(a2) {
			return a2, true
		}
		return applyUserFunctionN(ctx, fn, inst, a0, a1, a2), true
	}
}

// compileFunctionStatement converts a def statement. The body is not
// compiled here: functionBody compiles it on the first call and caches the
// closure on the body's AST node, so a library that defines a hundred
// functions and has two of them called retains closures for two. Decorators
// and parameter defaults are compiled now, since they run at definition.
func compileFunctionStatement(n *ast.FunctionStatement) object.EvalFn {
	defaults := compileDefaults(n.Function.GetDefaultValues())
	decorators := make([]object.EvalFn, len(n.GetDecorators()))
	for i, d := range n.GetDecorators() {
		decorators[i] = compileExpr(d)
	}
	name := n.Name.Value()
	// Generator functions compile to a resumable plan instead of a body.
	var plan *genPlan
	var generatorPlan any
	if containsYield(n.Function.Body) {
		plan = buildGeneratorPlan(n.Function.Body)
		plan.name = n.Name.Value()
		generatorPlan = plan
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		localSlots, localSlotNames := analyzeFunctionLocals(n)
		resolved, fail := resolveDefaults(ctx, env, n.Function.Parameters, defaults)
		if fail != nil {
			return fail
		}
		fn := &object.Function{
			Name:             name,
			Parameters:       n.Function.Parameters,
			DefaultValues:    n.Function.GetDefaultValues(),
			Variadic:         n.Function.GetVariadic(),
			Kwargs:           n.Function.GetKwargs(),
			KeywordOnlyStart: n.Function.GetKeywordOnlyStart() + 1,
			PositionalOnly:   n.Function.GetPositionalOnly(),
			Body:             n.Function.Body,
			Env:              env,
			LocalSlots:       localSlots,
			LocalSlotNames:   localSlotNames,
			ParamSlotIndexes: n.Function.ParamSlotIndexes,
			ReuseCallEnv:     !n.Function.HasNestedFunc,
			CompiledDefaults: defaults,
			ResolvedDefaults: resolved,
			CompilerOwned:    true,
			GeneratorPlan:    generatorPlan,
		}
		// Functions can hold each other through their defaults, out of reach
		// of any counted container, so their memory is accounted.
		object.TrackAlloc(fn, functionObjectSize)
		var result object.Object = fn
		for i := len(decorators) - 1; i >= 0; i-- {
			dec := decorators[i](ctx, env)
			if propagates(dec) {
				return dec
			}
			result = applyFunctionWithContext(ctx, dec, []object.Object{result}, object.Kwargs{}, env)
			if propagates(result) {
				return result
			}
			// If the decorator returned a Function with a different name, rename it
			// so class method lookup (which keys by Function.Name) still works.
			if wrapped, ok := result.(*object.Function); ok && wrapped.Name != fn.Name {
				wrapped.Name = fn.Name
			}
		}
		env.Set(name, result)
		return result
	}
}

// compileLambda converts a lambda. Its expression body is compiled once and
// stored on every LambdaFunction the node creates.
func compileLambda(n *ast.Lambda) object.EvalFn {
	body := compileExpr(n.Body)
	defaults := compileDefaults(n.GetDefaultValues())
	return func(ctx context.Context, env *object.Environment) object.Object {
		localSlots, localSlotNames := analyzeLambdaLocals(n)
		resolved, fail := resolveDefaults(ctx, env, n.Parameters, defaults)
		if fail != nil {
			return fail
		}
		fn := &object.LambdaFunction{
			Parameters:       n.Parameters,
			DefaultValues:    n.GetDefaultValues(),
			Variadic:         n.GetVariadic(),
			Kwargs:           n.GetKwargs(),
			KeywordOnlyStart: n.GetKeywordOnlyStart() + 1,
			PositionalOnly:   n.GetPositionalOnly(),
			Body:             n.Body,
			Env:              env,
			LocalSlots:       localSlots,
			LocalSlotNames:   localSlotNames,
			ParamSlotIndexes: n.ParamSlotIndexes,
			ReuseCallEnv:     !n.HasNestedFunc,
			CompiledBody:     body,
			CompiledDefaults: defaults,
			ResolvedDefaults: resolved,
		}
		object.TrackAlloc(fn, lambdaObjectSize)
		return fn
	}
}

// functionObjectSize and lambdaObjectSize approximate the memory of the
// function object a def or lambda creates.
const (
	functionObjectSize = int64(unsafe.Sizeof(object.Function{})) + 16
	lambdaObjectSize   = int64(unsafe.Sizeof(object.LambdaFunction{})) + 16
	// classObjectSize is a class statement's class, its method map header
	// and its class-body environment.
	classObjectSize = int64(unsafe.Sizeof(object.Class{})+unsafe.Sizeof(object.Environment{})) + 64
)

// evalCompiledExpressions evaluates compiled expressions in order: on the
// first propagating value it returns the one-element sentinel slice (see
// isPropagatedError).
func evalCompiledExpressions(ctx context.Context, env *object.Environment, fns []object.EvalFn) []object.Object {
	if len(fns) == 0 {
		return nil
	}
	result := make([]object.Object, len(fns))
	for i := range fns {
		evaluated := fns[i](ctx, env)
		if propagates(evaluated) {
			return []object.Object{evaluated}
		}
		result[i] = evaluated
	}
	return result
}

func compileListLiteral(n *ast.ListLiteral) object.EvalFn {
	elements := compileExprs(n.Elements)
	starred := make([]bool, len(n.Elements))
	for i, e := range n.Elements {
		_, starred[i] = e.(*ast.StarredElement)
	}
	hasStar := hasTrue(starred)
	// Every element expression, starred or not, gets a slot; a starred
	// literal builds a second array of the same size to splice into.
	slots := len(elements)
	if hasStar {
		slots *= 2
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		// Refuse an oversized literal before running its expressions. A
		// literal within every limit, with accounting off, skips both the
		// check and the tracking for one atomic load.
		bounded := !object.SlotsWithin(slots)
		if bounded {
			if errObj := checkElementCount(slots); errObj != nil {
				return errObj
			}
		}
		vals := evalCompiledExpressions(ctx, env, elements)
		if isPropagatedError(vals) {
			return vals[0]
		}
		if bounded {
			object.TrackSlice(vals)
		}
		if !hasStar {
			return &object.List{Elements: vals}
		}
		// Splice starred elements' iterables into place.
		out := make([]object.Object, 0, len(vals))
		object.TrackSlice(out)
		for i, v := range vals {
			if !starred[i] {
				out = append(out, v)
				continue
			}
			elems, ok, rerr := iterableToSliceChecked(ctx, v, env)
			if rerr != nil {
				return rerr
			}
			if !ok {
				return errors.NewTypeErrorTagged("argument after * must be an iterable, not %s", getTypeName(v))
			}
			var errObj object.Object
			if out, errObj = appendElements(out, elems...); errObj != nil {
				return errObj
			}
		}
		return &object.List{Elements: out}
	}
}

func compileTupleLiteral(n *ast.TupleLiteral) object.EvalFn {
	elements := compileExprs(n.Elements)
	starred := make([]bool, len(n.Elements))
	for i, e := range n.Elements {
		_, starred[i] = e.(*ast.StarredElement)
	}
	hasStar := hasTrue(starred)
	slots := len(elements)
	if hasStar {
		slots *= 2
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		bounded := !object.SlotsWithin(slots)
		if bounded {
			if errObj := checkElementCount(slots); errObj != nil {
				return errObj
			}
		}
		vals := evalCompiledExpressions(ctx, env, elements)
		if isPropagatedError(vals) {
			return vals[0]
		}
		if bounded {
			object.TrackSlice(vals)
		}
		if !hasStar {
			return &object.Tuple{Elements: vals}
		}
		// Splice starred elements' iterables into place: (1, *xs, 4).
		out := make([]object.Object, 0, len(vals))
		object.TrackSlice(out)
		for i, v := range vals {
			if !starred[i] {
				out = append(out, v)
				continue
			}
			elems, ok, rerr := iterableToSliceChecked(ctx, v, env)
			if rerr != nil {
				return rerr
			}
			if !ok {
				return errors.NewTypeErrorTagged("argument after * must be an iterable, not %s", getTypeName(v))
			}
			var errObj object.Object
			if out, errObj = appendElements(out, elems...); errObj != nil {
				return errObj
			}
		}
		return &object.Tuple{Elements: out}
	}
}

func compileSetLiteral(n *ast.SetLiteral) object.EvalFn {
	elements := compileExprs(n.Elements)
	starred := make([]bool, len(n.Elements))
	for i, e := range n.Elements {
		_, starred[i] = e.(*ast.StarredElement)
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		bounded := !object.SlotsWithin(len(elements))
		if bounded {
			if errObj := checkElementCount(len(elements)); errObj != nil {
				return errObj
			}
		}
		vals := evalCompiledExpressions(ctx, env, elements)
		if isPropagatedError(vals) {
			return vals[0]
		}
		if bounded {
			object.TrackSlice(vals)
		}
		s := object.NewSetSized(len(vals))
		for i, elem := range vals {
			if starred[i] {
				elems, ok, rerr := iterableToSliceChecked(ctx, elem, env)
				if rerr != nil {
					return rerr
				}
				if !ok {
					return errors.NewTypeErrorTagged("argument after * must be an iterable, not %s", getTypeName(elem))
				}
				for _, e := range elems {
					if err := evalSetAdd(ctx, s, e); err != nil {
						return err
					}
				}
				continue
			}
			if err := evalSetAdd(ctx, s, elem); err != nil {
				return err
			}
		}
		return s
	}
}

func compileDictLiteral(n *ast.DictLiteral) object.EvalFn {
	pairKeys := make([]object.EvalFn, len(n.Pairs))
	pairValues := make([]object.EvalFn, len(n.Pairs))
	for i, pairNode := range n.Pairs {
		if pairNode.Key != nil {
			pairKeys[i] = compileExpr(pairNode.Key)
		}
		pairValues[i] = compileExpr(pairNode.Value)
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		if len(pairKeys) == 0 {
			return object.NewDict()
		}
		// The dict is presized to the literal's entries, **mappings
		// included, so that count is checked before any is evaluated.
		if !object.SlotsWithin(len(pairKeys)) {
			if errObj := checkDictSize(len(pairKeys)); errObj != nil {
				return errObj
			}
		}
		result := object.NewDictSized(len(pairKeys))

		for i := range pairKeys {
			// A nil key marks a {**mapping} entry: merge its pairs in
			// place, so later entries still override earlier ones.
			if n.Pairs[i].Key == nil {
				mv := pairValues[i](ctx, env)
				if propagates(mv) {
					return mv
				}
				if md, isDict := mv.(*object.Dict); isDict {
					if errObj := checkDictMerge(result, md); errObj != nil {
						return errObj
					}
					result.StoreFrom(md)
					continue
				}
				// Mapping instances (defaultdict, Counter, ...): copy via
				// keys() + __getitem__, as dict(mapping) does.
				if mInst, isInst := mv.(*object.Instance); isInst {
					if _, hasKeys := mInst.Class.LookupMember("keys"); hasKeys {
						keysObj := callDunderMethodFn(ctx, mInst, "keys", nil, env)
						if propagates(keysObj) {
							return keysObj
						}
						keys, ok, rerr := iterableToSliceChecked(ctx, keysObj, env)
						if rerr != nil {
							return rerr
						}
						if !ok {
							return errors.NewTypeErrorTagged("argument after ** must be a mapping, not %s", getTypeName(mv))
						}
						for _, k := range keys {
							v := callDunderMethodFn(ctx, mInst, "__getitem__", []object.Object{k}, env)
							if v == nil {
								return errors.NewTypeErrorTagged("mapping with __getitem__, got %s", getTypeName(mv))
							}
							if propagates(v) {
								return v
							}
							hk, herr := evalHashKeyChecked(ctx, k)
							if herr != nil {
								return herr
							}
							if errObj := checkDictGrowth(result, hk); errObj != nil {
								return errObj
							}
							result.Store(hk, k, v)
						}
						continue
					}
				}
				return errors.NewTypeErrorTagged("argument after ** must be a dict, not %s", getTypeName(mv))
			}
			key := pairKeys[i](ctx, env)
			if propagates(key) {
				return key
			}

			value := pairValues[i](ctx, env)
			if propagates(value) {
				return value
			}

			hk, raised := evalHashKeyChecked(ctx, key)
			if raised != nil {
				return raised
			}
			if errObj := checkDictGrowth(result, hk); errObj != nil {
				return errObj
			}
			result.Store(hk, key, value)
		}

		return result
	}
}

func compileSlice(n *ast.SliceExpression) object.EvalFn {
	left := compileExpr(n.Left)
	var startFn, endFn, stepFn object.EvalFn
	if n.Start != nil {
		startFn = compileExpr(n.Start)
	}
	if n.End != nil {
		endFn = compileExpr(n.End)
	}
	if n.GetStep() != nil {
		stepFn = compileExpr(n.GetStep())
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		leftVal := left(ctx, env)
		if propagates(leftVal) {
			return leftVal
		}

		var start, end, step int64
		var hasStart, hasEnd, hasStep bool
		step = 1 // default step

		if startFn != nil {
			startObj := startFn(ctx, env)
			if propagates(startObj) {
				return startObj
			}
			s, has, err := sliceBound(startObj)
			if err != nil {
				return err
			}
			start = s
			hasStart = has
		}

		if endFn != nil {
			endObj := endFn(ctx, env)
			if propagates(endObj) {
				return endObj
			}
			e, has, err := sliceBound(endObj)
			if err != nil {
				return err
			}
			end = e
			hasEnd = has
		}

		if stepFn != nil {
			stepObj := stepFn(ctx, env)
			if propagates(stepObj) {
				return stepObj
			}
			s, has, err := sliceBound(stepObj)
			if err != nil {
				return err
			}
			if has {
				step = s
				hasStep = true
				if step == 0 {
					return sliceStepZeroError()
				}
			}
		}

		switch obj := leftVal.(type) {
		case *object.Instance:
			// Python hands the slice object to __getitem__; the compiled
			// fast path for builtin sequences does not apply here.
			sliceObj := &object.Slice{Start: nil, End: nil, Step: nil}
			if hasStart {
				sliceObj.Start = object.NewInteger(start)
			}
			if hasEnd {
				sliceObj.End = object.NewInteger(end)
			}
			if hasStep {
				sliceObj.Step = object.NewInteger(step)
			}
			return evalIndexExpression(ctx, obj, sliceObj, false)
		case *object.List:
			return sliceList(obj.Elements, start, end, step, hasStart, hasEnd)
		case *object.Tuple:
			result := sliceList(obj.Elements, start, end, step, hasStart, hasEnd)
			if list, ok := result.(*object.List); ok {
				return &object.Tuple{Elements: list.Elements}
			}
			return result
		case *object.String:
			elements := sliceString(obj.StringValue(), start, end, step, hasStart, hasEnd)
			return object.NewSubstring(elements, obj.StringValue())
		case *object.Bytes:
			return sliceBytes(obj, start, end, step, hasStart, hasEnd)
		case *object.FloatArray:
			return sliceFloatArray(obj, start, end, step, hasStart, hasEnd)
		case *object.Iterator:
			if _, _, _, isRange := obj.RangeObject(); isRange {
				if !hasStep {
					step = 1
				}
				return rangeSlice(obj, start, end, step, hasStart, hasEnd)
			}
			return errors.NewTypeErrorTagged("'%s' object is not subscriptable", getTypeName(leftVal))
		default:
			return &object.Exception{
				Message:       fmt.Sprintf("'%s' object is not subscriptable", getTypeName(leftVal)),
				ExceptionType: object.ExceptionTypeTypeError,
				Raised:        true,
			}
		}
	}
}

func compileAugmentedAssign(n *ast.AugmentedAssignStatement) object.EvalFn {
	target := n.Left
	if target == nil {
		target = n.Name
	}
	if target == nil {
		errObj := errors.NewSyntaxError("invalid augmented assignment target")
		return func(ctx context.Context, env *object.Environment) object.Object {
			return errObj
		}
	}
	valueFn := compileExpr(n.Value)
	op := n.Operator

	// Subscript and attribute targets evaluate their container and key once,
	// then read, operate and write through those operands, as Python does:
	// `d[k()] += v` calls k() a single time.
	if idx, ok := target.(*ast.IndexExpression); ok {
		return func(ctx context.Context, env *object.Environment) object.Object {
			ops, errObj := evalAugIndexOperands(ctx, idx, env)
			if errObj != nil {
				return errObj
			}
			currentVal := ops.read(ctx, idx.IsDotAccess)
			if propagates(currentVal) {
				return currentVal
			}
			newVal := valueFn(ctx, env)
			if propagates(newVal) {
				return newVal
			}
			result, done, errObj := applyAugmentedOp(ctx, op, currentVal, newVal, env)
			if errObj != nil {
				return errObj
			}
			if done {
				// The item was changed in place, but Python still stores it
				// back: t[0] += [x] on a tuple extends the list, then raises.
				if _, isTuple := ops.obj.(*object.Tuple); isTuple && !idx.IsDotAccess {
					if err := ops.write(ctx, false, currentVal); err != nil {
						return assignErrorToObject(err)
					}
				}
				return NULL
			}
			if err := ops.write(ctx, idx.IsDotAccess, result); err != nil {
				return assignErrorToObject(err)
			}
			return NULL
		}
	}

	targetFn := compileExpr(target)
	finish := func(ctx context.Context, env *object.Environment, currentVal object.Object) object.Object {
		newVal := valueFn(ctx, env)
		if propagates(newVal) {
			return newVal
		}
		result, done, errObj := applyAugmentedOp(ctx, op, currentVal, newVal, env)
		if errObj != nil {
			return errObj
		}
		if done {
			return NULL
		}
		if err := assignToExpression(ctx, target, result, env); err != nil {
			return assignErrorToObject(err)
		}
		return NULL
	}

	// Integer fast path for a name target and an integer-shaped value
	// (t += i, i += 1, t += i * 2): the value is computed unboxed and only the
	// result is boxed. Anything else, including overflow, takes finish, which
	// recomputes the side-effect-free value on the general path.
	if _, isName := target.(*ast.Identifier); isName && ast.IsIntResultOp(op.BaseOp()) {
		if valueInt := compileIntOperand(n.Value); valueInt != nil {
			baseOp := op.BaseOp()
			return func(ctx context.Context, env *object.Environment) object.Object {
				currentVal := targetFn(ctx, env)
				if propagates(currentVal) {
					return currentVal
				}
				if cur, ok := currentVal.(*object.Integer); ok {
					if v, ok := valueInt(env); ok {
						if r, ok := applyIntFastOp(baseOp, cur.IntValue(), v); ok {
							if err := assignToExpression(ctx, target, object.NewInteger(r), env); err != nil {
								return assignErrorToObject(err)
							}
							return NULL
						}
					}
				}
				return finish(ctx, env, currentVal)
			}
		}
	}

	return func(ctx context.Context, env *object.Environment) object.Object {
		currentVal := targetFn(ctx, env)
		if propagates(currentVal) {
			return currentVal
		}
		return finish(ctx, env, currentVal)
	}
}

// applyAugmentedOp computes current op= value. done reports that the
// operation mutated current in place (list +=, dict |=, set ops), so the
// caller has nothing to store; otherwise result is the value to assign.
func applyAugmentedOp(ctx context.Context, op ast.Op, currentVal, newVal object.Object, env *object.Environment) (result object.Object, done bool, errObj object.Object) {
	// Fast path: string += string, int += int
	if op == ast.OpAddEq {
		if cur, ok := currentVal.(*object.String); ok {
			if r, ok := newVal.(*object.String); ok {
				if errObj := checkConcat(len(cur.StringValue()) + len(r.StringValue())); errObj != nil {
					return nil, false, errObj
				}
				return object.NewString(cur.StringValue() + r.StringValue()), false, nil
			}
		}
		if cur, ok := currentVal.(*object.Integer); ok {
			if r, ok := newVal.(*object.Integer); ok {
				// On overflow fall through so evalInfixExpression raises
				// OverflowError, as t = t + v does.
				if sum, ok := addOv(cur.IntValue(), r.IntValue()); ok {
					return object.NewInteger(sum), false, nil
				}
			}
		}
	}

	// Fast path: dict |= dict merges into the left dict in place (PEP 584), so
	// other references to the same dict observe the update, matching Python.
	if op == ast.OpBitOrEq {
		if cur, ok := currentVal.(*object.Dict); ok {
			if r, ok := newVal.(*object.Dict); ok {
				if errObj := checkDictMerge(cur, r); errObj != nil {
					return nil, false, errObj
				}
				cur.StoreFrom(r)
				return nil, true, nil
			}
			// dict |= an iterable of key/value pairs updates in place.
			if _, isInst := newVal.(*object.Instance); !isInst {
				if elems, isIter, rerr := iterableToSliceChecked(ctx, newVal, env); rerr != nil {
					return nil, false, rerr
				} else if isIter {
					if errObj := storeDictPairs(ctx, cur, elems, env); errObj != nil {
						return nil, false, errObj
					}
					return nil, true, nil
				}
			}
		}
	}

	// Fast path: list += list extends and list *= n repeats in place, since
	// Python's list iadd/imul mutate and aliases observe the update.
	if cur, ok := currentVal.(*object.List); ok {
		switch op {
		case ast.OpAddEq:
			r, ok := newVal.(*object.List)
			if !ok {
				// list += any iterable extends in place (a tuple, a str, a
				// generator, ...), as Python's list.__iadd__ does.
				elems, isIter, rerr := iterableToSliceChecked(ctx, newVal, env)
				if rerr != nil {
					return nil, false, rerr
				}
				if isIter {
					r, ok = &object.List{Elements: elems}, true
				}
			}
			if ok {
				elements, errObj := appendElements(cur.Elements, r.Elements...)
				if errObj != nil {
					return nil, false, errObj
				}
				cur.Elements = elements
				return nil, true, nil
			}
		case ast.OpMulEq:
			if r, ok := boolAsInt(newVal).(*object.Integer); ok {
				elements, errObj := repeatElements(cur.Elements, r.IntValue())
				if errObj != nil {
					return nil, false, errObj
				}
				cur.Elements = elements
				return nil, true, nil
			}
		}
	}

	// Fast path: set augmented operators mutate in place, matching Python
	// (set __ior__ and friends are in-place updates).
	if cur, ok := currentVal.(*object.Set); ok {
		if r, ok := newVal.(*object.Set); ok {
			switch op {
			case ast.OpBitOrEq:
				if errObj := checkSetMerge(cur, r); errObj != nil {
					return nil, false, errObj
				}
				cur.InPlaceUnion(r)
				return nil, true, nil
			case ast.OpBitAndEq:
				cur.InPlaceIntersection(r)
				return nil, true, nil
			case ast.OpSubEq:
				cur.InPlaceDifference(r)
				return nil, true, nil
			case ast.OpBitXorEq:
				if errObj := checkSetMerge(cur, r); errObj != nil {
					return nil, false, errObj
				}
				cur.InPlaceSymmetricDifference(r)
				return nil, true, nil
			}
		}
	}

	baseOp := op.BaseOp()
	if baseOp == op {
		return nil, false, errors.NewError("unknown augmented assignment operator: %s", op)
	}
	// An instance updating itself in place (__iadd__ and friends) returns
	// the value to assign, as in Python; without one, x op= y is x = x op y.
	if inst, ok := currentVal.(*object.Instance); ok {
		if name, ok := inPlaceDunder[baseOp]; ok {
			if method, has := inst.Class.Methods[name]; has {
				result = applyFunctionWithContext(ctx, method, []object.Object{inst, newVal}, object.Kwargs{}, env)
				if propagates(result) {
					return nil, false, result
				}
				return result, false, nil
			}
		}
	}
	result = evalInfixExpression(ctx, baseOp, currentVal, newVal, env)
	if propagates(result) {
		// Python names the augmented operator in the TypeError: "for -=".
		if e, ok := result.(*object.Error); ok && e.ExceptionType == object.ExceptionTypeTypeError {
			e.Message = strings.Replace(e.Message, "for "+baseOp.String()+":", "for "+op.String()+":", 1)
		}
		return nil, false, result
	}
	return result, false, nil
}

// inPlaceDunder maps an operator to the dunder an instance implements to
// apply its augmented assignment in place.
var inPlaceDunder = map[ast.Op]string{
	ast.OpAdd:      "__iadd__",
	ast.OpSub:      "__isub__",
	ast.OpMul:      "__imul__",
	ast.OpDiv:      "__itruediv__",
	ast.OpFloorDiv: "__ifloordiv__",
	ast.OpMod:      "__imod__",
	ast.OpBitOr:    "__ior__",
	ast.OpBitAnd:   "__iand__",
}

// augIndexOperands are the operands of a subscript or attribute target,
// evaluated once per augmented assignment.
type augIndexOperands struct {
	obj, index object.Object
	// A 2-D float array element (`fa[i][j] += v`) is addressed directly:
	// reading fa[i] yields a copy of the row, so a write through it would be
	// lost. fa is nil for every other target.
	fa       *object.FloatArray
	row, col *object.Integer
}

// evalAugIndexOperands evaluates the target's sub-expressions exactly once.
// For a nested subscript it evaluates the base and inner key, then resolves
// the inner subscript itself unless the base is a 2-D float array.
func evalAugIndexOperands(ctx context.Context, t *ast.IndexExpression, env *object.Environment) (augIndexOperands, object.Object) {
	var ops augIndexOperands
	if inner, ok := t.Left.(*ast.IndexExpression); ok {
		base := fixErrorPos(ctx, cachedExpr(&inner.TargetSlots().Left, inner.Left)(ctx, env), inner.Left.Line())
		if propagates(base) {
			return ops, base
		}
		innerKey := cachedExpr(&inner.TargetSlots().Index, inner.Index)(ctx, env)
		if propagates(innerKey) {
			return ops, innerKey
		}
		key := cachedExpr(&t.TargetSlots().Index, t.Index)(ctx, env)
		if propagates(key) {
			return ops, key
		}
		if fa, ok := base.(*object.FloatArray); ok && fa.Is2D() {
			row, rowOK := innerKey.(*object.Integer)
			col, colOK := key.(*object.Integer)
			if !rowOK || !colOK {
				return ops, errors.NewTypeErrorTagged("float_array index must be integer")
			}
			ops.fa, ops.row, ops.col = fa, row, col
			return ops, nil
		}
		obj := evalIndexExpression(ctx, base, innerKey, inner.IsDotAccess)
		if propagates(obj) {
			return ops, obj
		}
		ops.obj, ops.index = obj, key
		return ops, nil
	}
	obj := fixErrorPos(ctx, cachedExpr(&t.TargetSlots().Left, t.Left)(ctx, env), t.Left.Line())
	if propagates(obj) {
		return ops, obj
	}
	key := cachedExpr(&t.TargetSlots().Index, t.Index)(ctx, env)
	if propagates(key) {
		return ops, key
	}
	ops.obj, ops.index = obj, key
	return ops, nil
}

// read returns the target's current value.
func (ops *augIndexOperands) read(ctx context.Context, isDotAccess bool) object.Object {
	if ops.fa != nil {
		rowObj := evalIndexExpression(ctx, ops.fa, ops.row, false)
		if propagates(rowObj) {
			return rowObj
		}
		return evalIndexExpression(ctx, rowObj, ops.col, false)
	}
	return evalIndexExpression(ctx, ops.obj, ops.index, isDotAccess)
}

// write stores the result in the target.
func (ops *augIndexOperands) write(ctx context.Context, isDotAccess bool, value object.Object) error {
	if ops.fa != nil {
		return assignNestedFloatArrayValue(ops.fa, ops.row, ops.col, value)
	}
	return assignIndexValue(ctx, isDotAccess, ops.obj, ops.index, value)
}

func compileMultipleAssign(n *ast.MultipleAssignStatement) object.EvalFn {
	// a, b = x, y with one value per name: evaluate every value, then assign,
	// without building the tuple in between.
	if tl, ok := n.Value.(*ast.TupleLiteral); ok && n.StarredIndex < 0 && len(tl.Elements) == len(n.Names) && len(n.Names) <= 4 {
		plain := true
		for _, e := range tl.Elements {
			if _, starred := e.(*ast.StarredElement); starred {
				plain = false
			}
		}
		if plain {
			valueFns := compileExprs(tl.Elements)
			return func(ctx context.Context, env *object.Environment) object.Object {
				var vals [4]object.Object
				for i, fn := range valueFns {
					val := fn(ctx, env)
					if propagates(val) {
						return val
					}
					vals[i] = val
				}
				for i, name := range n.Names {
					env.Set(name.Value(), vals[i])
				}
				return NULL
			}
		}
	}

	valueFn := compileExpr(n.Value)
	return func(ctx context.Context, env *object.Environment) object.Object {
		val := valueFn(ctx, env)
		if propagates(val) {
			return val
		}

		var elements []object.Object

		// Value can be a list or tuple; any other iterable (including class
		// instances with __iter__) is materialized, with a raise from the
		// iterator protocol propagating — Python unpacks any iterable.
		switch v := val.(type) {
		case *object.List:
			elements = v.Elements
		case *object.Tuple:
			elements = v.Elements
		default:
			elems, ok, rerr := iterableToSliceChecked(ctx, val, env)
			if rerr != nil {
				return rerr
			}
			if !ok {
				return &object.Error{
					Message:       fmt.Sprintf("cannot unpack non-iterable %s object", getTypeName(val)),
					ExceptionType: object.ExceptionTypeTypeError,
				}
			}
			elements = elems
		}

		// Handle starred unpacking
		if n.StarredIndex >= 0 {
			// With starred unpacking: a, *b, c = [1, 2, 3, 4, 5]
			// Need at least (len(names) - 1) elements
			minElements := len(n.Names) - 1
			if len(elements) < minElements {
				return errors.NewValueError("not enough values to unpack (expected at least %d, got %d)", minElements, len(elements))
			}

			// Assign elements before the starred variable
			for i := 0; i < n.StarredIndex; i++ {
				env.Set(n.Names[i].Value(), elements[i])
			}

			// Calculate how many elements go to the starred variable
			elementsAfterStar := len(n.Names) - n.StarredIndex - 1
			starStart := n.StarredIndex
			starEnd := len(elements) - elementsAfterStar

			// Assign starred variable: a new list, never a view of the
			// value being unpacked.
			starredElements := make([]object.Object, starEnd-starStart)
			copy(starredElements, elements[starStart:starEnd])
			env.Set(n.Names[n.StarredIndex].Value(), &object.List{Elements: starredElements})

			// Assign elements after the starred variable
			for i := 0; i < elementsAfterStar; i++ {
				nameIdx := n.StarredIndex + 1 + i
				elemIdx := starEnd + i
				env.Set(n.Names[nameIdx].Value(), elements[elemIdx])
			}
		} else {
			// No starred unpacking - exact length match required
			if len(elements) != len(n.Names) {
				if len(elements) > len(n.Names) {
					return errors.NewValueError("too many values to unpack (expected %d, got %d)", len(n.Names), len(elements))
				}
				return errors.NewValueError("not enough values to unpack (expected %d, got %d)", len(n.Names), len(elements))
			}

			// Assign each value
			for i, name := range n.Names {
				env.Set(name.Value(), elements[i])
			}
		}

		return NULL
	}
}

func compileFString(n *ast.FStringLiteral) object.EvalFn {
	exprFns := compileExprs(n.Expressions)
	return func(ctx context.Context, env *object.Environment) object.Object {
		var builder strings.Builder

		// Pre-allocate capacity to reduce reallocations
		// Estimate base size from static parts plus some buffer for expressions
		estimatedSize := 0
		for _, part := range n.Parts {
			estimatedSize += len(part)
		}
		// Add buffer for formatted expressions (rough estimate)
		estimatedSize += len(exprFns) * 16
		builder.Grow(estimatedSize)

		conversions := n.GetConversions()
		specs := n.GetFormatSpecs()
		debugTexts := n.GetDebugTexts()
		for i, part := range n.Parts {
			builder.WriteString(part)
			if i < len(exprFns) {
				exprResult := exprFns[i](ctx, env)
				if propagates(exprResult) {
					return exprResult
				}
				spec := ""
				if specs != nil && i < len(specs) {
					spec = specs[i]
				}
				conv := ""
				if conversions != nil && i < len(conversions) {
					conv = conversions[i]
				}
				debugText := ""
				if debugTexts != nil && i < len(debugTexts) {
					debugText = debugTexts[i]
				}
				// Nested spec fields ({x:>{w}}) resolve against the enclosing
				// scope before formatting.
				if strings.Contains(spec, "{") {
					expanded, serr := expandNestedSpecFields(ctx, spec, env)
					if serr != nil {
						return serr
					}
					spec = expanded
				}
				if debugText != "" {
					// f"{x=}" debug: the prefix is written verbatim, then the
					// value as usual, except that with neither a conversion nor
					// a spec it is shown with repr() (Python's rule).
					builder.WriteString(debugText)
					if conv == "" && spec == "" {
						conv = "r"
					}
				}
				var formatted string
				if conv != "" {
					// Explicit !r/!s/!a conversion: render to its string form,
					// then apply the spec. Raises from dunders propagate.
					rendered, rerr := renderConvertedValue(ctx, exprResult, conv, env)
					if rerr != nil {
						return rerr
					}
					var ferr object.Object
					if formatted, ferr = formatWithSpec(object.NewString(rendered), spec); ferr != nil {
						return ferr
					}
				} else if isPlainFormattable(exprResult) {
					// Hot path: numbers and strings take the spec directly.
					var ferr object.Object
					if formatted, ferr = formatWithSpec(exprResult, spec); ferr != nil {
						return ferr
					}
				} else {
					// Instances may define __format__; other types render
					// with str semantics and reject a non-empty spec.
					rendered, rerr := formatValueChecked(ctx, exprResult, spec, env)
					if rerr != nil {
						return rerr
					}
					formatted = rendered
				}
				builder.WriteString(formatted)
			}
		}

		return object.NewString(builder.String())
	}
}

// compiledClause is a comprehension's additional `for` clause with its
// iterable and optional condition pre-compiled.
type compiledClause struct {
	iterable  object.EvalFn
	condition object.EvalFn // nil when the clause has no `if`
	variables []ast.Expression
}

func compiledClauses(clauses []ast.ComprehensionClause) []compiledClause {
	if len(clauses) == 0 {
		return nil
	}
	out := make([]compiledClause, len(clauses))
	for i, c := range clauses {
		out[i].iterable = compileExpr(c.Iterable)
		if c.Condition != nil {
			out[i].condition = compileExpr(c.Condition)
		}
		out[i].variables = c.Variables
	}
	return out
}

// evalCompiledAdditionalClauses runs a comprehension's remaining for/if
// clauses from idx, calling action for each combination that passes.
func evalCompiledAdditionalClauses(ctx context.Context, clauses []compiledClause, idx int, env *object.Environment, action func() object.Object) object.Object {
	if idx >= len(clauses) {
		return action()
	}
	c := clauses[idx]
	iterable := c.iterable(ctx, env)
	if propagates(iterable) {
		return iterable
	}
	return iterateObject(ctx, iterable, func(element object.Object) object.Object {
		if err := setForVariables(c.variables, element, env); err != nil {
			return assignErrorToObject(err)
		}
		if c.condition != nil {
			cond := c.condition(ctx, env)
			if propagates(cond) {
				return cond
			}
			truthy, errObj := evalTruthy(ctx, cond, env)
			if errObj != nil {
				return errObj
			}
			if !truthy {
				return nil
			}
		}
		return evalCompiledAdditionalClauses(ctx, clauses, idx+1, env, action)
	})
}

// comprehensionFastVar reports whether the comprehension qualifies for the
// single-identifier fast path: no additional clauses and one plain identifier
// variable. Both are static properties of the node.
func comprehensionFastVar(variables []ast.Expression, additional int) *ast.Identifier {
	if additional > 0 || len(variables) != 1 {
		return nil
	}
	ident, _ := variables[0].(*ast.Identifier)
	return ident
}

// compSource is a comprehension's iteration, prepared once at compile time
// and shared by list, dict and set comprehensions.
type compSource struct {
	iterable  object.EvalFn
	variables []ast.Expression
	// fastIdent is set when the comprehension binds one plain name. The
	// comprehension environment then gives that name a slot, so the element
	// and condition expressions read it through the slot cache instead of a
	// map lookup per element.
	fastIdent *ast.Identifier
	slotIndex map[string]int
	slotNames []string
	// walrus names what assignment expressions in the comprehension bind;
	// they bind in the enclosing scope (see Environment.MarkWalrusTargets).
	walrus []string
	// rangeArgs is set when the iterable is a literal range(...) call, so the
	// integers are produced directly rather than through a range iterator.
	rangeArgs func(ctx context.Context, env *object.Environment) (start, stop, step int64, errObj object.Object, ok bool)
}

func newCompSource(iterable ast.Expression, variables []ast.Expression, additional int) compSource {
	src := compSource{iterable: compileExpr(iterable), variables: variables}
	if ident := comprehensionFastVar(variables, additional); ident != nil {
		src.fastIdent = ident
		src.slotIndex = map[string]int{ident.Value(): 0}
		src.slotNames = []string{ident.Value()}
	}
	if call, ok := iterable.(*ast.CallExpression); ok && !call.HasOverflow() && len(call.Arguments) >= 1 && len(call.Arguments) <= 3 {
		if fn, ok := call.Function.(*ast.Identifier); ok && fn.Value() == "range" {
			args := make([]object.EvalFn, len(call.Arguments))
			for i, arg := range call.Arguments {
				args[i] = compileExpr(arg)
			}
			src.rangeArgs = compileRangeArgs(args)
		}
	}
	return src
}

// run iterates the source. sized, when not nil, receives the element count
// as soon as it is known so the caller can pre-size its result. body runs
// once per element with the comprehension environment bound; a non-nil
// body result (an error or raised exception) stops the iteration and is
// returned.
// uncheckedRangeLen is the longest range a comprehension runs without
// checking its context for cancellation.
const uncheckedRangeLen = 1024

func (s *compSource) run(ctx context.Context, env *object.Environment, sized func(int), body func(compEnv *object.Environment) object.Object) object.Object {
	var compEnv *object.Environment
	var step func(element object.Object) object.Object
	if s.fastIdent != nil {
		compEnv = object.NewEnclosedEnvironmentWithSlots(env, s.slotIndex, s.slotNames)
		step = func(element object.Object) object.Object {
			compEnv.SetSlotByIndex(0, element)
			return body(compEnv)
		}
	} else {
		compEnv = object.NewEnclosedEnvironment(env)
		step = func(element object.Object) object.Object {
			if err := setForVariables(s.variables, element, compEnv); err != nil {
				return assignErrorToObject(err)
			}
			return body(compEnv)
		}
	}
	if s.walrus != nil {
		compEnv.MarkWalrusTargets(s.walrus)
	}

	if s.rangeArgs != nil {
		// A script may rebind range; the fast path applies only to the builtin.
		if _, shadowed := env.Get("range"); !shadowed {
			start, stop, inc, errObj, ok := s.rangeArgs(ctx, env)
			if errObj != nil {
				return errObj
			}
			if ok {
				n := rangeLen(start, stop, inc)
				if sized != nil && n > 0 {
					sized(n)
				}
				if n <= uncheckedRangeLen {
					// A short range cannot run long enough to need a
					// cancellation check, and a check per batch would be a
					// noticeable share of its cost.
					for i := start; (inc > 0 && i < stop) || (inc < 0 && i > stop); i += inc {
						if out := step(object.NewInteger(i)); out != nil {
							return out
						}
					}
					return nil
				}
				// Check the context as a for loop would, so a huge range stays
				// cancellable.
				cc := newContextChecker(ctx)
				for i := start; (inc > 0 && i < stop) || (inc < 0 && i > stop); i += inc {
					if err := cc.check(); err != nil {
						return err
					}
					if out := step(object.NewInteger(i)); out != nil {
						return out
					}
				}
				return nil
			}
		}
	}

	iterableVal := s.iterable(ctx, env)
	if propagates(iterableVal) {
		return iterableVal
	}
	if it, ok := iterableVal.(*object.Iterator); ok && it.Infinite() {
		// A comprehension collects every element, so it would never end.
		return errors.NewInfiniteIteratorError()
	}
	if sized != nil {
		switch it := iterableVal.(type) {
		case *object.List:
			sized(len(it.Elements))
		case *object.Tuple:
			sized(len(it.Elements))
		case *object.Set:
			sized(it.Len())
		}
	}
	return iterateObject(ctx, iterableVal, step)
}

// rangeLen is the number of integers range(start, stop, step) produces.
func rangeLen(start, stop, step int64) int {
	if step > 0 && stop > start {
		return int((stop - start + step - 1) / step)
	}
	if step < 0 && start > stop {
		return int((start - stop - step - 1) / (-step))
	}
	return 0
}

func compileListComprehension(n *ast.ListComprehension) object.EvalFn {
	if n.Generator {
		return compileGeneratorExpression(n)
	}
	expr := compileExpr(n.Expression)
	var cond object.EvalFn
	if n.Condition != nil {
		cond = compileExpr(n.Condition)
	}
	clauses := compiledClauses(n.AdditionalClauses)
	src := newCompSource(n.Iterable, n.Variables, len(n.AdditionalClauses))
	src.walrus = comprehensionWalrusTargets(n.AdditionalClauses, n.Expression, n.Condition)

	return func(ctx context.Context, env *object.Environment) object.Object {
		result := []object.Object{}
		runBody := func(compEnv *object.Environment) object.Object {
			if cond != nil {
				c := cond(ctx, compEnv)
				if propagates(c) {
					return c
				}
				truthy, errObj := evalTruthy(ctx, c, compEnv)
				if errObj != nil {
					return errObj
				}
				if !truthy {
					return nil
				}
			}
			emit := func() object.Object {
				v := expr(ctx, compEnv)
				if propagates(v) {
					return v
				}
				if errObj := appendElement(&result, v); errObj != nil {
					return errObj
				}
				return nil
			}
			if len(clauses) > 0 {
				return evalCompiledAdditionalClauses(ctx, clauses, 0, compEnv, emit)
			}
			return emit()
		}
		// Presize only within the limits; otherwise the appends grow the list
		// and stop with the size error when it really gets too large.
		presize := func(size int) {
			if checkElementCount(size) == nil {
				result = make([]object.Object, 0, min(size, maxPresize))
				object.TrackSlice(result)
			}
		}
		if err := src.run(ctx, env, presize, runBody); err != nil {
			return err
		}
		return &object.List{Elements: result}
	}
}

func compileDictComprehension(n *ast.DictComprehension) object.EvalFn {
	keyFn := compileExpr(n.Key)
	valueFn := compileExpr(n.Value)
	var cond object.EvalFn
	if n.Condition != nil {
		cond = compileExpr(n.Condition)
	}
	clauses := compiledClauses(n.AdditionalClauses)
	src := newCompSource(n.Iterable, n.Variables, len(n.AdditionalClauses))
	src.walrus = comprehensionWalrusTargets(n.AdditionalClauses, n.Key, n.Value, n.Condition)

	return func(ctx context.Context, env *object.Environment) object.Object {
		result := object.NewDict()
		runBody := func(compEnv *object.Environment) object.Object {
			if cond != nil {
				c := cond(ctx, compEnv)
				if propagates(c) {
					return c
				}
				truthy, errObj := evalTruthy(ctx, c, compEnv)
				if errObj != nil {
					return errObj
				}
				if !truthy {
					return nil
				}
			}
			emit := func() object.Object {
				k := keyFn(ctx, compEnv)
				if propagates(k) {
					return k
				}
				v := valueFn(ctx, compEnv)
				if propagates(v) {
					return v
				}
				hk, rerr := evalHashKeyChecked(ctx, k)
				if rerr != nil {
					return rerr
				}
				if errObj := checkDictGrowth(result, hk); errObj != nil {
					return errObj
				}
				result.Store(hk, k, v)
				return nil
			}
			if len(clauses) > 0 {
				return evalCompiledAdditionalClauses(ctx, clauses, 0, compEnv, emit)
			}
			return emit()
		}
		presize := func(size int) {
			if size = min(size, maxPresize); checkDictSize(size) == nil {
				result = object.NewDictSized(size)
			}
		}
		if err := src.run(ctx, env, presize, runBody); err != nil {
			return err
		}
		return result
	}
}

func compileSetComprehension(n *ast.SetComprehension) object.EvalFn {
	expr := compileExpr(n.Expression)
	var cond object.EvalFn
	if n.Condition != nil {
		cond = compileExpr(n.Condition)
	}
	clauses := compiledClauses(n.AdditionalClauses)
	src := newCompSource(n.Iterable, n.Variables, len(n.AdditionalClauses))
	src.walrus = comprehensionWalrusTargets(n.AdditionalClauses, n.Expression, n.Condition)

	return func(ctx context.Context, env *object.Environment) object.Object {
		result := object.NewSet()
		runBody := func(compEnv *object.Environment) object.Object {
			if cond != nil {
				c := cond(ctx, compEnv)
				if propagates(c) {
					return c
				}
				truthy, errObj := evalTruthy(ctx, c, compEnv)
				if errObj != nil {
					return errObj
				}
				if !truthy {
					return nil
				}
			}
			emit := func() object.Object {
				v := expr(ctx, compEnv)
				if propagates(v) {
					return v
				}
				return evalSetAdd(ctx, result, v)
			}
			if len(clauses) > 0 {
				return evalCompiledAdditionalClauses(ctx, clauses, 0, compEnv, emit)
			}
			return emit()
		}
		if err := src.run(ctx, env, nil, runBody); err != nil {
			return err
		}
		return result
	}
}

func compileWalrus(n *ast.WalrusExpression) object.EvalFn {
	value := compileExpr(n.Value)
	return func(ctx context.Context, env *object.Environment) object.Object {
		val := value(ctx, env)
		if propagates(val) {
			return val
		}
		// Bind through the same path as assignment statements so slot caching,
		// global/nonlocal directives, and store fallbacks all behave identically.
		// Inside a comprehension the name binds in the enclosing scope.
		if err := assignToExpression(ctx, n.Target, val, env.WalrusScope(n.Target.Value())); err != nil {
			return assignErrorToObject(err)
		}
		return val
	}
}

func compileDel(n *ast.DelStatement) object.EvalFn {
	return func(ctx context.Context, env *object.Environment) object.Object {
		if err := deleteFromExpression(ctx, n.Target, env); err != nil {
			return assignErrorToObject(err)
		}
		for _, target := range n.ExtraTargets {
			if err := deleteFromExpression(ctx, target, env); err != nil {
				return assignErrorToObject(err)
			}
		}
		return NULL
	}
}

func compileAssert(n *ast.AssertStatement) object.EvalFn {
	condition := compileExpr(n.Condition)
	var message object.EvalFn
	if n.Message != nil {
		message = compileExpr(n.Message)
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		conditionVal := condition(ctx, env)
		if propagates(conditionVal) {
			return conditionVal
		}

		condTruthy, errObj := evalTruthy(ctx, conditionVal, env)
		if errObj != nil {
			return errObj
		}
		if !condTruthy {
			var msg string
			if message != nil {
				msgVal := message(ctx, env)
				if propagates(msgVal) {
					return msgVal
				}
				msg = msgVal.Inspect()
			} else {
				// No custom message: str(e) stays useful uncaught by naming
				// the exception, as Python's traceback does.
				msg = "AssertionError"
			}
			// AssertionError, catchable by `except AssertionError` like any
			// Python exception; position is carried on the error object.
			return &object.Error{
				Message:       msg,
				ExceptionType: object.ExceptionTypeAssertionError,
				Line:          int(n.Token.Line),
				File:          GetSourceFileFromContext(ctx),
			}
		}
		return NULL
	}
}

// exceptionClassChain returns the except-matching chain for a user exception
// class: its own name, its user-class ancestors, and the built-in exception
// type they derive from. class MyError(ValueError) yields ["MyError",
// "ValueError"]; class D(MyError) yields ["D", "MyError", "ValueError"].
func exceptionClassChain(cls *object.Class) []string {
	var chain []string
	for c := cls; c != nil; c = c.BaseClass {
		chain = append(chain, c.Name)
	}
	if cls.ExceptionBase != "" {
		base := cls.ExceptionBase
		if len(chain) == 0 || chain[len(chain)-1] != base {
			chain = append(chain, base)
		}
	}
	return chain
}

// exceptionFromClassInstance converts a user exception class instance to the
// raised built-in exception form. The message follows Python's Exception
// str(): the single constructor argument, the repr of several, or "". The
// second/third returns are the type chain and the constructor args.
func exceptionFromClassInstance(ctx context.Context, inst *object.Instance, env *object.Environment) (*object.Exception, []string, []object.Object) {
	if inst.Class == nil || inst.Class.ExceptionBase == "" {
		return nil, nil, nil
	}
	var args []object.Object
	if argsField, ok := inst.GetField("args"); ok {
		if t, ok := argsField.(*object.Tuple); ok {
			args = t.Elements
		}
	}
	message := ""
	switch len(args) {
	case 0:
	case 1:
		message = args[0].Inspect()
		if s, ok := args[0].(*object.String); ok {
			message = s.StringValue()
		}
	default:
		// Python str() of a multi-arg exception is the repr of the args
		// tuple: strings carry their quotes.
		parts := make([]string, 0, len(args))
		for _, a := range args {
			rendered, rerr := renderConvertedValue(ctx, a, "r", env)
			if rerr != nil {
				parts = append(parts, a.Inspect())
			} else {
				parts = append(parts, rendered)
			}
		}
		message = "(" + strings.Join(parts, ", ") + ")"
	}
	// A user-defined __str__ overrides the args-derived message.
	if _, hasStr := inst.Class.Methods["__str__"]; hasStr {
		if rendered, rerr := renderConvertedValue(ctx, inst, "s", env); rerr == nil {
			message = rendered
		}
	}
	return &object.Exception{
		Message:        message,
		ExceptionType:  inst.Class.Name,
		OriginInstance: inst,
	}, exceptionClassChain(inst.Class), args
}

func compileRaise(n *ast.RaiseStatement) object.EvalFn {
	var message object.EvalFn
	if n.Message != nil {
		message = compileExpr(n.Message)
	}
	var cause object.EvalFn
	if n.Cause != nil {
		cause = compileExpr(n.Cause)
	}
	run := func(ctx context.Context, env *object.Environment) object.Object {
		if message != nil {
			msg := message(ctx, env)
			if object.IsError(msg) {
				return msg
			}
			// If it's already an Exception, mark it as actively propagating and
			// return it. This is the point where a constructed exception value
			// becomes a raise.
			if exc, ok := msg.(*object.Exception); ok {
				exc.Raised = true
				return exc
			}
			// Raising an instance of a user exception class
			// (class MyError(Exception): ... raise MyError("boom")) converts
			// to the built-in exception form, carrying the class chain so
			// `except ValueError` and isinstance still match.
			if inst, ok := msg.(*object.Instance); ok {
				if exc, chain, args := exceptionFromClassInstance(ctx, inst, env); exc != nil {
					exc.Raised = true
					exc.TypeChain = chain
					exc.Args = args
					return exc
				}
			}
			// Python allows `raise ValueError` — the class without a call: the
			// exception is instantiated with no arguments. Recognized by the raise
			// operand being an identifier naming a builtin exception constructor
			// (a shadowed name evaluates to the user's object above, so this only
			// fires when the builtin itself was raised).
			if _, isBuiltin := msg.(*object.Builtin); isBuiltin {
				if ident, ok := n.Message.(*ast.Identifier); ok {
					if name := ident.Value(); isExceptionConstructorName(name) {
						if entry, ok := builtins[name]; ok {
							res := entry.Fn(SetEnvInContext(ctx, env), object.NewKwargs(nil))
							if exc, ok := res.(*object.Exception); ok {
								exc.Raised = true
								return exc
							}
						}
					}
				}
			}
			// A user exception CLASS without a call: raise MyError.
			// Python instantiates it with no arguments, as for a built-in.
			if cls, ok := msg.(*object.Class); ok && cls.ExceptionBase != "" {
				return toRaisedException(ctx, cls, nil, env)
			}
			// Python 3 doesn't support raise "string", only raise Exception("string")
			return errors.NewTypeErrorTagged("exceptions must derive from BaseException")
		}

		// Bare raise - re-raise the current exception if one exists
		if currentExc, ok := env.Get("__current_exception__"); ok {
			return markRaised(currentExc)
		}

		// No current exception - error
		return errors.NewRuntimeError("No active exception to re-raise")
	}
	if cause == nil {
		return run
	}
	// `raise X from e`: e becomes the raised exception's __cause__ (None
	// for `from None`).
	return func(ctx context.Context, env *object.Environment) object.Object {
		c := cause(ctx, env)
		if propagates(c) {
			return c
		}
		causeExc, cerr := exceptionCause(ctx, c, env)
		if cerr != nil {
			return cerr
		}
		r := run(ctx, env)
		if exc, ok := r.(*object.Exception); ok && exc.Raised && exc != causeExc {
			exc.Cause = causeExc
			exc.SuppressContext = true
		}
		return r
	}
}

// checkContextManager raises Python's TypeError for a with statement on an
// instance that lacks __enter__ or __exit__.
func checkContextManager(inst *object.Instance) object.Object {
	_, hasEnter := inst.Class.LookupMember("__enter__")
	_, hasExit := inst.Class.LookupMember("__exit__")
	if hasEnter && hasExit {
		return nil
	}
	return errors.NewTypeErrorTagged("'%s' object does not support the context manager protocol", inst.Class.Name)
}

func compileWith(n *ast.WithStatement) object.EvalFn {
	contextExpr := compileExpr(n.ContextExpr)
	body := compileStmt(n.Body)
	// Errors from the body take the body node's own line when they have none.
	bodyLine := n.Body.Line()
	return func(ctx context.Context, env *object.Environment) object.Object {
		// Evaluate the context expression
		ctxObj := contextExpr(ctx, env)
		if propagates(ctxObj) {
			return ctxObj
		}

		// Call __enter__
		var enterResult object.Object
		if inst, ok := ctxObj.(*object.Instance); ok {
			if errObj := checkContextManager(inst); errObj != nil {
				return errObj
			}
			enterResult = callDunderMethod(ctx, inst, "__enter__", nil, env)
			if enterResult == nil {
				enterResult = NULL
			}
			if propagates(enterResult) {
				return enterResult
			}
		} else {
			return errors.NewTypeErrorTagged("with statement requires an object with __enter__ and __exit__ methods")
		}

		// Bind 'as' target if present
		if n.Target != nil {
			env.Set(n.Target.Value(), enterResult)
		}

		// Execute body, then __exit__ — always, even on exception.
		result := fixErrorPos(ctx, body(ctx, env), bodyLine)
		return callWithExit(ctx, ctxObj.(*object.Instance), result, env)
	}
}

// exceptionTypeObject is the type of a raised exception as a value: the
// user exception class it was raised from, else the built-in exception type
// (ValueError, ...), else its type name.
func exceptionTypeObject(exc *object.Exception) object.Object {
	if exc.OriginInstance != nil && exc.OriginInstance.Class != nil {
		return exc.OriginInstance.Class
	}
	if b, ok := builtins[exc.ExceptionType]; ok {
		if _, isExc := exceptionClassName(b); isExc {
			return b
		}
	}
	return typeObjectNamed(typeOf(exc).(*object.String).StringValue())
}

// callWithExit calls a context manager's __exit__ for a with block whose
// body ended with result, and returns the with statement's outcome: result
// itself, NULL when __exit__ suppresses the exception, or a raise from
// __exit__. A body that raised passes __exit__ the exception's type and the
// exception itself, otherwise None, None, None; the traceback is always None.
func callWithExit(ctx context.Context, inst *object.Instance, result object.Object, env *object.Environment) object.Object {
	var excType object.Object = NULL
	var excVal object.Object = NULL
	var handled *object.Exception
	failed := isRaised(result) || object.IsError(result)
	if failed {
		switch r := result.(type) {
		case *object.Exception:
			excType = exceptionTypeObject(r)
			excVal = r
			// While __exit__ looks at it the exception is a value, as in an
			// except clause; it propagates again afterwards.
			handled = r
			r.Raised = false
		case *object.Error:
			e := exceptionFromError(r, false)
			excType = exceptionTypeObject(e)
			excVal = e
		}
	}
	exitResult := callDunderMethod(ctx, inst, "__exit__", []object.Object{excType, excVal, NULL}, env)
	if handled != nil {
		handled.Raised = true
	}
	// A raise (or internal error) from __exit__ itself propagates and wins
	// over the body's in-flight exception, matching Python (where the
	// __exit__ exception replaces/chains the original). This must be checked
	// before the truthy-suppression test below, since a raised exception is
	// itself truthy and would otherwise be mistaken for "suppress". The one
	// exception is a protected result (see isProtected): letting __exit__
	// replace it would launder a security refusal, an exit or a stopped
	// run into an exception a handler can catch, so it keeps propagating
	// whatever __exit__ does.
	if exitResult != nil && propagates(exitResult) && !isProtected(result) {
		return exitResult
	}

	// If the body raised and __exit__ returned a truthy value, suppress the
	// exception (Python's __exit__ contract), unless it is protected (see
	// isProtected). A raise from the __exit__ result's own __bool__
	// propagates rather than being coerced.
	if failed && exitResult != nil && !isProtected(result) {
		suppress, serr := evalTruthy(ctx, exitResult, env)
		if serr != nil {
			return serr
		}
		if suppress {
			return NULL
		}
	}
	return result
}

func compileTry(n *ast.TryStatement) object.EvalFn {
	// where is shared by the exceptions raised and caught in this try
	// statement's own scope.
	var where locationCache
	body := compileStmt(n.Body)
	bodyLine := n.Body.Line()
	exceptBodies := make([]object.EvalFn, len(n.ExceptClauses))
	exceptLines := make([]int, len(n.ExceptClauses))
	for i, exceptClause := range n.ExceptClauses {
		exceptBodies[i] = compileStmt(exceptClause.Body)
		exceptLines[i] = exceptClause.Body.Line()
	}
	var elseFn object.EvalFn
	elseLine := 0
	if n.Else != nil {
		elseFn = compileStmt(n.Else)
		elseLine = n.Else.Line()
	}
	var finallyFn object.EvalFn
	finallyLine := 0
	if n.Finally != nil {
		finallyFn = compileStmt(n.Finally)
		finallyLine = n.Finally.Line()
	}

	// runBlock evaluates one of the compiled blocks, giving errors without a
	// position the block's line.
	runBlock := func(ctx context.Context, env *object.Environment, fn object.EvalFn, line int) object.Object {
		return fixErrorPos(ctx, fn(ctx, env), line)
	}

	return func(ctx context.Context, env *object.Environment) object.Object {
		// Execute try block
		result := runBlock(ctx, env, body, bodyLine)

		exceptionCaught := false

		// Check if a raised exception or an internal error occurred. A bare
		// exception *value* (Raised == false) is not a raise and must not be
		// caught here — only genuinely propagating exceptions are.
		if isRaised(result) || object.IsError(result) {
			// SystemExit, PermissionError and the errors that end the run
			// (timeout, cancellation, memory-limit stop) are never caught:
			// see isProtected.
			if isProtected(result) {
				// Execute finally block before propagating. The protected
				// exception wins over whatever the finally block does.
				if finallyFn != nil {
					result = applyProtectedFinallyResult(result, runBlock(ctx, env, finallyFn, finallyLine))
				}
				return result // always propagates
			}

			i, exceptionObj, raised := matchExceptClause(ctx, n.ExceptClauses, n.Scope, &where, result, env)
			if raised != nil {
				return raised
			}
			if i >= 0 {
				exceptionCaught = true
				bindExceptClause(n.ExceptClauses[i], exceptionObj, env)

				// Execute except block in the same environment so variables are accessible
				result = runBlock(ctx, env, exceptBodies[i], exceptLines[i])

				// Clear the current exception after except block; `as e`
				// is unbound when the handler ends, as in Python.
				env.Delete("__current_exception__")
				if v := n.ExceptClauses[i].ExceptVar; v != nil {
					env.Delete(v.Value())
				}
				if isRaised(result) || object.IsError(result) {
					result = chainHandledException(result, exceptionObj)
				}

				// If except block didn't re-raise, the exception was handled.
				// Preserve control-flow signals (return, break, continue) so they
				// propagate correctly out of the try/except.
				if !isRaised(result) && !object.IsError(result) {
					switch result.(type) {
					case *object.ReturnValue, *object.Break, *object.Continue:
						// keep result as-is
					default:
						result = NULL
					}
				}
			}
		}

		// Execute else block only if no exception was raised (and not re-raised)
		if elseFn != nil && !exceptionCaught && !isRaised(result) && !object.IsError(result) {
			switch result.(type) {
			case *object.ReturnValue, *object.Break, *object.Continue:
				// don't run else on control flow
			default:
				result = runBlock(ctx, env, elseFn, elseLine)
			}
		}

		// Always execute finally block if present
		// Per Python semantics, return in finally overrides the result, and an
		// exception raised in finally replaces whatever was in flight — unless
		// the in-flight result is a protected exception (SystemExit,
		// PermissionError), which nothing may replace, whichever block raised it.
		if finallyFn != nil {
			if isProtected(result) {
				result = applyProtectedFinallyResult(result, runBlock(ctx, env, finallyFn, finallyLine))
			} else {
				result = applyFinallyResult(result, runBlock(ctx, env, finallyFn, finallyLine))
			}
		}

		return result
	}
}

// matchExceptClause finds the except clause catching result, a raised
// exception or internal error: its index (-1 when none matches) and the
// exception as the handler sees it (an internal error converted to an
// exception). raised is a raise from evaluating an except type expression.
// scope is the function or class the try statement is in ("" at module
// level): it names where an exception raised in that same scope came from,
// sharing the Location in where.
func matchExceptClause(ctx context.Context, clauses []*ast.ExceptClause, scope string, where *locationCache, result object.Object, env *object.Environment) (int, object.Object, object.Object) {
	noteCaught(ctx, result, scope, env, where)
	var exceptionObj object.Object = result
	if err, ok := result.(*object.Error); ok {
		exceptionObj = exceptionFromError(err, true)
	}
	for i, exceptClause := range clauses {
		if exceptClause.ExceptType != nil {
			// Python evaluates the except-type expression. Names and dotted
			// names are matched structurally, but any other sub-expression
			// (e.g. a call `except (boom(), ValueError):`) must be evaluated
			// so its raise propagates rather than being silently ignored.
			if raised := evalExceptTypeSideEffects(ctx, exceptClause.ExceptType, env); raised != nil {
				return -1, exceptionObj, raised
			}
			if !matchesExceptionType(ctx, exceptionObj, exceptClause.ExceptType, env) {
				continue
			}
		}
		return i, exceptionObj, nil
	}
	return -1, exceptionObj, nil
}

// chainHandledException sets __context__ on an exception raised while
// handling handled (an internal error becomes the exception it stands for,
// so it can carry the chain). The chain is never made circular.
func chainHandledException(result, handled object.Object) object.Object {
	h, ok := handled.(*object.Exception)
	if !ok || isProtected(result) {
		return result
	}
	exc, ok := result.(*object.Exception)
	if !ok {
		err, isErr := result.(*object.Error)
		if !isErr {
			return result
		}
		exc = exceptionFromError(err, true)
		result = exc
	}
	if exc == h || exc.Context != nil {
		return result
	}
	for c, n := h, 0; c != nil && n < 1000; c, n = c.Context, n+1 {
		if c == exc {
			return result
		}
	}
	exc.Context = h
	return result
}

// bindExceptClause enters an except clause for the exception it caught.
func bindExceptClause(clause *ast.ExceptClause, exceptionObj object.Object, env *object.Environment) {
	// The exception is now caught: it becomes an ordinary value that the
	// handler can inspect (str(e), e.args, re-raise via `raise`). Clear
	// the Raised flag so using it as a value inside the except body does
	// not spuriously unwind the stack. A bare `raise` re-marks it.
	if exc, ok := exceptionObj.(*object.Exception); ok {
		exc.Raised = false
	}
	// Store the current exception for bare raise support
	env.Set("__current_exception__", exceptionObj)
	if clause.ExceptVar != nil {
		env.Set(clause.ExceptVar.Value(), exceptionObj)
	}
}

func compileMatch(n *ast.MatchStatement) object.EvalFn {
	sel := compileMatchSelect(n)
	bodies := make([]object.EvalFn, len(n.Cases))
	bodyLines := make([]int, len(n.Cases))
	for i, caseClause := range n.Cases {
		bodies[i] = compileStmt(caseClause.Body)
		bodyLines[i] = caseClause.Body.Line()
	}
	return func(ctx context.Context, env *object.Environment) object.Object {
		i, errObj := sel(ctx, env)
		if errObj != nil {
			return errObj
		}
		if i < 0 {
			return NULL
		}
		// Execute body in the environment (with captures)
		return fixErrorPos(ctx, bodies[i](ctx, env), bodyLines[i])
	}
}

// compileMatchSelect compiles a match statement's case selection: the
// returned function evaluates the subject, finds the first case whose
// pattern and guard match, binds its captures, and returns its index (-1
// when no case matches) or a propagating error.
func compileMatchSelect(n *ast.MatchStatement) func(ctx context.Context, env *object.Environment) (int, object.Object) {
	subject := compileExpr(n.Subject)
	guards := make([]object.EvalFn, len(n.Cases))
	for i, caseClause := range n.Cases {
		if caseClause.Guard != nil {
			guards[i] = compileExpr(caseClause.Guard)
		}
	}

	return func(ctx context.Context, env *object.Environment) (int, object.Object) {
		subjectVal := subject(ctx, env)
		if propagates(subjectVal) {
			return -1, subjectVal
		}

		for i, caseClause := range n.Cases {
			// Track captured variables for this case
			capturedVars := make(map[string]object.Object)

			matched, capturedValue := matchPattern(ctx, subjectVal, caseClause.Pattern, capturedVars, env)
			if propagates(matched) {
				return -1, matched
			}

			if matched == TRUE {
				// Temporarily add captured variables to environment for guard evaluation
				for name, val := range capturedVars {
					env.Set(name, val)
				}
				// The as-capture is bound before the guard runs, as in
				// Python: case str() as s if len(s) > 3.
				if caseClause.CaptureAs != nil {
					env.Set(caseClause.CaptureAs.Value(), capturedValue)
				}

				// Check guard condition if present
				if guards[i] != nil {
					guardResult := guards[i](ctx, env)
					if propagates(guardResult) {
						return -1, guardResult
					}
					guardTruthy, gErr := evalTruthy(ctx, guardResult, env)
					if gErr != nil {
						return -1, gErr
					}
					if !guardTruthy {
						// Guard failed - try next case
						continue
					}
				}

				return i, nil
			}
		}
		return -1, nil
	}
}

// compileClass converts a class definition. The class body's statements are
// compiled once; a def inside the body runs through its compiled closure,
// which returns the (decorated) function so it can be registered as a method.
func compileClass(n *ast.ClassStatement) object.EvalFn {
	bodyStmts := make([]object.EvalFn, len(n.Body.Statements))
	for i, s := range n.Body.Statements {
		bodyStmts[i] = compileStmt(s)
	}
	decorators := make([]object.EvalFn, len(n.GetDecorators()))
	for i, d := range n.GetDecorators() {
		decorators[i] = compileExpr(d)
	}
	var baseClassFn object.EvalFn
	if n.BaseClass != nil {
		baseClassFn = compileExpr(n.BaseClass)
	}
	name := n.Name.Value()
	doc := docstringOf(n.Body)

	// Compile-time metadata in source order: annotated names (dataclass
	// fields) and plain top-level assignment targets (enum members,
	// dataclass defaults).
	var annotatedNames, assignNames []string
	for _, s := range n.Body.Statements {
		switch st := s.(type) {
		case *ast.AnnotatedAssignStatement:
			annotatedNames = append(annotatedNames, st.Target.Value())
			if st.Value != nil {
				assignNames = append(assignNames, st.Target.Value())
			}
		case *ast.AssignStatement:
			if ident, ok := st.Left.(*ast.Identifier); ok {
				assignNames = append(assignNames, ident.Value())
			}
		}
	}

	return func(ctx context.Context, env *object.Environment) object.Object {
		module := env.GetCurrentModule()
		if module == "" {
			module = "__main__"
		}
		class := &object.Class{
			Name:        name,
			Module:      module,
			Methods:     make(map[string]object.Object),
			Env:         env,
			FieldNames:  annotatedNames,
			AssignNames: assignNames,
			Mutable:     true,
		}
		// A class statement in a loop can chain classes through class
		// attributes, out of reach of any counted container.
		object.TrackAlloc(class, classObjectSize)

		// finish, when a library claims the base (typing.NamedTuple), turns
		// the defined class into what the base makes.
		var finish func(context.Context, *object.Class) object.Object

		// Handle base class inheritance
		if baseClassFn != nil {
			// Evaluate the base class expression (can be dotted like html.parser.HTMLParser)
			baseClassObj := baseClassFn(ctx, env)
			if propagates(baseClassObj) {
				return baseClassObj
			}
			// class Color(str, Enum): a mixin needs an enum base that takes it.
			if n.Mixin != "" {
				base, ok := baseClassObj.(*object.Class)
				if ok = ok && isEnumBaseName(base.Name); ok {
					_, ok = enumMixin(base.Name, n.Mixin)
				}
				if !ok {
					return errors.NewTypeErrorTagged("multiple inheritance is not supported: a %s mixin needs the Enum base, as in class Color(%s, Enum)", n.Mixin, n.Mixin)
				}
			}
			// class Config(dict) / class Items(list): the base is a class
			// that keeps the items in a real dict or list.
			if b, isBuiltin := baseClassObj.(*object.Builtin); isBuiltin {
				if bc := builtinBaseClassFor(b); bc != nil {
					baseClassObj = bc
				}
			}
			// class MyError(ValueError): deriving from a built-in exception
			// constructor makes this a user exception class.
			if baseBuiltin, isBuiltin := baseClassObj.(*object.Builtin); isBuiltin {
				if baseBuiltin == objectBuiltin {
					// class C(object): the same as class C:
				} else if hook := object.ClassBaseHook(baseBuiltin); hook != nil {
					finish = hook
				} else if excName, isExc := exceptionClassName(baseBuiltin); isExc {
					class.ExceptionBase = excName
					// Store constructor args so raise/`e.args` can use them,
					// as Python's Exception.__init__ does.
					class.Methods["__init__"] = &object.Builtin{
						Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
							if len(args) < 1 {
								return errors.NewTypeErrorTagged("__init__ requires self")
							}
							inst, ok := args[0].(*object.Instance)
							if !ok {
								return errors.NewTypeErrorTagged("__init__ requires instance as first argument")
							}
							rest := make([]object.Object, 0, len(args)-1)
							rest = append(rest, args[1:]...)
							inst.SetField("args", &object.Tuple{Elements: rest})
							return NULL
						},
					}
				} else {
					return errors.NewTypeErrorTagged("base class is not a class type, got %s", baseClassObj.Type())
				}
			} else {
				baseClass, ok := baseClassObj.(*object.Class)
				if !ok {
					return errors.NewTypeErrorTagged("base class is not a class type, got %s", baseClassObj.Type())
				}
				class.BaseClass = baseClass
				// User exception classes inherit their exception-ness.
				if baseClass.ExceptionBase != "" {
					class.ExceptionBase = baseClass.ExceptionBase
				}
				class.IsABC = baseClass.IsABC

				// Copy methods from base class
				for mname, method := range baseClass.Methods {
					class.Methods[mname] = method
				}
			}
		}
		if doc != nil {
			class.Methods["__doc__"] = doc
		} else if class.BaseClass != nil {
			// A docstring is not inherited: shadow a base's with None.
			if _, inherited := class.BaseClass.LookupMember("__doc__"); inherited {
				class.Methods["__doc__"] = NULL
			}
		}

		// Create a new environment for the class body
		classEnv := object.NewEnclosedEnvironment(env)
		classEnv.Set("__class__", class)

		// Execute the entire class body in the class environment. Method
		// definitions are collected into class.Methods (overriding inherited ones);
		// every other statement runs for its effect, and any error or raised
		// exception it produces propagates out of the class definition (so a
		// failing attribute expression or a security violation in the body is not
		// silently swallowed). After the body runs, the names it bound in the class
		// environment become class attributes.
		// ownDefs records names this class body defines with `def`, so promotion
		// below skips them but still lets plain assignments shadow inherited
		// attributes (class C(A): kind = "cat").
		ownDefs := make(map[string]struct{})
		for i, s := range n.Body.Statements {
			if fnStmt, ok := s.(*ast.FunctionStatement); ok {
				// The compiled def closure builds the function, applies its
				// decorators and binds the name in classEnv, then returns the
				// result so it can be registered as a method.
				obj := bodyStmts[i](ctx, classEnv)
				if propagates(obj) {
					return obj
				}
				ownDefs[fnStmt.Name.Value()] = struct{}{}
				switch m := obj.(type) {
				case *object.Function:
					ownDefs[m.Name] = struct{}{}
					class.Methods[m.Name] = m
				case *object.Property:
					class.Methods[fnStmt.Name.Value()] = m
				case *object.StaticMethod:
					class.Methods[fnStmt.Name.Value()] = m
				case *object.ClassMethod:
					class.Methods[fnStmt.Name.Value()] = m
				default:
					// Decorator returned something other than a bare Function
					// (e.g. a wrapper closure). Store under the original method name.
					if obj != nil {
						class.Methods[fnStmt.Name.Value()] = obj
					}
				}
				continue
			}
			if res := bodyStmts[i](ctx, classEnv); propagates(res) {
				return res
			}
		}

		// Promote class-body bindings (e.g. `x = 5`) to class attributes. Skip the
		// synthetic __class__ marker and anything already registered as a method.
		ownEq, ownHash := false, false
		classEnv.EachLocal(func(mname string, val object.Object) {
			switch mname {
			case "__class__":
				return
			case "__eq__":
				ownEq = true
			case "__hash__":
				ownHash = true
			}
			if _, isOwnDef := ownDefs[mname]; isOwnDef {
				return
			}
			class.Methods[mname] = val
		})
		// As in Python, a class that defines __eq__ but not __hash__ has
		// __hash__ None: its instances are unhashable, even when a base
		// class defined a __hash__.
		if ownEq && !ownHash {
			class.Methods["__hash__"] = NULL
		}
		if class.IsABC {
			class.AbstractMethods = abstractMethodNames(class)
		}

		// enum.Enum derivation: promote the class's plain assignments to
		// singleton member instances, in source order.
		if class.BaseClass != nil && isEnumBaseName(class.BaseClass.Name) {
			class.IsEnum = true
			class.EnumMixin, _ = enumMixin(class.BaseClass.Name, n.Mixin)
			if err := buildEnumMembers(ctx, class); err != nil {
				return err
			}
		}

		class.Slots = classSlots(class)

		// As in Python, a base class's __init_subclass__ (an implicit
		// class method) runs for each new subclass before its decorators.
		if class.BaseClass != nil {
			if hook, ok := class.BaseClass.LookupMember("__init_subclass__"); ok {
				fn := hook
				if cm, isCM := hook.(*object.ClassMethod); isCM {
					fn = cm.Fn
				}
				if res := applyFunctionWithContext(ctx, fn, []object.Object{class}, object.Kwargs{}, env); propagates(res) {
					return res
				}
			}
		}

		var defined object.Object = class
		if finish != nil {
			defined = finish(ctx, class)
			if propagates(defined) {
				return defined
			}
		}
		env.Set(name, defined)
		result := defined
		for i := len(decorators) - 1; i >= 0; i-- {
			dec := decorators[i](ctx, env)
			if propagates(dec) {
				return dec
			}
			result = applyFunctionWithContext(ctx, dec, []object.Object{result}, object.Kwargs{}, env)
			if propagates(result) {
				return result
			}
		}
		if result != defined {
			env.Set(name, result)
		}
		return result
	}
}

// classSlots returns the attribute names instances of class may set when
// the class body defines __slots__ and every user base restricts its
// instances too; nil means instances take any attribute.
func classSlots(class *object.Class) map[string]struct{} {
	own, ok := class.Methods["__slots__"]
	if !ok || class.ExceptionBase != "" || class.IsEnum {
		return nil
	}
	if class.BaseClass != nil {
		// An inherited __slots__ is not the subclass's own: Python then
		// gives its instances a __dict__.
		if inherited, has := class.BaseClass.LookupMember("__slots__"); has && inherited == own {
			return nil
		}
	}
	if class.BaseClass != nil && class.BaseClass.Slots == nil {
		return nil
	}
	var names []object.Object
	switch v := own.(type) {
	case *object.String:
		names = []object.Object{v}
	case *object.List:
		names = v.Elements
	case *object.Tuple:
		names = v.Elements
	default:
		return nil
	}
	slots := make(map[string]struct{}, len(names))
	if class.BaseClass != nil {
		for k := range class.BaseClass.Slots {
			slots[k] = struct{}{}
		}
	}
	for _, n := range names {
		s, ok := n.(*object.String)
		if !ok {
			return nil
		}
		if s.StringValue() == "__dict__" {
			return nil
		}
		slots[s.StringValue()] = struct{}{}
	}
	return slots
}

// sliceWalk adapts a slice for NewIterator.
func sliceWalk(elements []object.Object) func() (object.Object, bool) {
	i := 0
	return func() (object.Object, bool) {
		if i >= len(elements) {
			return nil, false
		}
		v := elements[i]
		i++
		return v, true
	}
}

// hasTrue reports whether any bool in s is true.
func hasTrue(s []bool) bool {
	for _, v := range s {
		if v {
			return true
		}
	}
	return false
}

// appendUnpackedArgs evaluates each trailing *unpack (every unpack follows
// all positional arguments) and appends its items to args.
func appendUnpackedArgs(ctx context.Context, env *object.Environment, args []object.Object, unpackFns []object.EvalFn) ([]object.Object, object.Object) {
	for _, unpackFn := range unpackFns {
		argsVal := unpackFn(ctx, env)
		if propagates(argsVal) {
			return args, argsVal
		}
		unpacked, err := unpackArgsFromIterable(ctx, argsVal, env)
		if err != nil {
			return args, err
		}
		args = append(args, unpacked...)
	}
	return args, nil
}

// mergeUnpackedArgsInOrder evaluates a call's arguments in source order —
// positionals and *unpacks interleaved — for calls such as f(*xs, b) where
// an unpack precedes positional arguments. unpackAt[i] is how many
// positional arguments were written before unpack i, so f(*xs, b) yields
// xs's items then b, as in Python, with side effects running left to right.
func mergeUnpackedArgsInOrder(ctx context.Context, env *object.Environment, argFns []object.EvalFn, unpackFns []object.EvalFn, unpackAt []int) ([]object.Object, object.Object) {
	merged := make([]object.Object, 0, len(argFns)+len(unpackFns))
	next := 0 // positional arguments already evaluated
	for i, unpackFn := range unpackFns {
		at := unpackAt[i]
		if at > len(argFns) {
			at = len(argFns)
		}
		for next < at {
			v := argFns[next](ctx, env)
			if propagates(v) {
				return merged, v
			}
			merged = append(merged, v)
			next++
		}
		argsVal := unpackFn(ctx, env)
		if propagates(argsVal) {
			return merged, argsVal
		}
		unpacked, err := unpackArgsFromIterable(ctx, argsVal, env)
		if err != nil {
			return merged, err
		}
		merged = append(merged, unpacked...)
	}
	for next < len(argFns) {
		v := argFns[next](ctx, env)
		if propagates(v) {
			return merged, v
		}
		merged = append(merged, v)
		next++
	}
	return merged, nil
}

// sliceBound converts a slice bound to an int, as Python does: None means
// the default (has is false) and a bool counts as 0 or 1.
func sliceBound(obj object.Object) (v int64, has bool, err object.Object) {
	if i, ok := obj.(*object.Integer); ok {
		return i.IntValue(), true, nil
	}
	switch o := obj.(type) {
	case *object.Boolean:
		return boolToInt64(o.BoolValue()), true, nil
	case *object.Null:
		return 0, false, nil
	}
	if v, aerr := obj.AsInt(); aerr == nil {
		return v, true, nil
	}
	return 0, false, &object.Exception{
		Message:       "slice indices must be integers or have an __index__ method",
		ExceptionType: object.ExceptionTypeTypeError,
		Raised:        true,
	}
}

// sliceStepZeroError is Python's ValueError for a slice step of zero.
func sliceStepZeroError() object.Object {
	return &object.Exception{
		Message:       "slice step cannot be zero",
		ExceptionType: object.ExceptionTypeValueError,
		Raised:        true,
	}
}
