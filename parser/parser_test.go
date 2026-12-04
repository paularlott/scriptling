package parser

import (
	"reflect"
	"strings"
	"testing"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/lexer"
)

func TestAssignStatements(t *testing.T) {
	input := `x = 5
y = 10
z = x`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 3 {
		t.Fatalf("program.Statements does not contain 3 statements. got=%d",
			len(program.Statements))
	}

	tests := []string{"x", "y", "z"}
	for i, tt := range tests {
		stmt := program.Statements[i]
		if !testAssignStatement(t, stmt, tt) {
			return
		}
	}
}

func TestIntegerLiteralExpression(t *testing.T) {
	input := "5"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program has not enough statements. got=%d",
			len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	literal, ok := stmt.Expression.(*ast.IntegerLiteral)
	if !ok {
		t.Fatalf("exp not *ast.IntegerLiteral. got=%T", stmt.Expression)
	}
	if literal.Value != 5 {
		t.Errorf("literal.Value not %d. got=%d", 5, literal.Value)
	}
}

func TestPrefixExpressions(t *testing.T) {
	prefixTests := []struct {
		input    string
		operator string
		value    interface{}
	}{
		{"-5", "-", 5},
		{"not True", "not", true},
		{"not False", "not", false},
	}

	for _, tt := range prefixTests {
		l := lexer.New(tt.input)
		p := New(l)
		program := p.ParseProgram()
		checkParserErrors(t, p)

		if len(program.Statements) != 1 {
			t.Fatalf("program.Statements does not contain %d statements. got=%d\n",
				1, len(program.Statements))
		}

		stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
		if !ok {
			t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
				program.Statements[0])
		}

		exp, ok := stmt.Expression.(*ast.PrefixExpression)
		if !ok {
			t.Fatalf("stmt is not ast.PrefixExpression. got=%T", stmt.Expression)
		}
		if exp.Operator != ast.ParseOp(tt.operator) {
			t.Fatalf("exp.Operator is not '%s'. got=%v",
				tt.operator, exp.Operator)
		}
	}
}

func TestInfixExpressions(t *testing.T) {
	infixTests := []struct {
		input      string
		leftValue  interface{}
		operator   string
		rightValue interface{}
	}{
		{"5 + 5", 5, "+", 5},
		{"5 - 5", 5, "-", 5},
		{"5 * 5", 5, "*", 5},
		{"5 / 5", 5, "/", 5},
		{"5 > 5", 5, ">", 5},
		{"5 < 5", 5, "<", 5},
		{"5 == 5", 5, "==", 5},
		{"5 != 5", 5, "!=", 5},
	}

	for _, tt := range infixTests {
		l := lexer.New(tt.input)
		p := New(l)
		program := p.ParseProgram()
		checkParserErrors(t, p)

		if len(program.Statements) != 1 {
			t.Fatalf("program.Statements does not contain %d statements. got=%d\n",
				1, len(program.Statements))
		}

		stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
		if !ok {
			t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
				program.Statements[0])
		}

		exp, ok := stmt.Expression.(*ast.InfixExpression)
		if !ok {
			t.Fatalf("exp is not ast.InfixExpression. got=%T", stmt.Expression)
		}

		if exp.Operator != ast.ParseOp(tt.operator) {
			t.Fatalf("exp.Operator is not '%s'. got=%v",
				tt.operator, exp.Operator)
		}
	}
}

func TestIfStatement(t *testing.T) {
	input := `if x < y:
    x = 1`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d\n",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.IfStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.IfStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Consequence == nil {
		t.Errorf("stmt.Consequence is nil")
	}
}

func TestFunctionStatement(t *testing.T) {
	input := `def add(x, y):
    return x + y`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d\n",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.FunctionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.FunctionStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Name.Value() != "add" {
		t.Fatalf("function name is not 'add'. got=%s", stmt.Name.Value())
	}

	if len(stmt.Function.Parameters) != 2 {
		t.Fatalf("function parameters wrong. want 2, got=%d",
			len(stmt.Function.Parameters))
	}
}

