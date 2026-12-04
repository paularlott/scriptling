package stdlib

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/lexer"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/parser"
)

// The ast library: only literal_eval. The text is parsed with Scriptling's
// own parser and the resulting syntax tree is walked; only literal nodes are
// turned into values. Nothing is ever evaluated, so a name, call, attribute
// access, operator or comprehension can do nothing but raise ValueError.

// maxLiteralDepth caps container nesting in literal_eval. The parser already
// refuses more than 200 nested brackets; this is a second bound so the walk
// below can never recurse deeply whatever the parser accepts.
const maxLiteralDepth = 1000

// literalCheckEvery is how many nodes are converted between cancellation
// checks.
const literalCheckEvery = 1024

// ASTLibrary is Python's ast module, reduced to literal_eval.
var ASTLibrary = object.NewLibrary(ASTLibraryName, map[string]*object.Builtin{
	"literal_eval": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if kwargs.Len() > 0 {
				if err := errors.CheckKwargs("literal_eval", kwargs, "node_or_string"); err != nil {
					return err
				}
			}
			if err := errors.MaxArgs(args, 1); err != nil {
				return err
			}
			var src object.Object
			if len(args) == 1 {
				if kwargs.Has("node_or_string") {
					return newArgTypeError("literal_eval() got multiple values for argument 'node_or_string'")
				}
				src = args[0]
			} else if v := kwargs.Get("node_or_string"); v != nil {
				src = v
			} else {
				return newArgTypeError("literal_eval() missing 1 required positional argument: 'node_or_string'")
			}
			var text string
			switch s := src.(type) {
			case *object.String:
				text = s.StringValue()
			case *object.Bytes:
				b := s.BytesValue()
				if !utf8.Valid(b) {
					return errors.NewSyntaxError("source code is not valid UTF-8")
				}
				text = string(b)
			default:
				return errors.NewTypeErrorTagged("literal_eval() expects a str or bytes, not '%s'", object.PythonTypeName(src))
			}
			return literalEval(ctx, text)
		},
		HelpText: `literal_eval(node_or_string) - Safely evaluate a string holding a Python literal

Parses the text as an expression and returns the value it spells, as long as
it is made only of literals: str and bytes, int and float, True, False, None,
and tuples, lists, dicts and sets of them (set() for an empty set), with
unary + and - on numbers. Names, calls, attribute access, operators,
comprehensions and f-strings raise ValueError. The text is never executed.

Parameters:
  node_or_string  The text to parse (str or bytes)

Returns:
  The value the literal spells

Raises:
  ValueError   The text is not a literal ("malformed node or string")
  SyntaxError  The text does not parse
  TypeError    A dict key or set member is unhashable

Example:
  import ast
  ast.literal_eval("{'a': [1, 2.5, -3], 'b': (True, None)}")`,
	},
}, nil, "Safe evaluation of Python literals (literal_eval)")

// literalEval parses text as one expression and converts it.
func literalEval(ctx context.Context, text string) object.Object {
	// Python strips leading spaces and tabs; leading blank lines are
	// harmless to eval too. Scriptling's parser rejects an indented first
	// line, so strip all leading whitespace.
	text = strings.TrimLeft(text, " \t\r\n\f\v")
	if strings.IndexByte(text, 0) >= 0 {
		return errors.NewSyntaxError("source code string cannot contain null bytes")
	}
	if isMinInt64Literal(text) {
		return object.NewInteger(math.MinInt64)
	}
	p := parser.New(lexer.New(text))
	program := p.ParseProgram()
	if errs := p.Errors(); len(errs) > 0 {
		return errors.NewSyntaxError("%s", errs[0])
	}
	if len(program.Statements) != 1 {
		return errors.NewSyntaxError("invalid syntax: literal_eval takes a single expression")
	}
	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok || stmt.Expression == nil {
		return errors.NewSyntaxError("invalid syntax: literal_eval takes a single expression")
	}
	if stmt.Expression == ast.NoneLiteral && strings.HasPrefix(text, "...") {
		// The parser reads "..." alone as a statement as a stub body, None;
		// as an expression it is the Ellipsis constant.
		return object.Ellipsis
	}
	c := literalConverter{ctx: ctx}
	return c.convert(stmt.Expression, 0)
}