func TestFunctionKeywordOnlyParameters(t *testing.T) {
	input := `def resize(image, *, width, height=0):
    return width + height`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	stmt, ok := program.Statements[0].(*ast.FunctionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.FunctionStatement. got=%T",
			program.Statements[0])
	}

	if len(stmt.Function.Parameters) != 3 {
		t.Fatalf("function parameters wrong. want 3, got=%d",
			len(stmt.Function.Parameters))
	}
	if stmt.Function.GetKeywordOnlyStart() != 1 {
		t.Fatalf("keyword-only start wrong. want 1, got=%d",
			stmt.Function.GetKeywordOnlyStart())
	}
	if stmt.Function.Parameters[1].Value() != "width" || stmt.Function.Parameters[2].Value() != "height" {
		t.Fatalf("keyword-only parameter names wrong. got=%s, %s",
			stmt.Function.Parameters[1].Value(), stmt.Function.Parameters[2].Value())
	}
	if _, ok := stmt.Function.GetDefaultValues()["height"]; !ok {
		t.Fatalf("keyword-only default was not parsed")
	}
}

func TestCallExpression(t *testing.T) {
	input := "add(1, 2 + 3)"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d\n",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("stmt is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	exp, ok := stmt.Expression.(*ast.CallExpression)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.CallExpression. got=%T",
			stmt.Expression)
	}

	if len(exp.Arguments) != 2 {
		t.Fatalf("wrong length of arguments. got=%d", len(exp.Arguments))
	}
}

func TestDelStatement(t *testing.T) {
	input := `del items[1]
del values[1:4:2]
del user.name`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 3 {
		t.Fatalf("program.Statements does not contain 3 statements. got=%d", len(program.Statements))
	}

	if _, ok := program.Statements[0].(*ast.DelStatement); !ok {
		t.Fatalf("statement 0 is not ast.DelStatement. got=%T", program.Statements[0])
	}

	sliceStmt, ok := program.Statements[1].(*ast.DelStatement)
	if !ok {
		t.Fatalf("statement 1 is not ast.DelStatement. got=%T", program.Statements[1])
	}
	if _, ok := sliceStmt.Target.(*ast.SliceExpression); !ok {
		t.Fatalf("statement 1 target is not ast.SliceExpression. got=%T", sliceStmt.Target)
	}

	attrStmt, ok := program.Statements[2].(*ast.DelStatement)
	if !ok {
		t.Fatalf("statement 2 is not ast.DelStatement. got=%T", program.Statements[2])
	}
	indexExpr, ok := attrStmt.Target.(*ast.IndexExpression)
	if !ok || !indexExpr.IsDotAccess {
		t.Fatalf("statement 2 target is not dot-access ast.IndexExpression. got=%T", attrStmt.Target)
	}
}

func checkParserErrors(t *testing.T, p *Parser) {
	errors := p.Errors()
	if len(errors) == 0 {
		return
	}

	t.Errorf("parser has %d errors", len(errors))
	for _, msg := range errors {
		t.Errorf("parser error: %q", msg)
	}
	t.FailNow()
}

func testAssignStatement(t *testing.T, s ast.Statement, name string) bool {
	if s.TokenLiteral() != name {
		t.Errorf("s.TokenLiteral not '%s'. got=%s", name, s.TokenLiteral())
		return false
	}

	assignStmt, ok := s.(*ast.AssignStatement)
	if !ok {
		t.Errorf("s not *ast.AssignStatement. got=%T", s)
		return false
	}

	ident, ok := assignStmt.Left.(*ast.Identifier)
	if !ok {
		t.Errorf("assignStmt.Left not *ast.Identifier. got=%T", assignStmt.Left)
		return false
	}

	if ident.Value() != name {
		t.Errorf("assignStmt.Left.Value not '%s'. got=%s", name, ident.Value())
		return false
	}

	return true
}

func TestFloatLiteralExpression(t *testing.T) {
	input := "3.14"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program has not enough statements. got=%d",
			len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	literal, ok := stmt.Expression.(*ast.FloatLiteral)
	if !ok {
		t.Fatalf("exp not *ast.FloatLiteral. got=%T", stmt.Expression)
	}
	if literal.Value != 3.14 {
		t.Errorf("literal.Value not %f. got=%f", 3.14, literal.Value)
	}
}

func TestStringLiteralExpression(t *testing.T) {
	input := `"hello"`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program has not enough statements. got=%d",
			len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	literal, ok := stmt.Expression.(*ast.StringLiteral)
	if !ok {
		t.Fatalf("exp not *ast.StringLiteral. got=%T", stmt.Expression)
	}
	if literal.Value != "hello" {
		t.Errorf("literal.Value not 'hello'. got=%s", literal.Value)
	}
}

func TestBooleanExpressions(t *testing.T) {
	tests := []struct {
		input string
		value bool
	}{
		{"True", true},
		{"False", false},
	}

	for _, tt := range tests {
		l := lexer.New(tt.input)
		p := New(l)
		program := p.ParseProgram()
		checkParserErrors(t, p)

		stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
		if !ok {
			t.Errorf("program.Statements[0] is not ast.ExpressionStatement")
			continue
		}

		exp, ok := stmt.Expression.(*ast.Boolean)
		if !ok {
			t.Errorf("stmt.Expression is not ast.Boolean")
			continue
		}

		if exp.Value != tt.value {
			t.Errorf("Boolean value not %v. got=%v", tt.value, exp.Value)
		}
	}
}

func TestListLiteral(t *testing.T) {
	input := "[1, 2, 3]"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program has not enough statements. got=%d",
			len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement")
	}

	list, ok := stmt.Expression.(*ast.ListLiteral)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.ListLiteral")
	}

	if len(list.Elements) != 3 {
		t.Errorf("list.Elements length not 3. got=%d", len(list.Elements))
	}
}

func TestDictLiteral(t *testing.T) {
	input := `{"key": "value"}`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program has not enough statements. got=%d",
			len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement")
	}

	dict, ok := stmt.Expression.(*ast.DictLiteral)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.DictLiteral")
	}

	if len(dict.Pairs) != 1 {
		t.Errorf("dict.Pairs length not 1. got=%d", len(dict.Pairs))
	}
}

func TestWhileStatement(t *testing.T) {
	input := `while True:
    pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.WhileStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.WhileStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Body == nil {
		t.Error("stmt.Body is nil")
	}
}

func TestForStatement(t *testing.T) {
	input := `for x in items:
    pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ForStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ForStatement. got=%T",
			program.Statements[0])
	}

	if len(stmt.Variables) != 1 {
		t.Errorf("for loop variables length = %d, want 1", len(stmt.Variables))
	}

	if stmt.Body == nil {
		t.Error("for loop Body is nil")
	}
}