// isMinInt64Literal reports whether text is -9223372036854775808 (in any
// base, with digit separators): the parser reads the literal before
// negating it, and 9223372036854775808 does not fit in an int.
func isMinInt64Literal(text string) bool {
	rest, ok := strings.CutPrefix(strings.TrimRight(text, " \t\r\n\f\v"), "-")
	if !ok {
		return false
	}
	rest = strings.TrimLeft(rest, " \t")
	// Python has no leading-zero octal ("01"), which ParseUint accepts.
	if len(rest) > 1 && rest[0] == '0' && rest[1] >= '0' && rest[1] <= '9' {
		return false
	}
	u, err := strconv.ParseUint(rest, 0, 64)
	return err == nil && u == 1<<63
}

type literalConverter struct {
	ctx   context.Context
	nodes int
}

func malformedNode(node ast.Expression) object.Object {
	return errors.NewValueError("malformed node or string: <ast.%s object>", literalNodeName(node))
}

// literalNodeName names a syntax node as Python's ast module would.
func literalNodeName(node ast.Expression) string {
	switch n := node.(type) {
	case *ast.Identifier:
		return "Name"
	case *ast.CallExpression, *ast.MethodCallExpression:
		return "Call"
	case *ast.InfixExpression:
		switch n.Operator {
		case ast.OpAnd, ast.OpOr:
			return "BoolOp"
		case ast.OpLt, ast.OpGt, ast.OpLte, ast.OpGte, ast.OpEq, ast.OpNeq, ast.OpIn, ast.OpNotIn, ast.OpIs, ast.OpIsNot:
			return "Compare"
		}
		return "BinOp"
	case *ast.ChainedComparison:
		return "Compare"
	case *ast.PrefixExpression:
		return "UnaryOp"
	case *ast.IndexExpression:
		if n.IsDotAccess {
			return "Attribute"
		}
		return "Subscript"
	case *ast.SliceExpression:
		return "Subscript"
	case *ast.ListComprehension:
		return "ListComp"
	case *ast.DictComprehension:
		return "DictComp"
	case *ast.SetComprehension:
		return "SetComp"
	case *ast.Lambda:
		return "Lambda"
	case *ast.FStringLiteral:
		return "JoinedStr"
	case *ast.ConditionalExpression:
		return "IfExp"
	case *ast.WalrusExpression:
		return "NamedExpr"
	case *ast.StarredElement:
		return "Starred"
	case *ast.Boolean, *ast.None, *ast.StringLiteral, *ast.BytesLiteral, *ast.IntegerLiteral, *ast.FloatLiteral:
		return "Constant"
	}
	name := fmt.Sprintf("%T", node)
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}