func TestMatchStatement(t *testing.T) {
	input := `match value:
    case 1:
        pass
    case 2:
        pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.MatchStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.MatchStatement. got=%T",
			program.Statements[0])
	}

	if len(stmt.Cases) != 2 {
		t.Errorf("match statement cases length = %d, want 2", len(stmt.Cases))
	}

	if stmt.Subject == nil {
		t.Error("match statement Subject is nil")
	}
}

func TestLambdaExpression(t *testing.T) {
	input := "lambda x: x + 1"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	lambda, ok := stmt.Expression.(*ast.Lambda)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.Lambda. got=%T", stmt.Expression)
	}

	if len(lambda.Parameters) != 1 {
		t.Errorf("lambda parameters length = %d, want 1", len(lambda.Parameters))
	}
}

func TestLambdaKeywordOnlyParameters(t *testing.T) {
	input := "lambda x, *, scale=1: x * scale"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	lambda, ok := stmt.Expression.(*ast.Lambda)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.Lambda. got=%T", stmt.Expression)
	}

	if len(lambda.Parameters) != 2 {
		t.Fatalf("lambda parameters length = %d, want 2", len(lambda.Parameters))
	}
	if lambda.GetKeywordOnlyStart() != 1 {
		t.Fatalf("keyword-only start wrong. want 1, got=%d",
			lambda.GetKeywordOnlyStart())
	}
	if _, ok := lambda.GetDefaultValues()["scale"]; !ok {
		t.Fatalf("keyword-only lambda default was not parsed")
	}
}

func TestListComprehension(t *testing.T) {
	input := "[x for x in items]"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	lc, ok := stmt.Expression.(*ast.ListComprehension)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.ListComprehension. got=%T", stmt.Expression)
	}

	if lc.Expression == nil {
		t.Error("list comprehension Expression is nil")
	}

	if lc.Iterable == nil {
		t.Error("list comprehension Iterable is nil")
	}
}

func TestAugmentedAssignStatement(t *testing.T) {
	tests := []struct {
		input      string
		targetType any
	}{
		{"x += 1", (*ast.Identifier)(nil)},
		{"obj.value += 1", (*ast.IndexExpression)(nil)},
		{"items[0] += 1", (*ast.IndexExpression)(nil)},
	}

	for _, tt := range tests {
		l := lexer.New(tt.input)
		p := New(l)
		program := p.ParseProgram()
		checkParserErrors(t, p)

		if len(program.Statements) != 1 {
			t.Fatalf("program.Statements does not contain %d statements. got=%d",
				1, len(program.Statements))
		}

		stmt, ok := program.Statements[0].(*ast.AugmentedAssignStatement)
		if !ok {
			t.Fatalf("program.Statements[0] is not ast.AugmentedAssignStatement. got=%T",
				program.Statements[0])
		}

		if stmt.Operator != ast.OpAddEq {
			t.Errorf("augmented assign operator = %v, want +=", stmt.Operator)
		}
		switch tt.targetType.(type) {
		case *ast.Identifier:
			if _, ok := stmt.Left.(*ast.Identifier); !ok {
				t.Fatalf("stmt.Left is not ast.Identifier. got=%T", stmt.Left)
			}
		case *ast.IndexExpression:
			if _, ok := stmt.Left.(*ast.IndexExpression); !ok {
				t.Fatalf("stmt.Left is not ast.IndexExpression. got=%T", stmt.Left)
			}
		}
	}
}

func TestIndexExpression(t *testing.T) {
	input := "arr[0]"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	exp, ok := stmt.Expression.(*ast.IndexExpression)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.IndexExpression. got=%T", stmt.Expression)
	}

	if exp.Left == nil {
		t.Error("index expression Left is nil")
	}

	if exp.Index == nil {
		t.Error("index expression Index is nil")
	}
}

func TestSliceExpression(t *testing.T) {
	input := "arr[0:10]"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	exp, ok := stmt.Expression.(*ast.SliceExpression)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.SliceExpression. got=%T", stmt.Expression)
	}

	if exp.Left == nil {
		t.Error("slice expression Left is nil")
	}
}

func TestMethodCallExpression(t *testing.T) {
	input := "obj.method(1, 2)"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	exp, ok := stmt.Expression.(*ast.MethodCallExpression)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.MethodCallExpression. got=%T", stmt.Expression)
	}

	if exp.Receiver == nil {
		t.Error("method call Receiver is nil")
	}

	if exp.Method == nil {
		t.Error("method call Method is nil")
	}

	if len(exp.Arguments) != 2 {
		t.Errorf("method call arguments length = %d, want 2", len(exp.Arguments))
	}
}

func TestReturnStatement(t *testing.T) {
	input := "return 42"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ReturnStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ReturnStatement. got=%T",
			program.Statements[0])
	}

	if stmt.ReturnValue == nil {
		t.Error("return statement ReturnValue is nil")
	}
}

func TestBareReturnStatement(t *testing.T) {
	// Bare return inside a function must not consume the DEDENT token,
	// which would cause subsequent top-level code to be absorbed into
	// the function body.
	input := `def f():
    return
print("after")`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 2 {
		t.Fatalf("expected 2 top-level statements (def + print), got=%d",
			len(program.Statements))
	}

	fnStmt, ok := program.Statements[0].(*ast.FunctionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not FunctionStatement. got=%T",
			program.Statements[0])
	}
	if len(fnStmt.Function.Body.Statements) != 1 {
		t.Fatalf("function body should have 1 statement, got=%d",
			len(fnStmt.Function.Body.Statements))
	}
	retStmt, ok := fnStmt.Function.Body.Statements[0].(*ast.ReturnStatement)
	if !ok {
		t.Fatalf("function body statement is not ReturnStatement. got=%T",
			fnStmt.Function.Body.Statements[0])
	}
	if retStmt.ReturnValue != nil {
		t.Error("bare return should have nil ReturnValue")
	}

	_, ok = program.Statements[1].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[1] is not ExpressionStatement. got=%T",
			program.Statements[1])
	}
}

func TestBareReturnInIfBlock(t *testing.T) {
	// Bare return inside an if block within a function.
	input := `def f(x):
    if x:
        return
    print("not returned")
print("after")`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 2 {
		t.Fatalf("expected 2 top-level statements, got=%d",
			len(program.Statements))
	}

	fnStmt, ok := program.Statements[0].(*ast.FunctionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not FunctionStatement. got=%T",
			program.Statements[0])
	}
	// Function body: if statement + print statement
	if len(fnStmt.Function.Body.Statements) != 2 {
		t.Fatalf("function body should have 2 statements, got=%d",
			len(fnStmt.Function.Body.Statements))
	}
}

func TestBareRaiseStatement(t *testing.T) {
	// Bare raise (re-raise) inside a function must not consume the DEDENT.
	input := `def f():
    raise
print("after")`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 2 {
		t.Fatalf("expected 2 top-level statements, got=%d",
			len(program.Statements))
	}

	fnStmt, ok := program.Statements[0].(*ast.FunctionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not FunctionStatement. got=%T",
			program.Statements[0])
	}
	if len(fnStmt.Function.Body.Statements) != 1 {
		t.Fatalf("function body should have 1 statement, got=%d",
			len(fnStmt.Function.Body.Statements))
	}
	raiseStmt, ok := fnStmt.Function.Body.Statements[0].(*ast.RaiseStatement)
	if !ok {
		t.Fatalf("function body statement is not RaiseStatement. got=%T",
			fnStmt.Function.Body.Statements[0])
	}
	if raiseStmt.Message != nil {
		t.Error("bare raise should have nil Message")
	}
}

func TestBreakStatement(t *testing.T) {
	input := "break"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	_, ok := program.Statements[0].(*ast.BreakStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.BreakStatement. got=%T",
			program.Statements[0])
	}
}

func TestContinueStatement(t *testing.T) {
	input := "continue"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	_, ok := program.Statements[0].(*ast.ContinueStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ContinueStatement. got=%T",
			program.Statements[0])
	}
}

func TestImportStatement(t *testing.T) {
	input := "import os"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ImportStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ImportStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Name == nil {
		t.Error("import statement Name is nil")
	}
}

func TestImportStatementWithAlias(t *testing.T) {
	input := "import os as operating_system"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ImportStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ImportStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Name.Value() != "os" {
		t.Errorf("stmt.Name.Value = %q, want %q", stmt.Name.Value(), "os")
	}

	if stmt.GetAlias() == nil {
		t.Fatal("stmt.Alias is nil")
	}

	if stmt.GetAlias().Value() != "operating_system" {
		t.Errorf("stmt.Alias.Value = %q, want %q", stmt.GetAlias().Value(), "operating_system")
	}
}

func TestImportStatementMultiple(t *testing.T) {
	tests := []struct {
		name            string
		input           string
		expectedNames   []string
		expectedAliases []string
	}{
		{
			name:            "multiple imports without aliases",
			input:           "import os, sys, json",
			expectedNames:   []string{"os", "sys", "json"},
			expectedAliases: []string{"", "", ""},
		},
		{
			name:            "multiple imports with aliases",
			input:           "import os as op, sys as system, json",
			expectedNames:   []string{"os", "sys", "json"},
			expectedAliases: []string{"op", "system", ""},
		},
		{
			name:            "mixed imports with and without aliases",
			input:           "import os, sys as system, json as j",
			expectedNames:   []string{"os", "sys", "json"},
			expectedAliases: []string{"", "system", "j"},
		},
		{
			name:            "dotted imports with aliases",
			input:           "import scriptling.ai as ai, scriptling.console as console, glob, json",
			expectedNames:   []string{"scriptling.ai", "scriptling.console", "glob", "json"},
			expectedAliases: []string{"ai", "console", "", ""},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := lexer.New(tt.input)
			p := New(l)
			program := p.ParseProgram()
			checkParserErrors(t, p)

			if len(program.Statements) != 1 {
				t.Fatalf("program.Statements does not contain %d statements. got=%d",
					1, len(program.Statements))
			}

			stmt, ok := program.Statements[0].(*ast.ImportStatement)
			if !ok {
				t.Fatalf("program.Statements[0] is not ast.ImportStatement. got=%T",
					program.Statements[0])
			}

			if stmt.Name.Value() != tt.expectedNames[0] {
				t.Errorf("stmt.Name.Value = %q, want %q", stmt.Name.Value(), tt.expectedNames[0])
			}

			if len(stmt.GetAdditionalNames()) != len(tt.expectedNames)-1 {
				t.Fatalf("stmt.AdditionalNames length = %d, want %d",
					len(stmt.GetAdditionalNames()), len(tt.expectedNames)-1)
			}

			for i, name := range stmt.GetAdditionalNames() {
				expectedName := tt.expectedNames[i+1]
				if name.Value() != expectedName {
					t.Errorf("stmt.AdditionalNames[%d].Value = %q, want %q",
						i, name.Value(), expectedName)
				}
			}

			if len(stmt.GetAdditionalAliases()) != len(tt.expectedAliases)-1 {
				t.Fatalf("stmt.AdditionalAliases length = %d, want %d",
					len(stmt.GetAdditionalAliases()), len(tt.expectedAliases)-1)
			}

			for i, alias := range stmt.GetAdditionalAliases() {
				expectedAlias := tt.expectedAliases[i+1]
				if expectedAlias == "" {
					if alias != nil {
						t.Errorf("stmt.AdditionalAliases[%d] should be nil, got %q",
							i, alias.Value())
					}
				} else {
					if alias == nil {
						t.Errorf("stmt.AdditionalAliases[%d] is nil, want %q",
							i, expectedAlias)
					} else if alias.Value() != expectedAlias {
						t.Errorf("stmt.AdditionalAliases[%d].Value = %q, want %q",
							i, alias.Value(), expectedAlias)
					}
				}
			}
		})
	}
}

func TestClassStatement(t *testing.T) {
	input := `class MyClass:
    pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ClassStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ClassStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Name == nil {
		t.Error("class statement Name is nil")
	}

	if stmt.Body == nil {
		t.Error("class statement Body is nil")
	}
}