func (c *literalConverter) convert(node ast.Expression, depth int) object.Object {
	if depth > maxLiteralDepth {
		return errors.NewValueError("malformed node or string: nesting is more than %d levels deep", maxLiteralDepth)
	}
	if c.nodes++; c.nodes%literalCheckEvery == 0 {
		if errObj := libutil.CancelledError(c.ctx); errObj != nil {
			return errObj
		}
	}
	switch n := node.(type) {
	case *ast.StringLiteral:
		return object.NewString(n.Value)
	case *ast.BytesLiteral:
		b := make([]byte, len(n.Value))
		copy(b, n.Value)
		return object.NewBytes(b)
	case *ast.IntegerLiteral:
		return object.NewInteger(n.Value)
	case *ast.FloatLiteral:
		return object.NewFloat(n.Value)
	case *ast.Boolean:
		return object.NewBoolean(n.Value)
	case *ast.None:
		return &object.Null{}
	case *ast.Identifier:
		// "..." is a constant; any other name is not a literal.
		if n.Value() == ast.EllipsisName {
			return object.Ellipsis
		}
		return malformedNode(node)
	case *ast.PrefixExpression:
		// Unary + and - apply only to a number written directly after them,
		// as in Python (bool is not accepted, and neither is --1).
		if n.Operator != ast.OpSub && n.Operator != ast.OpPos {
			return malformedNode(node)
		}
		switch v := n.Right.(type) {
		case *ast.IntegerLiteral:
			if n.Operator == ast.OpSub {
				return object.NewInteger(-v.Value)
			}
			return object.NewInteger(v.Value)
		case *ast.FloatLiteral:
			if n.Operator == ast.OpSub {
				return object.NewFloat(-v.Value)
			}
			return object.NewFloat(v.Value)
		}
		return malformedNode(node)
	case *ast.TupleLiteral:
		elems, errObj := c.convertAll(n.Elements, depth)
		if errObj != nil {
			return errObj
		}
		return &object.Tuple{Elements: elems}
	case *ast.ListLiteral:
		elems, errObj := c.convertAll(n.Elements, depth)
		if errObj != nil {
			return errObj
		}
		return &object.List{Elements: elems}
	case *ast.SetLiteral:
		elems, errObj := c.convertAll(n.Elements, depth)
		if errObj != nil {
			return errObj
		}
		s := object.NewSetSized(len(elems))
		for _, e := range elems {
			key, errObj := literalHashKey(c.ctx, e)
			if errObj != nil {
				return errObj
			}
			s.AddKeyed(key, e)
		}
		return s
	case *ast.DictLiteral:
		if errObj := object.CheckElements(int64(2 * len(n.Pairs))); errObj != nil {
			return errObj
		}
		d := object.NewDictSized(len(n.Pairs))
		for _, pair := range n.Pairs {
			// {**other} has no key: not a literal.
			if pair.Key == nil {
				return malformedNode(pair.Value)
			}
			k := c.convert(pair.Key, depth+1)
			if isLiteralError(k) {
				return k
			}
			v := c.convert(pair.Value, depth+1)
			if isLiteralError(v) {
				return v
			}
			canon, errObj := literalHashKey(c.ctx, k)
			if errObj != nil {
				return errObj
			}
			d.Store(canon, k, v)
		}
		return d
	case *ast.CallExpression:
		// set() is the one call Python accepts: an empty set.
		if id, ok := n.Function.(*ast.Identifier); ok && id.Value() == "set" && len(n.Arguments) == 0 && !callHasKeywords(n) {
			return object.NewSet()
		}
		return malformedNode(node)
	}
	return malformedNode(node)
}

// callHasKeywords reports whether a call passes keyword, *args or **kwargs
// arguments (all kept in the call's overflow).
func callHasKeywords(n *ast.CallExpression) bool {
	return n.HasOverflow()
}

func (c *literalConverter) convertAll(nodes []ast.Expression, depth int) ([]object.Object, object.Object) {
	if errObj := object.CheckElements(int64(len(nodes))); errObj != nil {
		return nil, errObj
	}
	out := make([]object.Object, len(nodes))
	object.TrackSlice(out)
	for i, node := range nodes {
		v := c.convert(node, depth+1)
		if isLiteralError(v) {
			return nil, v
		}
		out[i] = v
	}
	return out, nil
}

// literalHashKey is object.HashKey, except that for a tuple holding an
// unhashable value the TypeError names that value's type, as Python's does.
func literalHashKey(ctx context.Context, o object.Object) (string, object.Object) {
	key, errObj := object.HashKey(ctx, o)
	if t, ok := o.(*object.Tuple); ok && errObj != nil {
		for _, e := range t.Elements {
			if _, inner := literalHashKey(ctx, e); inner != nil {
				return "", inner
			}
		}
	}
	return key, errObj
}

func isLiteralError(o object.Object) bool {
	switch o.(type) {
	case *object.Error, *object.Exception:
		return true
	}
	return false
}