// TestClassEnumMixin: class C(str, Enum) parses to the mixin and the base;
// any other pair of bases is the one multiple-inheritance error.
func TestClassEnumMixin(t *testing.T) {
	for _, tc := range []struct{ input, mixin, base string }{
		{"class C(str, Enum):\n    pass", "str", "Enum"},
		{"class C(int, enum.Enum):\n    pass", "int", "enum.Enum"},
		{"class C(float, Enum):\n    pass", "float", "Enum"},
		{"class C(Enum):\n    pass", "", "Enum"},
	} {
		p := New(lexer.New(tc.input))
		program := p.ParseProgram()
		checkParserErrors(t, p)
		stmt := program.Statements[0].(*ast.ClassStatement)
		base := "enum.Enum" // the dotted base
		if id, ok := stmt.BaseClass.(*ast.Identifier); ok {
			base = id.Value()
		}
		if stmt.Mixin != tc.mixin || stmt.BaseClass == nil || base != tc.base {
			t.Errorf("%q: mixin %q base %q, want %q %q", tc.input, stmt.Mixin, base, tc.mixin, tc.base)
		}
	}
	for _, input := range []string{
		"class C(A, B):\n    pass",
		"class C(str, int):\n    pass",
		"class C(int, str):\n    pass",
		"class C(str, Enum, A):\n    pass",
		"class C(Enum, str):\n    pass",
	} {
		p := New(lexer.New(input))
		p.ParseProgram()
		errs := p.Errors()
		if len(errs) != 1 || !strings.Contains(errs[0], "multiple inheritance is not supported") {
			t.Errorf("%q: errors %v, want the one multiple inheritance error", input, errs)
		}
	}
}

func TestTryStatement(t *testing.T) {
	input := `try:
    pass
except:
    pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.TryStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.TryStatement. got=%T",
			program.Statements[0])
	}

	if stmt.Body == nil {
		t.Error("try statement Body is nil")
	}

	if len(stmt.ExceptClauses) == 0 {
		t.Error("try statement ExceptClauses is empty")
	}
}

func TestTryStatementExceptTuple(t *testing.T) {
	input := `try:
    x = int("bad")
except (TypeError, ValueError) as e:
    pass`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.TryStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.TryStatement. got=%T",
			program.Statements[0])
	}

	if len(stmt.ExceptClauses) != 1 {
		t.Fatalf("expected 1 except clause, got %d", len(stmt.ExceptClauses))
	}

	if _, ok := stmt.ExceptClauses[0].ExceptType.(*ast.TupleLiteral); !ok {
		t.Fatalf("except type is not ast.TupleLiteral. got=%T", stmt.ExceptClauses[0].ExceptType)
	}

	if stmt.ExceptClauses[0].ExceptVar == nil || stmt.ExceptClauses[0].ExceptVar.Value() != "e" {
		t.Fatalf("except variable not parsed correctly: %#v", stmt.ExceptClauses[0].ExceptVar)
	}
}

func TestFStringLiteral(t *testing.T) {
	input := `f"Hello {name}"`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	fstr, ok := stmt.Expression.(*ast.FStringLiteral)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.FStringLiteral. got=%T", stmt.Expression)
	}

	if len(fstr.Expressions) == 0 {
		t.Error("f-string Expressions is empty")
	}

	if len(fstr.Parts) == 0 {
		t.Error("f-string Parts is empty")
	}
}

func TestTupleLiteral(t *testing.T) {
	input := "(1, 2, 3)"

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("program.Statements does not contain %d statements. got=%d",
			1, len(program.Statements))
	}

	stmt, ok := program.Statements[0].(*ast.ExpressionStatement)
	if !ok {
		t.Fatalf("program.Statements[0] is not ast.ExpressionStatement. got=%T",
			program.Statements[0])
	}

	tuple, ok := stmt.Expression.(*ast.TupleLiteral)
	if !ok {
		t.Fatalf("stmt.Expression is not ast.TupleLiteral. got=%T", stmt.Expression)
	}

	if len(tuple.Elements) != 3 {
		t.Errorf("tuple Elements length = %d, want 3", len(tuple.Elements))
	}
}

// Valid import forms must parse without errors, including as the final line
// with no trailing newline and across semicolons.
func TestImportStatementValidForms(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"simple", "import os\n"},
		{"dotted", "import os.path\n"},
		{"alias", "import os as operating_system\n"},
		{"multiple", "import os, sys, json\n"},
		{"dotted with alias", "import os.path as p, sys\n"},
		{"no trailing newline", "import os"},
		{"semicolon separated", "import os;import sys\n"},
		{"next statement", "import os\nx = 1\n"},
		{"inside try block", "try:\n    import plugin.dyn\nexcept ImportError:\n    x = 1\n"},
		{"inside if block", "if True:\n    import os\n"},
		{"inside def body", "def f():\n    import os\n"},
		{"inside loop", "while True:\n    import os\n"},
		{"followed by same-indent statement", "if True:\n    import os\n    x = 1\n"},
		{"single-line block", "if True: import os\nx = 1\n"},
		{"inside for body", "for i in range(3):\n    import os\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := lexer.New(tt.input)
			p := New(l)
			p.ParseProgram()
			checkParserErrors(t, p)
		})
	}
}

// Invalid module names must be a syntax error at parse time, not a confusing
// "unknown library" or "identifier not found" at runtime: "import a-b" parses
// the module "a" and leaves "-b" to become a following expression.
func TestImportStatementRejectsInvalidModuleName(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"hyphenated", "import status-other\n"},
		{"hyphenated dotted", "import my.status-other\n"},
		{"trailing operator", "import os - 1\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := lexer.New(tt.input)
			p := New(l)
			p.ParseProgram()
			errors := p.Errors()
			if len(errors) == 0 {
				t.Fatalf("expected a parser error for %q", tt.input)
			}
			if !strings.Contains(errors[0], "dotted identifiers") {
				t.Errorf("error %q does not explain the module-name rule", errors[0])
			}
		})
	}
}

// from-import already errors through expectPeek(IMPORT); make sure the new
// guard did not disturb that path or the valid ones.
func TestFromImportStatementHyphenModule(t *testing.T) {
	l := lexer.New("from status-other import y\n")
	p := New(l)
	p.ParseProgram()
	if len(p.Errors()) == 0 {
		t.Fatal("expected a parser error for hyphenated from-import module")
	}
}

// TestMultilineConditionalExpression covers conditional expressions written
// across lines inside brackets, where newlines are whitespace:
//
//	[ {..}
//	  if cond
//	  else {..}, ]
//
// Regression: the same-line-only IF guard used to kill the ternary in
// bracket contexts, derailing the parse into a typed-nil statement.
func TestMultilineConditionalExpression(t *testing.T) {
	input := `items = [
	{"x": 1}
	if flag
	else {"x": 2},
	{"y": 3},
]`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 1 {
		t.Fatalf("statements = %d, want 1 (one assignment)", len(program.Statements))
	}
	assign, ok := program.Statements[0].(*ast.AssignStatement)
	if !ok {
		t.Fatalf("statement = %T, want *ast.AssignStatement", program.Statements[0])
	}
	list, ok := assign.Value.(*ast.ListLiteral)
	if !ok {
		t.Fatalf("value = %T, want *ast.ListLiteral", assign.Value)
	}
	if len(list.Elements) != 2 {
		t.Fatalf("elements = %d, want 2", len(list.Elements))
	}
	if _, ok := list.Elements[0].(*ast.ConditionalExpression); !ok {
		t.Fatalf("first element = %T, want *ast.ConditionalExpression", list.Elements[0])
	}
}

// TestStatementIfAfterNewlineNotConditional ensures the same-line guard
// still applies at statement level: an if on a new line is a statement.
func TestStatementIfAfterNewlineNotConditional(t *testing.T) {
	input := `a = 1
if a > 0:
	b = 2`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	checkParserErrors(t, p)

	if len(program.Statements) != 2 {
		t.Fatalf("statements = %d, want 2 (assign + if)", len(program.Statements))
	}
	if _, ok := program.Statements[1].(*ast.IfStatement); !ok {
		t.Fatalf("second statement = %T, want *ast.IfStatement", program.Statements[1])
	}
}

// TestBrokenIfDoesNotProduceNilStatement covers the malformed-if error
// path: parseIfStatement returns a nil *ast.IfStatement on failure, which
// as an ast.Statement interface is non-nil and used to reach the analyzer
// as a typed nil (nil pointer dereference). parseStatement must normalize
// it to a true nil so callers' nil checks work.
func TestBrokenIfDoesNotProduceNilStatement(t *testing.T) {
	input := `def f():
	if True
	else:
		pass
	return 1`

	l := lexer.New(input)
	p := New(l)
	program := p.ParseProgram()
	if len(p.Errors()) == 0 {
		t.Fatal("malformed if should report parser errors")
	}
	for i, stmt := range program.Statements {
		if stmt == nil {
			t.Fatalf("statement %d is a nil interface", i)
		}
		v := reflect.ValueOf(stmt)
		if (v.Kind() == reflect.Ptr || v.Kind() == reflect.Map) && v.IsNil() {
			t.Fatalf("statement %d is a typed-nil %T", i, stmt)
		}
	}
}

// TestParsePositionalOnly: the '/' marker is accepted in def and lambda
// parameter lists (parameters before it become positional-only), while its
// two malformed placements stay parse errors: twice, and after '*'.
func TestParsePositionalOnly(t *testing.T) {
	valid := []string{
		"def f(a, /, b):\n    return a + b\nf(1, 2)",
		"def f(a, b, /):\n    return a\n",
		"def f(a, /, *, b):\n    return b\n",
		"def f(a, /, b=2, *args, **kw):\n    return b\n",
		"g = lambda a, /, b: a + b",
	}
	for _, src := range valid {
		p := New(lexer.New(src))
		p.ParseProgram()
		if errs := p.Errors(); len(errs) > 0 {
			t.Errorf("valid positional-only syntax %q should parse, got errors: %v", src, errs)
		}
	}

	invalid := []struct {
		src string
		msg string
	}{
		{"def f(a, /, /):\n    return a\n", "'/' may appear at most once"},
		{"def f(a, *, b, /):\n    return a\n", "'/' must precede '*'"},
	}
	for _, tc := range invalid {
		p := New(lexer.New(tc.src))
		p.ParseProgram()
		errs := p.Errors()
		if len(errs) == 0 {
			t.Errorf("malformed positional-only syntax %q should report parser errors", tc.src)
			continue
		}
		if !strings.Contains(errs[0], tc.msg) {
			t.Errorf("error for %q should mention %q, got: %v", tc.src, tc.msg, errs[0])
		}
	}
}

// TestParsePositionalOnlyRecorded: the marker's position is captured on the
// function literal so the evaluator can reject keyword calls.
func TestParsePositionalOnlyRecorded(t *testing.T) {
	p := New(lexer.New("def f(a, b, /, c):\n    return a\n"))
	prog := p.ParseProgram()
	if len(p.Errors()) > 0 {
		t.Fatalf("parse errors: %v", p.Errors())
	}
	fn := prog.Statements[0].(*ast.FunctionStatement).Function
	if got := fn.GetPositionalOnly(); got != 2 {
		t.Fatalf("GetPositionalOnly() = %d, want 2", got)
	}
	if got := fn.GetKeywordOnlyStart(); got != -1 {
		t.Fatalf("GetKeywordOnlyStart() = %d, want -1", got)
	}
}
