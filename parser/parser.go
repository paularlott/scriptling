package parser

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/lexer"
	"github.com/paularlott/scriptling/token"
)

const (
	LOWEST_PRECEDENCE = 0
	LOWEST            = 1
	WALRUS_EXPR       = 2 // := binds looser than everything except another :=
	CONDITIONAL       = 3 // for conditional expressions (x if cond else y)
	OR                = 4
	AND               = 5
	NOT_EXPR          = 6 // prefix `not`: tighter than and/or, looser than comparisons
	// Comparisons share one level, as in Python (==, !=, <, >, <=, >=, in,
	// is): mixed chains like a < b == c are built by parseInfixExpression.
	EQUALS      = 7
	LESSGREATER = 7
	BIT_OR      = 8
	BIT_XOR     = 9
	BIT_AND     = 10
	BIT_SHIFT   = 11
	SUM         = 12
	PRODUCT     = 13
	POWER       = 14
	PREFIX      = 15
	CALL        = 16
)

func precedenceFor(tok token.TokenType) int {
	switch tok {
	case token.IF:
		return CONDITIONAL
	case token.OR:
		return OR
	case token.PIPE:
		return BIT_OR
	case token.WALRUS:
		return WALRUS_EXPR
	case token.CARET:
		return BIT_XOR
	case token.AMPERSAND:
		return BIT_AND
	case token.AND:
		return AND
	case token.EQ, token.NOT_EQ, token.IN, token.NOT_IN, token.IS, token.IS_NOT:
		return EQUALS
	case token.LT, token.GT, token.LTE, token.GTE:
		return LESSGREATER
	case token.LSHIFT, token.RSHIFT:
		return BIT_SHIFT
	case token.PLUS, token.MINUS:
		return SUM
	case token.SLASH, token.FLOORDIV, token.ASTERISK, token.PERCENT:
		return PRODUCT
	case token.POW:
		return POWER
	case token.LPAREN, token.LBRACKET, token.DOT:
		return CALL
	default:
		return LOWEST
	}
}

type Parser struct {
	l        *lexer.Lexer
	errors   []string
	errorBuf [8]string

	curToken       token.Token
	peekToken      token.Token
	skippedNewline bool // true if a NEWLINE was skipped between curToken and peekToken
	skippedSemi    bool // true if the skipped separator was a ';' with no NEWLINE (a;b on one line)
	parenDepth     int  // track parenthesis depth for multiline support

	// Nesting limits (see maxParenDepth). exprDepth and stmtDepth count the
	// expression and statement levels being parsed; tooDeep is the error
	// recorded once a limit is hit, after which parsing stops.
	exprDepth int
	stmtDepth int
	tooDeep   string

	nestedFuncStack []bool // stack: one bool per active function parse, true if body contains nested func/lambda/class
	// scopes names the functions and classes being parsed, innermost last,
	// for TryStatement.Scope.
	scopes  []string
	symbols *ast.SymbolTable

	// genexps holds the generator expressions parsed in the function bodies
	// being parsed; genexpBase is where each body's start in it. A generator
	// expression left lazy makes its function count as containing a nested
	// function (see parseGeneratorCore).
	genexps    []*ast.ListComprehension
	genexpBase []int
}

// Nesting limits. Every pass that runs after parsing (constant folding, the
// cache size estimate, the compiler, the evaluator) walks the syntax tree
// recursively in Go, so the depth of the tree decides how deep they recurse.
// A Go stack overflow is a fatal error that ends the whole process and cannot
// be recovered, so an over-deep program must be a parse error instead. The
// limits match CPython 3.14: 200 nested brackets ("too many nested
// parentheses"), 100 levels of nested blocks ("too many levels of
// indentation"), and chains such as a+a+a or a.b.b.b to 10,000 terms; the
// tree-depth backstop leaves room for that, far below where the walkers
// would overflow (around 800,000 levels).
const (
	maxParenDepth = 200
	maxStmtDepth  = 100
	maxExprDepth  = 20000
)

// stopTooDeep records a nesting-limit error and stops the parse: the token
// stream ends, so the parser unwinds without descending further, and the
// program's only error is this one (see ParseProgram).
func (p *Parser) stopTooDeep(msg string) {
	if p.tooDeep == "" {
		p.tooDeep = fmt.Sprintf("line %d: %s", p.curToken.Line, msg)
	}
	p.peekToken = token.Token{Type: token.EOF, Line: p.curToken.Line}
}

type (
	prefixParseFn func(*Parser) ast.Expression
	infixParseFn  func(*Parser, ast.Expression) ast.Expression
)

func prefixParseFnFor(t token.TokenType) prefixParseFn {
	switch t {
	case token.IDENT:
		return (*Parser).parseIdentifier
	case token.INT:
		return (*Parser).parseIntegerLiteral
	case token.FLOAT:
		return (*Parser).parseFloatLiteral
	case token.STRING:
		return (*Parser).parseStringLiteral
	case token.BYTES:
		return (*Parser).parseBytesLiteral
	case token.F_STRING:
		return (*Parser).parseFStringLiteral
	case token.RF_STRING:
		return (*Parser).parseRawFStringLiteral
	case token.TRUE, token.FALSE:
		return (*Parser).parseBoolean
	case token.NONE:
		return (*Parser).parseNone
	case token.MINUS, token.NOT, token.TILDE, token.PLUS:
		return (*Parser).parsePrefixExpression
	case token.LPAREN:
		return (*Parser).parseGroupedExpression
	case token.LBRACKET:
		return (*Parser).parseListLiteral
	case token.LBRACE:
		return (*Parser).parseDictLiteral
	case token.LAMBDA:
		return (*Parser).parseLambda
	case token.ELLIPSIS:
		return (*Parser).parseEllipsis
	default:
		return nil
	}
}

func infixParseFnFor(t token.TokenType) infixParseFn {
	switch t {
	case token.PLUS, token.MINUS, token.SLASH, token.FLOORDIV, token.ASTERISK,
		token.POW, token.PERCENT, token.EQ, token.NOT_EQ, token.LT, token.GT,
		token.LTE, token.GTE, token.AND, token.OR, token.IN, token.NOT_IN,
		token.IS, token.IS_NOT, token.AMPERSAND, token.PIPE, token.CARET,
		token.LSHIFT, token.RSHIFT:
		return (*Parser).parseInfixExpression
	case token.LPAREN:
		return (*Parser).parseCallExpression
	case token.LBRACKET, token.DOT:
		return (*Parser).parseIndexExpression
	case token.IF:
		return (*Parser).parseConditionalExpression
	case token.WALRUS:
		return (*Parser).parseWalrusExpression
	default:
		return nil
	}
}

func New(l *lexer.Lexer) *Parser {
	p := &Parser{}
	p.Reset(l)
	return p
}

func (p *Parser) Reset(l *lexer.Lexer) {
	p.l = l
	p.errors = p.errorBuf[:0]
	p.curToken = token.Token{}
	p.peekToken = token.Token{}
	p.skippedNewline = false
	p.parenDepth = 0
	p.exprDepth = 0
	p.stmtDepth = 0
	p.tooDeep = ""
	p.symbols = ast.NewSymbolTable()
	p.nextToken()
	p.nextToken()
}

func (p *Parser) Errors() []string {
	return p.errors
}

func (p *Parser) peekError(t token.TokenType) {
	if p.tooDeep != "" {
		return // parsing stopped at a nesting limit; that is the error
	}
	msg := fmt.Sprintf("line %d: expected next token to be %s, got %s instead",
		p.peekToken.Line, t, p.peekToken.Type)
	p.errors = append(p.errors, msg)
}

func (p *Parser) nextToken() {
	p.curToken = p.peekToken
	if p.tooDeep != "" {
		// A nesting limit was hit: the rest of the source is not read.
		p.peekToken = token.Token{Type: token.EOF, Line: p.curToken.Line}
		return
	}
	p.peekToken = p.l.NextToken()
	p.skippedNewline = false
	p.skippedSemi = false

	// Track parenthesis depth based on the token we just consumed (curToken)
	if p.curToken.Type == token.LPAREN || p.curToken.Type == token.LBRACKET || p.curToken.Type == token.LBRACE {
		p.parenDepth++
		if p.parenDepth > maxParenDepth {
			p.stopTooDeep("too many nested parentheses")
			return
		}
	} else if p.curToken.Type == token.RPAREN || p.curToken.Type == token.RBRACKET || p.curToken.Type == token.RBRACE {
		if p.parenDepth > 0 {
			p.parenDepth--
		}
	}

	// Skip NEWLINE and SEMICOLON tokens (always skip these at top level too)
	sawNewline, sawSemi := false, false
	for p.peekToken.Type == token.NEWLINE || p.peekToken.Type == token.SEMICOLON {
		p.skippedNewline = true
		if p.peekToken.Type == token.NEWLINE {
			sawNewline = true
		} else {
			sawSemi = true
		}
		p.peekToken = p.l.NextToken()
	}
	p.skippedSemi = sawSemi && !sawNewline

	// When inside parentheses, also skip INDENT and DEDENT tokens
	// This allows multiline function calls, list literals, dict literals, etc.
	// Note: We need to check this after updating parenDepth so that when we just
	// entered a bracket, we immediately skip any INDENT/DEDENT in peekToken
	if p.parenDepth > 0 {
		for p.peekToken.Type == token.INDENT || p.peekToken.Type == token.DEDENT || p.peekToken.Type == token.NEWLINE || p.peekToken.Type == token.SEMICOLON {
			if p.peekToken.Type == token.NEWLINE || p.peekToken.Type == token.SEMICOLON {
				p.skippedNewline = true
			}
			p.peekToken = p.l.NextToken()
		}
	}
}

func (p *Parser) curTokenIs(t token.TokenType) bool {
	return p.curToken.Type == t
}

func (p *Parser) peekTokenIs(t token.TokenType) bool {
	return p.peekToken.Type == t
}

func (p *Parser) expectPeek(t token.TokenType) bool {
	if p.peekTokenIs(t) {
		p.nextToken()
		return true
	}
	p.peekError(t)
	return false
}

func (p *Parser) curPrecedence() int {
	return precedenceFor(p.curToken.Type)
}

func (p *Parser) nodeLine() ast.LineInfo {
	return ast.NewLineInfo(p.curToken)
}

func (p *Parser) ident(value string) *ast.Identifier {
	return ast.NewIdentifier(p.curToken, p.symbols, value)
}

func (p *Parser) identWithLine(line ast.LineInfo, value string) *ast.Identifier {
	return ast.NewIdentifierWithLine(line, p.symbols, value)
}

func (p *Parser) ParseProgram() *ast.Program {
	program := &ast.Program{Statements: make([]ast.Statement, 0, 4), Symbols: p.symbols}
	indented := p.l.FirstLineIndented()
	if indented {
		p.errors = append(p.errors, "line 1: unexpected indent: the script starts indented "+
			"(start its first line at column 0, e.g. dedent a script embedded in Go source)")
	}

	for !indented && !p.curTokenIs(token.EOF) {
		if p.curTokenIs(token.INDENT) {
			if len(program.Statements) == 0 && len(p.errors) == 0 {
				p.errors = append(p.errors, fmt.Sprintf("line %d: unexpected indent: the script starts indented "+
					"(start its first line at column 0, e.g. dedent a script embedded in Go source)", p.curToken.Line))
			} else {
				p.unexpectedIndent()
			}
		}
		if p.curTokenIs(token.NEWLINE) || p.curTokenIs(token.SEMICOLON) || p.curTokenIs(token.INDENT) || p.curTokenIs(token.DEDENT) {
			p.nextToken()
			continue
		}
		stmt := p.parseStatement()
		if stmt != nil {
			program.Statements = append(program.Statements, stmt)
		}
		p.nextToken()
	}

	if p.tooDeep != "" {
		// Unwinding from the limit leaves half-built constructs behind;
		// their errors would only obscure the real one.
		p.errors = append(p.errors[:0], p.tooDeep)
		program.Statements = nil
	}

	if program.Symbols != nil {
		program.Symbols.Freeze()
	}

	if len(p.errors) == 0 {
		ast.AnalyzeTopLevelLocals(program)
	}

	return program
}

func (p *Parser) parseStatement() ast.Statement {
	// Nested blocks recurse through here: bound them (see maxStmtDepth).
	if p.stmtDepth >= maxStmtDepth {
		p.stopTooDeep("too many levels of indentation")
		return nil
	}
	p.stmtDepth++
	errs := len(p.errors)
	stmt := p.parseStatementInner()
	p.stmtDepth--
	if stmt == nil {
		return nil
	}
	if len(p.errors) == errs {
		p.checkStatementEnd()
	}
	// Statement parsers signal failure by returning a nil concrete pointer,
	// which as an interface is NOT nil and would slip past callers' nil
	// checks (the analyzer then dereferences it). Normalize to a true nil.
	v := reflect.ValueOf(stmt)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface:
		if v.IsNil() {
			return nil
		}
	}
	return stmt
}

// checkStatementEnd refuses a statement followed on the same line by another
// with nothing between them ("a = 1b = 2"), as Python does: statements are
// separated by a newline or a ';'. A compound statement ends at its block's
// DEDENT, which separates it from what follows.
func (p *Parser) checkStatementEnd() {
	if p.skippedNewline || p.parenDepth > 0 || p.curTokenIs(token.DEDENT) {
		return
	}
	switch p.peekToken.Type {
	case token.EOF, token.NEWLINE, token.SEMICOLON, token.DEDENT, token.INDENT:
		return
	}
	p.errors = append(p.errors, fmt.Sprintf("line %d: invalid syntax: %q follows a statement on the same line "+
		"(start a new line, or separate them with ;)", p.peekToken.Line, p.peekToken.Literal))
}

// unexpectedIndent reports an indented line where none may start: not the
// first line of a block, as Python's IndentationError has it.
func (p *Parser) unexpectedIndent() {
	p.errors = append(p.errors, fmt.Sprintf("line %d: unexpected indent", p.curToken.Line))
}

func (p *Parser) parseStatementInner() ast.Statement {
	switch p.curToken.Type {
	case token.IMPORT:
		return p.parseImportStatement()
	case token.FROM:
		return p.parseFromImportStatement()
	case token.DEF:
		return p.parseFunctionStatement()
	case token.CLASS:
		return p.parseClassStatement()
	case token.IF:
		return p.parseIfStatement()
	case token.WHILE:
		return p.parseWhileStatement()
	case token.FOR:
		return p.parseForStatement()
	case token.RETURN:
		return p.parseReturnStatement()
	case token.BREAK:
		return &ast.BreakStatement{Token: p.nodeLine()}
	case token.CONTINUE:
		return &ast.ContinueStatement{Token: p.nodeLine()}
	case token.PASS:
		return &ast.PassStatement{Token: p.nodeLine()}
	case token.DEL:
		return p.parseDelStatement()
	case token.TRY:
		return p.parseTryStatement()
	case token.RAISE:
		return p.parseRaiseStatement()
	case token.GLOBAL:
		return p.parseGlobalStatement()
	case token.NONLOCAL:
		return p.parseNonlocalStatement()
	case token.ASSERT:
		return p.parseAssertStatement()
	case token.WITH:
		return p.parseWithStatement()
	case token.AT:
		return p.parseDecoratedStatement()
	case token.IDENT:
		// PEP 810 soft keyword: "lazy import x" / "lazy from x import y".
		// The hint is accepted and ignored, so the import runs eagerly.
		// Imports are cheap here (no module side effects for Go libraries,
		// cached sources and programs for script libraries) and eager imports
		// keep load errors at the import site.
		// The keyword must share a line with the import: a bare "lazy" line
		// followed by an import line is two statements.
		if p.curToken.Literal == "lazy" && !p.skippedNewline && (p.peekTokenIs(token.IMPORT) || p.peekTokenIs(token.FROM)) {
			p.nextToken()
			return p.parseStatementInner()
		}
		// "yield" is a soft keyword statement: a name-only line that starts
		// a statement and is not part of an assignment is a yield; Python
		// reserves the word entirely, so an explicit yield-as-name use
		// (yield = 5) still parses as an assignment for compatibility.
		// yield (x,) and yield [x] are yields, as in Python.
		if p.curToken.Literal == "yield" &&
			!p.peekTokenIs(token.ASSIGN) && !p.peekTokenIs(token.COMMA) && !p.isAugmentedAssign() &&
			!p.peekTokenIs(token.DOT) {
			return p.parseYieldStatement()
		}
		if p.curToken.Literal == "match" && !p.peekTokenIs(token.ASSIGN) && !p.peekTokenIs(token.COMMA) && !p.peekTokenIs(token.COLON) && !p.peekTokenIs(token.WALRUS) && !p.isAugmentedAssign() && !p.peekTokenIs(token.LPAREN) && !p.peekTokenIs(token.DOT) && !p.peekTokenIs(token.LBRACKET) {
			return p.parseMatchStatement()
		}
		if p.peekTokenIs(token.ASSIGN) {
			return p.parseAssignStatement()
		} else if p.peekTokenIs(token.COMMA) {
			return p.parseMultipleAssignStatement()
		} else if p.isAugmentedAssign() {
			return p.parseAugmentedAssignStatement()
		}
		return p.parseExpressionStatement()
	case token.ASTERISK:
		// Check if this is starred unpacking: *a, b = ...
		if p.peekTokenIs(token.IDENT) {
			return p.parseMultipleAssignStatement()
		}
		return p.parseExpressionStatement()
	default:
		return p.parseExpressionStatement()
	}
}

func (p *Parser) isAugmentedAssign() bool {
	return isAugmentedAssignToken(p.peekToken.Type)
}

func isAugmentedAssignToken(t token.TokenType) bool {
	return t == token.PLUS_EQ || t == token.MINUS_EQ ||
		t == token.MUL_EQ || t == token.DIV_EQ || t == token.FLOORDIV_EQ ||
		t == token.MOD_EQ || t == token.POW_EQ ||
		t == token.AND_EQ || t == token.OR_EQ || t == token.XOR_EQ ||
		t == token.LSHIFT_EQ || t == token.RSHIFT_EQ
}

func (p *Parser) parseAssignStatement() ast.Statement {
	stmt := &ast.AssignStatement{Token: p.nodeLine()}
	stmt.Left = p.parseExpression(LOWEST)

	if !p.expectPeek(token.ASSIGN) {
		return nil
	}

	p.nextToken()
	if p.yieldAtValue() {
		return p.parseYieldAssign(stmt.Token, stmt.Left)
	}

	// The value may chain: a = b = 5, a = (b, c) = (1, 2). parseAssignValue
	// detects another '=' after the candidate value and links the chain.
	first := p.parseExpressionWithConditional()
	stmt.Value, stmt.Chained = p.parseAssignValue(stmt.Token, first)

	return stmt
}

func (p *Parser) parseMultipleAssignStatement() ast.Statement {
	names := make([]*ast.Identifier, 0, 4)
	starredIndex := -1
	// A target element that is not a bare (starred) identifier — a group like
	// (b, c) or [b, c], an index like x[0], an attribute like obj.attr — makes
	// the statement complex: it is emitted as a general AssignStatement with a
	// tuple target, which supports nested destructuring targets.
	var elements []ast.Expression
	complex := false

	addIdent := func(id *ast.Identifier) {
		names = append(names, id)
		if complex {
			elements = append(elements, id)
		}
	}

	// starred is the *name target, kept to mark it in a complex target list.
	var starred *ast.Identifier

	// Parse first target (may be starred)
	if p.curTokenIs(token.ASTERISK) {
		starredIndex = 0
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		if p.peekTokenIs(token.COMMA) || p.peekTokenIs(token.ASSIGN) {
			starred = p.ident(p.curToken.Literal)
			addIdent(starred)
			goto rest
		}
	}
	if p.curTokenIs(token.IDENT) && !p.peekTokenIs(token.COMMA) && !p.peekTokenIs(token.ASSIGN) {
		// Identifier carrying a target suffix (x[0], obj.attr): parse the
		// full target expression.
		complex = true
		elements = append(elements, p.parseExpression(LOWEST))
	} else if p.curTokenIs(token.IDENT) {
		addIdent(p.ident(p.curToken.Literal))
	} else {
		p.errors = append(p.errors, fmt.Sprintf("expected identifier, got %s", p.curToken.Type))
		return nil
	}

rest:
	// Parse remaining targets
	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		if p.peekTokenIs(token.ASSIGN) {
			break // trailing comma: a, = ... and *a, = ...
		}
		p.nextToken() // move to next token

		// Check for starred identifier
		if p.curTokenIs(token.ASTERISK) {
			if starredIndex != -1 {
				p.errors = append(p.errors, "multiple starred expressions in assignment")
				return nil
			}
			starredIndex = len(names)
			if !p.expectPeek(token.IDENT) {
				return nil
			}
			starred = p.ident(p.curToken.Literal)
			addIdent(starred)
			continue
		}

		if p.curTokenIs(token.IDENT) && (p.peekTokenIs(token.COMMA) || p.peekTokenIs(token.ASSIGN)) {
			addIdent(p.ident(p.curToken.Literal))
			continue
		}

		// Grouped or subscripted target: (b, c), [b, c], x[0], obj.attr
		if !complex {
			complex = true
			elements = make([]ast.Expression, 0, len(names)+1)
			for _, name := range names {
				elements = append(elements, name)
			}
		}
		if p.curTokenIs(token.LPAREN) || p.curTokenIs(token.LBRACKET) || p.curTokenIs(token.IDENT) {
			elements = append(elements, p.parseExpression(LOWEST))
			continue
		}
		p.errors = append(p.errors, fmt.Sprintf("expected identifier, got %s", p.curToken.Type))
		return nil
	}

	if starredIndex != -1 && complex {
		// a, (b, c), *rest = ...: the general tuple target takes a starred
		// element.
		for i, e := range elements {
			if e == ast.Expression(starred) {
				elements[i] = &ast.StarredElement{Token: p.nodeLine(), Value: starred}
			}
		}
	}

	if !p.expectPeek(token.ASSIGN) {
		return nil
	}

	p.nextToken()

	if p.yieldAtValue() {
		if starredIndex != -1 {
			p.errors = append(p.errors, fmt.Sprintf("line %d: starred assignment from a yield is not supported", p.curToken.Line))
			return nil
		}
		if !complex {
			elements = make([]ast.Expression, len(names))
			for i, name := range names {
				elements[i] = name
			}
		}
		return p.parseYieldAssign(p.nodeLine(), &ast.TupleLiteral{Elements: elements})
	}

	if complex {
		firstValue := p.parseExpressionWithConditional()
		value, chained := p.parseAssignValue(p.nodeLine(), firstValue)
		return &ast.AssignStatement{
			Token:   p.nodeLine(),
			Left:    &ast.TupleLiteral{Elements: elements},
			Value:   value,
			Chained: chained,
		}
	}

	// Parse the value - check if it's a comma-separated list (tuple packing)
	firstValue := p.parseExpression(LOWEST)

	// If there's a comma after the first value, it's tuple packing
	if p.peekTokenIs(token.COMMA) {
		values := make([]ast.Expression, 1, 4)
		values[0] = firstValue
		for p.peekTokenIs(token.COMMA) {
			p.nextToken() // consume comma
			p.nextToken() // move to next expression
			values = append(values, p.parseExpression(LOWEST))
		}
		// Create a tuple literal from the values
		value := &ast.TupleLiteral{
			Elements: values,
		}
		return p.multipleAssignOrChain(names, starredIndex, value)
	}

	// Single value (must be a tuple/list to unpack)
	return p.multipleAssignOrChain(names, starredIndex, firstValue)
}

// multipleAssignOrChain finishes a flat multiple-assignment after its value
// has been parsed. A following '=' makes that value the next link's target
// list (a, b = c, d = 1, 2): the statement becomes a chained assignment over
// tuple targets, since MultipleAssignStatement carries no chain. Starred
// targets cannot chain — the tuple-target path has no starred support.
func (p *Parser) multipleAssignOrChain(names []*ast.Identifier, starredIndex int, value ast.Expression) ast.Statement {
	if !p.peekTokenIs(token.ASSIGN) {
		return &ast.MultipleAssignStatement{
			Token:        names[0].Token,
			Names:        names,
			Value:        value,
			StarredIndex: starredIndex,
		}
	}
	if starredIndex != -1 {
		p.errors = append(p.errors, "starred unpacking cannot be chained")
		return nil
	}
	inner := &ast.AssignStatement{Token: p.nodeLine(), Left: value}
	p.nextToken() // consume =
	p.nextToken() // move to value
	first := p.parseExpressionWithConditional()
	inner.Value, inner.Chained = p.parseAssignValue(p.nodeLine(), first)
	targets := make([]ast.Expression, len(names))
	for i, name := range names {
		targets[i] = name
	}
	return &ast.AssignStatement{
		Token:   names[0].Token,
		Left:    &ast.TupleLiteral{Elements: targets},
		Value:   inner.Value,
		Chained: inner,
	}
}

func (p *Parser) parseAugmentedAssignStatement() *ast.AugmentedAssignStatement {
	stmt := &ast.AugmentedAssignStatement{Token: p.nodeLine()}
	stmt.Name = p.ident(p.curToken.Literal)
	stmt.Left = stmt.Name

	p.nextToken()
	stmt.Operator = ast.ParseOp(p.curToken.Literal)

	p.nextToken()
	stmt.Value = p.parseExpression(LOWEST)

	return stmt
}

func (p *Parser) parseImportStatement() *ast.ImportStatement {
	stmt := &ast.ImportStatement{Token: p.nodeLine()}

	if !p.expectPeek(token.IDENT) {
		return nil
	}

	name, tok, ok := p.parseDottedName()
	if !ok {
		return nil
	}
	stmt.Name = p.identWithLine(tok, name)

	// Check for alias (as)
	if p.peekTokenIs(token.AS) {
		p.nextToken()
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		alias := p.ident(p.curToken.Literal)
		stmt.SetImportOverflow(alias, nil, nil)
	}

	// Check for additional imports separated by commas
	for p.peekTokenIs(token.COMMA) {
		p.nextToken()
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		addName, tok, ok := p.parseDottedName()
		if !ok {
			return nil
		}
		stmt.AppendAdditionalName(p.identWithLine(tok, addName))

		var addAlias *ast.Identifier
		if p.peekTokenIs(token.AS) {
			p.nextToken()
			if !p.expectPeek(token.IDENT) {
				return nil
			}
			addAlias = p.ident(p.curToken.Literal)
		}
		stmt.AppendAdditionalAlias(addAlias)
	}

	// Module names are dotted identifiers, so nothing else may share the
	// import's line: "import status-other" must fail here instead of parsing
	// "-other" as a following statement. A statement boundary in peekToken
	// ends the import — note a DEDENT can sit in peekToken directly, because
	// the lexer does not always emit a NEWLINE before a final DEDENT.
	// "from X import Y" already rejects this via expectPeek(IMPORT).
	switch p.peekToken.Type {
	case token.EOF, token.NEWLINE, token.SEMICOLON, token.INDENT, token.DEDENT:
		return stmt
	}
	if !p.skippedNewline {
		p.errors = append(p.errors, fmt.Sprintf(
			"line %d: expected end of line after import, got %q — module names must be dotted identifiers",
			p.peekToken.Line, p.peekToken.Literal))
		return nil
	}

	return stmt
}

// parseFromImportStatement parses "from X import Y, Z" or "from X import Y as A"
// Also handles relative imports: "from . import X", "from .. import X", "from .module import X"
func (p *Parser) parseFromImportStatement() *ast.FromImportStatement {
	stmt := &ast.FromImportStatement{Token: p.nodeLine()}

	// Check for relative imports (leading dots). The lexer folds "..." into a
	// single ELLIPSIS token, which counts as three dots here.
	relativeLevel := 0
	for p.peekTokenIs(token.DOT) || p.peekTokenIs(token.ELLIPSIS) {
		p.nextToken() // consume dot(s)
		if p.curTokenIs(token.ELLIPSIS) {
			relativeLevel += 3
		} else {
			relativeLevel++
		}
	}

	stmt.RelativeLevel = relativeLevel

	// After dots, check what comes next:
	// - If we have dots and next is IMPORT: "from . import X" or "from .. import X"
	// - If we have dots and next is IDENT: "from .module import X"
	// - If no dots and next is IDENT: "from module import X" (absolute import)
	if relativeLevel > 0 {
		if p.peekTokenIs(token.IMPORT) {
			// Pure relative import: "from . import X" - no module name
			stmt.Module = nil
		} else if p.peekTokenIs(token.IDENT) {
			// Relative import with module: "from .module import X"
			p.nextToken() // move to identifier
			moduleName, tok, ok := p.parseDottedName()
			if !ok {
				return nil
			}
			stmt.Module = p.identWithLine(tok, moduleName)
		} else {
			p.errors = append(p.errors, fmt.Sprintf("line %d: expected identifier or 'import' after relative import dots", p.curToken.Line))
			return nil
		}
	} else {
		// Absolute import: "from module import X"
		if !p.peekTokenIs(token.IDENT) {
			p.errors = append(p.errors, fmt.Sprintf("line %d: expected module name after 'from'", p.curToken.Line))
			return nil
		}
		p.nextToken() // move to identifier

		moduleName, tok, ok := p.parseDottedName()
		if !ok {
			return nil
		}
		stmt.Module = p.identWithLine(tok, moduleName)
	}

	// Expect 'import' keyword
	if !p.expectPeek(token.IMPORT) {
		return nil
	}

	// "from X import *" binds every public name of X.
	if p.peekTokenIs(token.ASTERISK) {
		p.nextToken()
		if stmt.Module == nil {
			p.errors = append(p.errors, fmt.Sprintf("line %d: 'from . import *' needs a module name", p.curToken.Line))
			return nil
		}
		stmt.Star = true
		return stmt
	}

	// Parse the names to import, optionally wrapped in parentheses so the
	// list can span lines and end with a trailing comma.
	parenthesized := p.peekTokenIs(token.LPAREN)
	if parenthesized {
		p.nextToken() // consume '('
	}

	stmt.Names = make([]*ast.Identifier, 0, 2)
	stmt.Aliases = make([]*ast.Identifier, 0, 2)
	for {
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		stmt.Names = append(stmt.Names, p.ident(p.curToken.Literal))

		// Check for alias (as)
		if p.peekTokenIs(token.AS) {
			p.nextToken() // consume 'as'
			if !p.expectPeek(token.IDENT) {
				return nil
			}
			stmt.Aliases = append(stmt.Aliases, p.ident(p.curToken.Literal))
		} else {
			stmt.Aliases = append(stmt.Aliases, nil)
		}

		if !p.peekTokenIs(token.COMMA) {
			break
		}
		p.nextToken() // consume comma
		if parenthesized && p.peekTokenIs(token.RPAREN) {
			break // trailing comma
		}
	}

	if parenthesized && !p.expectPeek(token.RPAREN) {
		return nil
	}

	return stmt
}

func (p *Parser) parseDottedName() (string, ast.LineInfo, bool) {
	var builder strings.Builder
	tok := p.nodeLine()
	builder.WriteString(p.curToken.Literal)
	for p.peekTokenIs(token.DOT) {
		p.nextToken() // consume dot
		if !p.expectPeek(token.IDENT) {
			return "", ast.LineInfo{}, false
		}
		builder.WriteByte('.')
		builder.WriteString(p.curToken.Literal)
		tok = p.nodeLine()
	}
	return builder.String(), tok, true
}

func (p *Parser) parseReturnStatement() *ast.ReturnStatement {
	stmt := &ast.ReturnStatement{Token: p.nodeLine()}

	if !p.skippedNewline && !p.peekTokenIs(token.NEWLINE) && !p.peekTokenIs(token.SEMICOLON) && !p.peekTokenIs(token.EOF) && !p.peekTokenIs(token.DEDENT) {
		p.nextToken()
		first := p.parseExpressionWithConditional()
		stmt.ReturnValue = p.parseTuplePackingTail(stmt.Token, first)
	}

	return stmt
}

func (p *Parser) parseDelStatement() *ast.DelStatement {
	stmt := &ast.DelStatement{Token: p.nodeLine()}

	if p.peekTokenIs(token.NEWLINE) || p.peekTokenIs(token.SEMICOLON) || p.peekTokenIs(token.EOF) || p.peekTokenIs(token.DEDENT) {
		p.errors = append(p.errors, fmt.Sprintf("line %d: expected target after 'del'", p.curToken.Line))
		return nil
	}

	p.nextToken()
	stmt.Target = p.parseExpression(LOWEST)
	if stmt.Target == nil {
		return nil
	}

	// Multiple targets: del a, b, c
	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		p.nextToken() // move to the next target
		target := p.parseExpression(LOWEST)
		if target == nil {
			return nil
		}
		stmt.ExtraTargets = append(stmt.ExtraTargets, target)
	}

	return stmt
}

func (p *Parser) parseExpressionStatement() ast.Statement {
	tok := p.nodeLine()
	bareEllipsis := p.curTokenIs(token.ELLIPSIS)
	expr := p.parseExpressionWithConditional()
	if bareEllipsis {
		// "..." alone as a statement is a stub body: it stands for nothing,
		// so a function whose body is "..." returns None.
		if id, ok := expr.(*ast.Identifier); ok && id.Value() == ast.EllipsisName {
			expr = ast.NoneLiteral
		}
	}
	if p.peekTokenIs(token.COLON) {
		// match (a, b): and match [a, b]: parse as a call or subscript of
		// the soft keyword; the colon shows they are match statements.
		if subject := matchSubjectFrom(expr); subject != nil {
			return p.parseMatchCases(&ast.MatchStatement{Token: tok, Subject: subject})
		}
		return p.parseAnnotatedTail(expr)
	}
	if p.peekTokenIs(token.ASSIGN) {
		stmt := &ast.AssignStatement{Token: p.nodeLine(), Left: expr}
		p.nextToken() // consume =
		p.nextToken() // move to value
		if p.yieldAtValue() {
			return p.parseYieldAssign(stmt.Token, expr)
		}
		first := p.parseExpressionWithConditional()
		stmt.Value, stmt.Chained = p.parseAssignValue(p.nodeLine(), first)
		return stmt
	}
	if isAugmentedAssignToken(p.peekToken.Type) {
		stmt := &ast.AugmentedAssignStatement{Token: p.nodeLine(), Left: expr}
		if ident, ok := expr.(*ast.Identifier); ok {
			stmt.Name = ident
		}
		p.nextToken() // consume operator
		stmt.Operator = ast.ParseOp(p.curToken.Literal)
		p.nextToken() // move to value
		stmt.Value = p.parseExpressionWithConditional()
		return stmt
	}
	expr = p.parseTuplePackingTail(p.nodeLine(), expr)
	// A comma-separated target list followed by '=' (x[0], y = ... or
	// (a, b), c = ...) is an assignment with a tuple target.
	if p.peekTokenIs(token.ASSIGN) {
		stmt := &ast.AssignStatement{Token: p.nodeLine(), Left: expr}
		p.nextToken() // consume =
		p.nextToken() // move to value
		if p.yieldAtValue() {
			return p.parseYieldAssign(stmt.Token, expr)
		}
		first := p.parseExpressionWithConditional()
		stmt.Value, stmt.Chained = p.parseAssignValue(p.nodeLine(), first)
		return stmt
	}
	return &ast.ExpressionStatement{Token: p.nodeLine(), Expression: expr}
}

// parseYieldStatement parses `yield`, `yield value`, `yield a, b` and
// `yield from iterable` as a statement. A yield is otherwise only accepted as
// the whole right-hand side of an assignment (see parseYieldAssign); in any
// other expression position it parses as a plain name and fails at compile.
func (p *Parser) parseYieldStatement() ast.Statement {
	stmt := &ast.YieldStatement{Token: p.nodeLine()}
	if !p.parseYieldValue(stmt) {
		return nil
	}
	return stmt
}

// parseYieldValue parses what follows the yield keyword (the current token)
// into stmt: nothing (yield None), a value or implicit tuple, or `from` and
// the iterable to delegate to.
func (p *Parser) parseYieldValue(stmt *ast.YieldStatement) bool {
	if p.skippedNewline || p.peekTokenIs(token.NEWLINE) || p.peekTokenIs(token.EOF) || p.peekTokenIs(token.DEDENT) || p.peekTokenIs(token.SEMICOLON) || p.peekTokenIs(token.RPAREN) {
		return true
	}
	if p.peekTokenIs(token.FROM) {
		p.nextToken() // consume from
		p.nextToken() // move to the iterable
		stmt.From = true
		stmt.Value = p.parseExpressionWithConditional()
		return stmt.Value != nil
	}
	p.nextToken() // move to the value expression
	first := p.parseExpressionWithConditional()
	if first == nil {
		return false
	}
	stmt.Value = p.parseTuplePackingTail(stmt.Token, first)
	return true
}

// yieldAtValue reports whether an assignment's value (the current token)
// is a yield: `x = yield v` or `x = (yield v)`.
func (p *Parser) yieldAtValue() bool {
	if p.curTokenIs(token.IDENT) {
		return p.curToken.Literal == "yield" && !p.peekTokenIs(token.ASSIGN)
	}
	return p.curTokenIs(token.LPAREN) && p.peekTokenIs(token.IDENT) && p.peekToken.Literal == "yield"
}

// parseYieldAssign parses the yield forming an assignment's whole value, the
// current token being `yield` or the `(` before it; target receives the
// value sent into the generator.
func (p *Parser) parseYieldAssign(tok ast.LineInfo, target ast.Expression) ast.Statement {
	stmt := &ast.YieldStatement{Token: tok, Target: target}
	paren := p.curTokenIs(token.LPAREN)
	if paren {
		p.nextToken() // move to yield
	}
	if !p.parseYieldValue(stmt) {
		return nil
	}
	if paren && !p.expectPeek(token.RPAREN) {
		return nil
	}
	return stmt
}

// parseAnnotatedTail finishes an annotated assignment after the target
// expression has been parsed (count: int = 5, self.offset: float = 0.5,
// d["k"]: str = ""). The annotation is parsed and recorded but never
// evaluated; a bare annotation with no value is a runtime no-op outside
// class bodies, where the name is kept as field metadata for @dataclass.
func (p *Parser) parseAnnotatedTail(expr ast.Expression) ast.Statement {
	p.nextToken() // consume :
	p.nextToken() // move to the annotation expression
	annotation := p.parseExpression(LOWEST)
	if annotation == nil {
		return nil
	}
	target, ok := expr.(*ast.Identifier)
	if !ok {
		// Attribute/subscript annotation targets are not field metadata;
		// behave as before (assign the value when present, else no-op).
		if !p.peekTokenIs(token.ASSIGN) {
			return &ast.PassStatement{Token: p.nodeLine()}
		}
		stmt := &ast.AssignStatement{Token: p.nodeLine(), Left: expr}
		p.nextToken() // consume =
		p.nextToken() // move to value
		first := p.parseExpressionWithConditional()
		stmt.Value = p.parseTuplePackingTail(p.nodeLine(), first)
		return stmt
	}
	stmt := &ast.AnnotatedAssignStatement{Token: p.nodeLine(), Target: target, Annotation: annotation}
	if p.peekTokenIs(token.ASSIGN) {
		p.nextToken() // consume =
		p.nextToken() // move to value
		first := p.parseExpressionWithConditional()
		stmt.Value = p.parseTuplePackingTail(p.nodeLine(), first)
	}
	return stmt
}

func (p *Parser) parseExpression(precedence int) ast.Expression {
	prefix := prefixParseFnFor(p.curToken.Type)
	if prefix == nil {
		p.noPrefixParseFnError(p.curToken.Type)
		return nil
	}
	// Each level of recursion, and each infix step below (which wraps the
	// expression parsed so far, as in a.b.b.b or a+a+a), makes the tree one
	// level deeper: bound both (see maxExprDepth). Every return restores the
	// depth, so siblings start again from this expression's depth.
	if p.exprDepth >= maxExprDepth {
		p.stopTooDeep("expression too complex")
		return nil
	}
	startDepth := p.exprDepth
	p.exprDepth++
	return p.parseInfixTail(prefix(p), precedence, startDepth)
}

// parseExpressionFrom continues an expression whose leading operand has
// already been parsed (the current token ends it).
func (p *Parser) parseExpressionFrom(leftExp ast.Expression, precedence int) ast.Expression {
	if p.exprDepth >= maxExprDepth {
		p.stopTooDeep("expression too complex")
		return nil
	}
	startDepth := p.exprDepth
	p.exprDepth++
	return p.parseInfixTail(leftExp, precedence, startDepth)
}

// parseInfixTail applies infix and postfix operators to leftExp while they
// bind tighter than precedence, then restores the expression depth.
func (p *Parser) parseInfixTail(leftExp ast.Expression, precedence, startDepth int) ast.Expression {
	for {
		peekType := p.peekToken.Type
		switch peekType {
		case token.NEWLINE, token.SEMICOLON, token.EOF, token.COLON:
			p.exprDepth = startDepth
			return leftExp
		}
		if precedence >= precedenceFor(peekType) {
			p.exprDepth = startDepth
			return leftExp
		}

		// Special handling for IF token at statement level: only treat as a
		// conditional expression if it appears on the same line, so
		// "x = 1\nif cond:" stays a statement. Inside brackets newlines are
		// whitespace, and "x if cond\nelse y" written across lines is a
		// perfectly valid conditional expression.
		if peekType == token.IF && p.skippedNewline && p.parenDepth == 0 {
			p.exprDepth = startDepth
			return leftExp
		}

		// Don't continue parsing infix expressions across newlines at top level
		// This prevents "a = 1\n*b, c = [2, 3]" from being parsed as "a = 1 * b"
		if p.parenDepth == 0 && p.skippedNewline {
			p.exprDepth = startDepth
			return leftExp
		}

		infix := infixParseFnFor(peekType)
		if infix == nil {
			p.exprDepth = startDepth
			return leftExp
		}
		if p.exprDepth >= maxExprDepth {
			p.stopTooDeep("expression too complex")
			p.exprDepth = startDepth
			return leftExp
		}
		p.exprDepth++
		p.nextToken()
		leftExp = infix(p, leftExp)
	}
}

// parseConditionalExpression parses conditional expressions (x if cond else y)
// Called as an infix parser when IF is seen after an expression
func (p *Parser) parseConditionalExpression(trueExpr ast.Expression) ast.Expression {
	p.nextToken() // move to condition
	condition := p.parseExpression(LOWEST)

	if !p.expectPeek(token.ELSE) {
		return nil
	}
	p.nextToken() // move to false expression
	// Parse the false expression one level looser than the conditional
	// itself: a following `if` continues into the else branch, making
	// a if c1 else b if c2 else d right-associative, as in Python
	// (a if c1 else (b if c2 else d)).
	falseExpr := p.parseExpression(CONDITIONAL - 1)
	return &ast.ConditionalExpression{
		TrueExpr:  trueExpr,
		Condition: condition,
		FalseExpr: falseExpr,
	}
}

// parseExpressionWithConditional parses expressions including conditional expressions (x if cond else y)
// This is now just a wrapper that calls parseExpression with LOWEST precedence
// The actual conditional expression handling is done via the registered infix parser
func (p *Parser) parseExpressionWithConditional() ast.Expression {
	// A leading * starts an unpacked element of an implicit tuple:
	// x = *t, 3 / return *a, b. parseTuplePackingTail rejects a lone *t.
	if p.curTokenIs(token.ASTERISK) {
		tok := p.nodeLine()
		p.nextToken()
		inner := p.parseExpression(LOWEST)
		if inner == nil {
			return nil
		}
		return &ast.StarredElement{Token: tok, Value: inner}
	}
	return p.parseExpression(LOWEST)
}

// parseTuplePackingTail checks for a trailing comma indicating implicit tuple packing.
// tok is the token to use for the TupleLiteral node.
func (p *Parser) parseTuplePackingTail(tok ast.LineInfo, first ast.Expression) ast.Expression {
	if !p.peekTokenIs(token.COMMA) {
		if _, starred := first.(*ast.StarredElement); starred {
			p.errors = append(p.errors, fmt.Sprintf("line %d: can't use starred expression here", p.curToken.Line))
		}
		return first
	}
	elements := make([]ast.Expression, 1, 4)
	elements[0] = first
	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma — skippedNewline is now set if a newline followed
		if p.skippedNewline || p.peekTokenIs(token.EOF) || p.peekTokenIs(token.DEDENT) {
			break // trailing comma at end of line
		}
		p.nextToken()
		elements = append(elements, p.parseExpressionWithConditional())
	}
	return &ast.TupleLiteral{Elements: elements}
}

// parseAssignValue finishes the right-hand side of an assignment after the
// first value expression has been parsed. That expression may itself turn out
// to be the next target of a chained assignment — the c in (a, b) = c = (1, 2)
// — in which case the chain is built here and the shared value (evaluated
// once, as in Python) is returned along with the chain's first link.
func (p *Parser) parseAssignValue(tok ast.LineInfo, first ast.Expression) (ast.Expression, *ast.AssignStatement) {
	value := p.parseTuplePackingTail(tok, first)
	if !p.peekTokenIs(token.ASSIGN) {
		return value, nil
	}
	inner := &ast.AssignStatement{Token: p.nodeLine(), Left: value}
	p.nextToken() // consume =
	p.nextToken() // move to value
	next := p.parseExpressionWithConditional()
	innerValue, deeper := p.parseAssignValue(p.nodeLine(), next)
	inner.Value = innerValue
	inner.Chained = deeper
	return innerValue, inner
}

func (p *Parser) noPrefixParseFnError(t token.TokenType) {
	if p.tooDeep != "" {
		return // parsing stopped at a nesting limit; that is the error
	}
	if t == token.ILLEGAL && p.curToken.Literal == lexer.UnterminatedString {
		p.errors = append(p.errors, fmt.Sprintf("line %d: %s", p.curToken.Line, lexer.UnterminatedString))
		return
	}
	msg := fmt.Sprintf("line %d: no prefix parse function for %s found", p.curToken.Line, t)
	p.errors = append(p.errors, msg)
}

func (p *Parser) parseIdentifier() ast.Expression {
	return p.ident(p.curToken.Literal)
}

func (p *Parser) parseIntegerLiteral() ast.Expression {
	lit := &ast.IntegerLiteral{}
	if value, ok := parseFastIntegerLiteral(p.curToken.Literal); ok {
		lit.Value = value
		return lit
	}
	// Python-style digit separators: 1_000_000 (only between digits, which
	// the lexer enforces).
	literal := strings.ReplaceAll(p.curToken.Literal, "_", "")
	value, err := strconv.ParseInt(literal, 0, 64)
	if err != nil {
		msg := fmt.Sprintf("line %d: could not parse %q as integer", p.curToken.Line, p.curToken.Literal)
		p.errors = append(p.errors, msg)
		return nil
	}
	lit.Value = value
	return lit
}

func parseFastIntegerLiteral(s string) (int64, bool) {
	if len(s) == 0 || len(s) > 19 {
		return 0, false
	}
	var value int64
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		digit := int64(ch - '0')
		if value > (1<<63-1-digit)/10 {
			return 0, false
		}
		value = value*10 + digit
	}
	return value, true
}

func (p *Parser) parseFloatLiteral() ast.Expression {
	lit := &ast.FloatLiteral{}
	value, err := strconv.ParseFloat(strings.ReplaceAll(p.curToken.Literal, "_", ""), 64)
	// A literal too large for a float is infinity, as in Python (1e400).
	if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange {
		err = nil
	}
	if err != nil {
		msg := fmt.Sprintf("line %d: could not parse %q as float", p.curToken.Line, p.curToken.Literal)
		p.errors = append(p.errors, msg)
		return nil
	}
	lit.Value = value
	return lit
}

func (p *Parser) parseStringLiteral() ast.Expression {
	return p.parseAdjacentStrings(&ast.StringLiteral{Value: strings.Clone(p.curToken.Literal)})
}

// parseBytesLiteral turns a b"..." literal into a constant Bytes object.
func (p *Parser) parseBytesLiteral() ast.Expression {
	return &ast.BytesLiteral{Value: []byte(p.curToken.Literal)}
}

func (p *Parser) parseFStringLiteral() ast.Expression {
	fstr := &ast.FStringLiteral{Value: strings.Clone(p.curToken.Literal)}
	var specs, convs, debugs []string
	fstr.Parts, fstr.Expressions, specs, convs, debugs = p.parseFStringContent(p.curToken.Literal, false)
	fstr.SetFormatSpecs(specs)
	fstr.SetConversions(convs)
	fstr.SetDebugTexts(debugs)
	return p.parseAdjacentStrings(fstr)
}

func (p *Parser) parseRawFStringLiteral() ast.Expression {
	fstr := &ast.FStringLiteral{Value: strings.Clone(p.curToken.Literal)}
	var specs, convs, debugs []string
	fstr.Parts, fstr.Expressions, specs, convs, debugs = p.parseFStringContent(p.curToken.Literal, true)
	fstr.SetFormatSpecs(specs)
	fstr.SetConversions(convs)
	fstr.SetDebugTexts(debugs)
	return p.parseAdjacentStrings(fstr)
}

// parseAdjacentStrings handles implicit string concatenation (Python-style).
// Adjacent string/f-string literals are concatenated: "hello" " world" → "hello world"
// Plain string + plain string is merged at parse time (zero runtime cost).
// Mixed string + f-string creates an InfixExpression with "+" operator.
// Only concatenates on the same logical line, or across lines inside parens/brackets.
func (p *Parser) parseAdjacentStrings(left ast.Expression) ast.Expression {
	if leftStr, ok := left.(*ast.StringLiteral); ok {
		var builder strings.Builder
		usedBuilder := false
		for (p.parenDepth > 0 || !p.skippedNewline) && p.peekTokenIs(token.STRING) {
			if !usedBuilder {
				builder.Grow(len(leftStr.Value) + len(p.peekToken.Literal) + 8)
				builder.WriteString(leftStr.Value)
				usedBuilder = true
			}
			p.nextToken()
			builder.WriteString(p.curToken.Literal)
		}
		if usedBuilder {
			leftStr.Value = builder.String()
		}
	}

	for (p.parenDepth > 0 || !p.skippedNewline) && (p.peekTokenIs(token.STRING) || p.peekTokenIs(token.F_STRING) || p.peekTokenIs(token.RF_STRING)) {
		p.nextToken()

		var right ast.Expression
		if p.curTokenIs(token.STRING) {
			right = &ast.StringLiteral{Value: strings.Clone(p.curToken.Literal)}
		} else {
			fstr := &ast.FStringLiteral{Value: strings.Clone(p.curToken.Literal)}
			var specs, convs, debugs []string
			fstr.Parts, fstr.Expressions, specs, convs, debugs = p.parseFStringContent(p.curToken.Literal, p.curTokenIs(token.RF_STRING))
			fstr.SetFormatSpecs(specs)
			fstr.SetConversions(convs)
			fstr.SetDebugTexts(debugs)
			right = fstr
		}

		concat := &ast.InfixExpression{
			Operator: ast.OpAdd,
			Left:     left,
			Right:    right,
		}
		concat.SetIntFast()
		left = concat
	}
	return left
}

func (p *Parser) parseFStringContent(content string, raw bool) ([]string, []ast.Expression, []string, []string, []string) {
	parts := make([]string, 0, 4)
	expressions := make([]ast.Expression, 0, 2)
	formatSpecs := make([]string, 0, 2)
	var current strings.Builder
	i := 0

	conversions := make([]string, 0, 2)
	debugTexts := make([]string, 0, 2)

	for i < len(content) {
		if content[i] == '{' && i+1 < len(content) && content[i+1] != '{' {
			// Found expression start
			parts = append(parts, current.String())
			current.Reset()
			i++ // skip {

			// Extract expression until !, : or }
			var exprStr strings.Builder
			var formatSpec strings.Builder
			conversion := ""
			// The expression ends at a top-level '}', ':' or '!' conversion.
			// Brackets and string literals are skipped over, so slices
			// (x[1:3]), dict literals, lambdas, x != y and quoted braces
			// ('{}'.format(v)) stay inside the expression, as in Python.
			depth := 0
			topComma := false
		scan:
			for i < len(content) {
				c := content[i]
				switch c {
				case ',':
					if depth == 0 {
						topComma = true
					}
				case '\'', '"':
					// A whole string literal, nested f-strings and quotes
					// like the enclosing f-string's included (PEP 701).
					end := lexer.SkipStringLiteral(content, i)
					exprStr.WriteString(content[i:end])
					i = end
					continue
				case '(', '[', '{':
					depth++
				case ')', ']':
					// Clamped: a stray closer must not stop a later
					// top-level '}' from ending the expression.
					if depth > 0 {
						depth--
					}
				case '}':
					if depth == 0 {
						break scan
					}
					depth--
				case ':':
					if depth == 0 {
						break scan
					}
				case '!':
					if depth == 0 && (i+1 >= len(content) || content[i+1] != '=') {
						break scan
					}
				}
				exprStr.WriteByte(c)
				i++
			}

			// Conversion flag: !r, !s or !a (Python f-string conversions)
			if i < len(content) && content[i] == '!' && i+1 < len(content) {
				c := content[i+1]
				if c == 'r' || c == 's' || c == 'a' {
					conversion = string(c)
					i += 2
				}
			}

			// Check for format specifier. Nested braces stay part of the
			// spec (dynamic widths like {x:>{w}}); the evaluator resolves
			// nested identifier fields at runtime.
			if i < len(content) && content[i] == ':' {
				i++ // skip :
				depth := 0
				for i < len(content) {
					c := content[i]
					if c == '{' {
						depth++
					} else if c == '}' {
						if depth == 0 {
							break
						}
						depth--
					}
					formatSpec.WriteByte(c)
					i++
				}
			}

			if i < len(content) {
				i++ // skip }
			}

			// Parse the expression
			exprText := exprStr.String()
			debugText := ""
			if isFStringDebugSuffix(exprText) {
				// f"{x=}" debug form (Python 3.8): the source text through
				// the '=' (inner and trailing whitespace included) is echoed
				// verbatim before the value.
				debugText = exprText
				exprText = strings.TrimRight(strings.TrimSuffix(strings.TrimRight(exprText, " "), "="), " ")
			}
			if exprText != "" {
				// A field spanning lines reads as if parenthesised, as in
				// Python, and so does a top-level tuple: f"{1, 2}".
				if topComma || strings.ContainsAny(exprText, "\n\r") {
					exprText = "(" + exprText + ")"
				}
				expr := parseExpressionString(exprText)
				if expr != nil {
					expressions = append(expressions, expr)
					formatSpecs = append(formatSpecs, formatSpec.String())
					conversions = append(conversions, conversion)
					debugTexts = append(debugTexts, debugText)
				}
			}
		} else if content[i] == '{' && i+1 < len(content) && content[i+1] == '{' {
			// Escaped brace
			current.WriteByte('{')
			i += 2
		} else if content[i] == '}' && i+1 < len(content) && content[i+1] == '}' {
			// Escaped brace
			current.WriteByte('}')
			i += 2
		} else if !raw && content[i] == '\\' && i+1 < len(content) {
			// Escape sequences (only for non-raw f-strings)
			i = lexer.AppendEscape(&current, content, i, false)
		} else {
			current.WriteByte(content[i])
			i++
		}
	}

	parts = append(parts, current.String())
	return parts, expressions, formatSpecs, conversions, debugTexts
}

// isFStringDebugSuffix reports whether the collected f-string expression
// text ends with the "=" debug marker: a trailing '=' that is not part of
// ==, <=, >=, != or :=.
func isFStringDebugSuffix(text string) bool {
	// Trailing whitespace after the '=' is allowed (f"{x = }").
	if !strings.HasSuffix(strings.TrimRight(text, " "), "=") {
		return false
	}
	switch {
	case strings.HasSuffix(text, "=="),
		strings.HasSuffix(text, "<="),
		strings.HasSuffix(text, ">="),
		strings.HasSuffix(text, "!="),
		strings.HasSuffix(text, ":="):
		return false
	}
	return true
}

func parseExpressionString(input string) ast.Expression {
	p := New(lexer.New(input))
	expr := p.parseExpression(LOWEST)
	return expr
}

// ParseExpressionString parses a standalone expression, for callers that
// evaluate text assembled at runtime (f-string nested format fields).
// Returns nil for invalid input.
func ParseExpressionString(input string) ast.Expression {
	return parseExpressionString(input)
}

func (p *Parser) parseBoolean() ast.Expression {
	if p.curTokenIs(token.TRUE) {
		return ast.BoolTrue
	}
	return ast.BoolFalse
}

func (p *Parser) parseNone() ast.Expression {
	return ast.NoneLiteral
}

// parseEllipsis reads the "..." literal as the identifier ast.EllipsisName,
// which evaluates to Ellipsis. A stub body
// "def f(): ..." still returns None, since the value of an expression
// statement is discarded.
func (p *Parser) parseEllipsis() ast.Expression {
	return ast.NewIdentifier(p.curToken, p.symbols, ast.EllipsisName)
}

// parseWalrusExpression parses an assignment expression (name := value) after
// the target has been parsed as the infix left operand. Only a simple name is
// a valid target, matching Python. The value is parsed at LOWEST so another
// := on the right nests (right-associative) and everything tighter binds
// inside the value.
func (p *Parser) parseWalrusExpression(left ast.Expression) ast.Expression {
	target, ok := left.(*ast.Identifier)
	if !ok {
		p.errors = append(p.errors, fmt.Sprintf("line %d: invalid target for walrus assignment (:=), expected a name", p.curToken.Line))
		return nil
	}
	p.nextToken() // move to the value expression
	value := p.parseExpression(LOWEST)
	if value == nil {
		return nil
	}
	return &ast.WalrusExpression{Target: target, Value: value}
}

func (p *Parser) parsePrefixExpression() ast.Expression {
	expression := &ast.PrefixExpression{
		Operator: ast.ParseOp(p.curToken.Literal),
	}
	if p.curTokenIs(token.PLUS) {
		expression.Operator = ast.OpPos // unary plus, not addition
	}
	// The operand must follow on the same line, outside brackets: z = -
	// at the end of a line is a syntax error, not -(the next line).
	if p.skippedNewline && p.parenDepth == 0 {
		p.errors = append(p.errors, fmt.Sprintf("line %d: expected an expression after '%s'", p.curToken.Line, p.curToken.Literal))
		return nil
	}
	// `not` is a low-precedence prefix operator, as in Python: its operand
	// swallows comparisons (not a == b is not (a == b)) but stops before
	// and/or. Arithmetic prefixes (-, ~) sit between * and **, so
	// -2 ** 2 is -(2 ** 2) while -2 * 3 is (-2) * 3.
	operandPrec := PRODUCT
	if expression.Operator == ast.OpNot {
		operandPrec = NOT_EXPR
	}
	p.nextToken()
	expression.Right = p.parseExpression(operandPrec)
	return expression
}

func (p *Parser) parseInfixExpression(left ast.Expression) ast.Expression {
	expression := &ast.InfixExpression{
		Operator: ast.ParseOp(p.curToken.Literal),
		Left:     left,
	}
	precedence := p.curPrecedence()
	currentOp := p.curToken.Literal
	p.nextToken()
	// ** is right-associative (2**3**2 is 2**(3**2)): parse its right
	// operand one level looser so a following ** binds to it, not to us.
	rightPrec := precedence
	if expression.Operator == ast.OpPow {
		rightPrec = precedence - 1
	}
	expression.Right = p.parseExpression(rightPrec)
	expression.SetIntFast()

	// Check for chained comparisons: a < b < c becomes a < b and b < c.
	// in/is comparisons chain too, as in Python: 1 in xs == flag is
	// (1 in xs) and (xs == flag).
	if isComparisonOp(currentOp) && p.peekIsComparisonToken() {
		// Build chained comparison
		comparisons := []*ast.InfixExpression{expression}

		for isComparisonOp(currentOp) && p.peekIsComparisonToken() {
			p.nextToken()
			nextOp := p.curToken.Literal
			nextComp := &ast.InfixExpression{
				Operator: ast.ParseOp(nextOp),
				Left:     expression.Right,
			}
			p.nextToken()
			nextComp.Right = p.parseExpression(precedence)
			nextComp.SetIntFast()
			comparisons = append(comparisons, nextComp)
			expression = nextComp
			currentOp = nextOp
		}

		if len(comparisons) > 1 {
			// Keep the chain as one node: Python evaluates each operand
			// at most once, and an (a<b) and (b<c) desugar would run b's
			// side effects twice.
			first := comparisons[0].Left
			links := make([]ast.ChainedLink, 0, len(comparisons))
			for _, c := range comparisons {
				links = append(links, ast.ChainedLink{Op: c.Operator, Operand: c.Right})
			}
			return &ast.ChainedComparison{First: first, Links: links}
		}
	}

	return expression
}

// peekIsComparisonToken reports whether the next token continues a
// comparison chain: the ordering/equality operators plus in/is forms.
func (p *Parser) peekIsComparisonToken() bool {
	switch p.peekToken.Type {
	case token.LT, token.GT, token.LTE, token.GTE, token.EQ, token.NOT_EQ,
		token.IN, token.NOT_IN, token.IS, token.IS_NOT:
		return true
	}
	return false
}

func isComparisonOp(op string) bool {
	switch op {
	case "<", ">", "<=", ">=", "==", "!=", "in", "not in", "is", "is not":
		return true
	}
	return false
}

func (p *Parser) parseGroupedExpression() ast.Expression {
	p.nextToken()

	// Check for empty tuple
	if p.curTokenIs(token.RPAREN) {
		return &ast.TupleLiteral{Elements: nil}
	}
	if p.curTokenIs(token.IDENT) && p.curToken.Literal == "yield" {
		p.errors = append(p.errors, fmt.Sprintf("line %d: yield inside an expression is not supported (use it as a statement, or as the whole value of an assignment: x = yield v)", p.curToken.Line))
		return nil
	}

	// A leading *iterable makes this a tuple display: (*t,), (*a, *b).
	startedWithStar := p.curTokenIs(token.ASTERISK)
	var firstExp ast.Expression
	if startedWithStar {
		p.nextToken()
		firstExp = &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST_PRECEDENCE)}
	} else {
		firstExp = p.parseExpression(LOWEST_PRECEDENCE)
	}

	// Check if this is a generator expression (similar to list comprehension)
	if !startedWithStar && p.peekTokenIs(token.FOR) {
		return p.parseGeneratorExpression(firstExp)
	}

	if startedWithStar && !p.peekTokenIs(token.COMMA) {
		p.errors = append(p.errors, fmt.Sprintf("line %d: cannot use starred expression here", p.curToken.Line))
		return nil
	}

	// Check if this is a tuple (has comma)
	if p.peekTokenIs(token.COMMA) {
		elements := make([]ast.Expression, 1, 4)
		elements[0] = firstExp

		for p.peekTokenIs(token.COMMA) {
			p.nextToken() // consume comma
			if p.peekTokenIs(token.RPAREN) {
				// Trailing comma case
				break
			}
			p.nextToken()
			if p.curTokenIs(token.ASTERISK) {
				p.nextToken()
				elements = append(elements, &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST_PRECEDENCE)})
				continue
			}
			elements = append(elements, p.parseExpression(LOWEST_PRECEDENCE))
		}

		if !p.expectPeek(token.RPAREN) {
			return nil
		}

		return &ast.TupleLiteral{Elements: elements}
	}

	// Regular grouped expression
	if !p.expectPeek(token.RPAREN) {
		return nil
	}
	return firstExp
}

func (p *Parser) parseCallExpression(function ast.Expression) ast.Expression {
	exp := &ast.CallExpression{Function: function}
	var unpackAt []int
	var kwOrder []string
	args, keywords, argsUnpack, kwargsUnpack := p.parseCallArguments(&unpackAt, &kwOrder)
	exp.Arguments = args
	exp.SetOverflow(keywords, argsUnpack, kwargsUnpack)
	exp.SetKeywordOrder(kwOrder)
	exp.SetArgsUnpackAt(unpackAt, len(args))
	if id, ok := function.(*ast.Identifier); ok && id.Value() != "join" {
		eagerGenexpArg(id.Value(), args, exp.HasOverflow())
	}
	return exp
}

// parseCallArguments parses a call's argument list. unpackAt receives, for each
// *unpack, the count of positional arguments written before it, and kwOrder
// the keyword names in the order written.
func (p *Parser) parseCallArguments(unpackAt *[]int, kwOrder *[]string) ([]ast.Expression, map[string]ast.Expression, []ast.Expression, ast.Expression) {
	var args []ast.Expression
	var keywords map[string]ast.Expression
	var argsUnpack []ast.Expression
	var kwargsUnpack ast.Expression

	if p.peekTokenIs(token.RPAREN) {
		p.nextToken()
		return args, keywords, nil, nil
	}

	p.nextToken()

	for {
		// Check for **kwargs unpacking
		if p.curTokenIs(token.POW) {
			p.nextToken() // move to expression
			kwargsUnpack = p.parseExpression(LOWEST)
			if p.peekTokenIs(token.COMMA) {
				p.nextToken() // consume comma
				if p.peekTokenIs(token.RPAREN) {
					break
				}
				p.nextToken()
				continue
			}
			break
		}

		// Check for *args unpacking
		if p.curTokenIs(token.ASTERISK) {
			if len(keywords) > 0 {
				msg := fmt.Sprintf("line %d: positional argument follows keyword argument", p.curToken.Line)
				p.errors = append(p.errors, msg)
				return nil, nil, nil, nil
			}
			p.nextToken() // move to expression
			*unpackAt = append(*unpackAt, len(args))
			argsUnpack = append(argsUnpack, p.parseExpression(LOWEST))
			if p.peekTokenIs(token.COMMA) {
				p.nextToken() // consume comma
				if p.peekTokenIs(token.RPAREN) {
					break
				}
				p.nextToken()
				continue
			}
			break
		}

		// Check for keyword argument: name=value
		if p.curTokenIs(token.IDENT) && p.peekTokenIs(token.ASSIGN) {
			key := p.curToken.Literal
			if keywords == nil {
				keywords = make(map[string]ast.Expression, 2)
			}
			if _, exists := keywords[key]; exists {
				msg := fmt.Sprintf("line %d: keyword argument repeated: %s", p.curToken.Line, key)
				p.errors = append(p.errors, msg)
				return nil, nil, nil, nil
			}
			p.nextToken() // consume name
			p.nextToken() // consume =
			value := p.parseExpression(LOWEST)
			keywords[key] = value
			*kwOrder = append(*kwOrder, key)
		} else {
			// Positional argument
			if len(keywords) > 0 {
				msg := fmt.Sprintf("line %d: positional argument follows keyword argument", p.curToken.Line)
				p.errors = append(p.errors, msg)
				return nil, nil, nil, nil
			}

			expr := p.parseExpression(LOWEST)

			// Check for generator expression (for function arguments without parens)
			if p.peekTokenIs(token.FOR) {
				// This is a generator expression like: func(x for x in list)
				// parseGeneratorExpressionInCall expects to consume the end token (RPAREN)
				genExpr := p.parseGeneratorExpressionInCall(expr, token.RPAREN)
				if genExpr != nil {
					args = append(args, genExpr)
					return args, keywords, argsUnpack, kwargsUnpack
				}
			}

			args = append(args, expr)
		}

		if p.peekTokenIs(token.COMMA) {
			p.nextToken()
			if p.peekTokenIs(token.RPAREN) {
				break
			}
			p.nextToken()
			continue
		}
		break
	}

	if !p.expectPeek(token.RPAREN) {
		return nil, nil, nil, nil
	}

	return args, keywords, argsUnpack, kwargsUnpack
}

func (p *Parser) parseIfStatement() *ast.IfStatement {
	stmt := &ast.IfStatement{Token: p.nodeLine()}

	p.nextToken()
	stmt.Condition = p.parseExpression(LOWEST_PRECEDENCE)

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Consequence = p.parseBlockStatement()

	// Parse elif clauses
	for p.peekTokenIs(token.ELIF) {
		if stmt.ElifClauses == nil {
			stmt.ElifClauses = make([]*ast.ElifClause, 0, 2)
		}
		p.nextToken() // consume elif
		elifClause := &ast.ElifClause{Token: p.nodeLine()}

		p.nextToken()
		elifClause.Condition = p.parseExpression(LOWEST_PRECEDENCE)

		if !p.expectPeek(token.COLON) {
			return nil
		}

		elifClause.Consequence = p.parseBlockStatement()
		stmt.ElifClauses = append(stmt.ElifClauses, elifClause)
	}

	// Parse else clause
	if p.peekTokenIs(token.ELSE) {
		p.nextToken()
		if !p.expectPeek(token.COLON) {
			return nil
		}
		stmt.Alternative = p.parseBlockStatement()
	}

	return stmt
}

func (p *Parser) parseWhileStatement() *ast.WhileStatement {
	stmt := &ast.WhileStatement{Token: p.nodeLine()}

	p.nextToken()
	stmt.Condition = p.parseExpression(LOWEST_PRECEDENCE)

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Body = p.parseBlockStatement()

	if p.peekTokenIs(token.ELSE) {
		p.nextToken()
		if !p.expectPeek(token.COLON) {
			return nil
		}
		stmt.Else = p.parseBlockStatement()
	}

	return stmt
}

func (p *Parser) parseBlockStatement() *ast.BlockStatement {
	block := &ast.BlockStatement{Token: p.nodeLine(), Statements: make([]ast.Statement, 0, 2)}

	// Check for single-line block (statement on same line after colon)
	// e.g., "if True: x = 1" or "if True: return x"
	if !p.peekTokenIs(token.NEWLINE) && !p.peekTokenIs(token.INDENT) && !p.peekTokenIs(token.EOF) {
		p.nextToken()
		stmt := p.parseStatement()
		if stmt != nil {
			block.Statements = append(block.Statements, stmt)
		}
		// "if c: a; b" — every ;-separated statement on the line belongs to
		// the block, as in Python's simple_stmt list. (nextToken swallows the
		// separators, so skippedSemi records that a ';' joined the next one.)
		for p.skippedSemi && !p.peekTokenIs(token.EOF) && !p.peekTokenIs(token.DEDENT) {
			p.nextToken()
			if next := p.parseStatement(); next != nil {
				block.Statements = append(block.Statements, next)
			}
		}
		return block
	}

	if !p.expectPeek(token.INDENT) {
		return nil
	}

	p.nextToken()

	for !p.curTokenIs(token.DEDENT) && !p.curTokenIs(token.EOF) {
		if p.curTokenIs(token.INDENT) {
			p.unexpectedIndent()
			// Skip the deeper lines (the error stops the run) up to their
			// own DEDENT, which must not end this block.
			depth := 1
			for depth > 0 && !p.curTokenIs(token.EOF) {
				p.nextToken()
				switch {
				case p.curTokenIs(token.INDENT):
					depth++
				case p.curTokenIs(token.DEDENT):
					depth--
				}
			}
			p.nextToken()
			continue
		}
		if p.curTokenIs(token.NEWLINE) || p.curTokenIs(token.SEMICOLON) {
			p.nextToken()
			continue
		}
		stmt := p.parseStatement()
		if stmt != nil {
			block.Statements = append(block.Statements, stmt)
		}
		p.nextToken()
	}

	return block
}

// markNestedFunc flags the current function (if any) as containing a nested
// function, lambda, or class — which means its call env cannot be reused.
func (p *Parser) markNestedFunc() {
	if len(p.nestedFuncStack) > 0 {
		p.nestedFuncStack[len(p.nestedFuncStack)-1] = true
	}
}

// pushFuncBody starts tracking a function or lambda body for nested
// functions and generator expressions.
func (p *Parser) pushFuncBody() {
	p.nestedFuncStack = append(p.nestedFuncStack, false)
	p.genexpBase = append(p.genexpBase, len(p.genexps))
}

// popFuncBody ends tracking the innermost body and reports whether it
// contains a nested function, or a generator expression that stayed lazy:
// both can outlive the call, so its scope must not be reused by the next.
func (p *Parser) popFuncBody() bool {
	n := len(p.nestedFuncStack) - 1
	nested := p.nestedFuncStack[n]
	p.nestedFuncStack = p.nestedFuncStack[:n]
	base := p.genexpBase[n]
	p.genexpBase = p.genexpBase[:n]
	for _, g := range p.genexps[base:] {
		if g.Generator {
			nested = true
		}
	}
	clear(p.genexps[base:])
	p.genexps = p.genexps[:base]
	return nested
}

func (p *Parser) parseFunctionStatement() *ast.FunctionStatement {
	stmt := &ast.FunctionStatement{Token: p.nodeLine()}

	// Mark parent function as containing a nested func
	p.markNestedFunc()

	// Push tracking flag for this function's body
	p.pushFuncBody()
	defer func() {
		hasNested := p.popFuncBody()
		if stmt.Function != nil {
			stmt.Function.HasNestedFunc = hasNested
		}
	}()

	if !p.expectPeek(token.IDENT) {
		return nil
	}

	stmt.Name = p.ident(p.curToken.Literal)
	p.scopes = append(p.scopes, p.curToken.Literal)
	defer func() { p.scopes = p.scopes[:len(p.scopes)-1] }()

	if !p.expectPeek(token.LPAREN) {
		return nil
	}

	stmt.Function = &ast.FunctionLiteral{}
	params, defaults, variadic, kwargs, keywordOnlyStart, posOnly := p.parseFunctionParameters()
	stmt.Function.Parameters = params
	stmt.Function.SetFuncOverflow(defaults, variadic, kwargs, keywordOnlyStart)
	stmt.Function.SetPositionalOnly(posOnly)

	// Optional return annotation: def f(...) -> int — parsed and discarded.
	if p.peekTokenIs(token.MINUS) {
		p.nextToken() // consume -
		if !p.expectPeek(token.GT) {
			return nil
		}
		p.nextToken() // move to the annotation expression
		if p.parseExpression(LOWEST) == nil {
			return nil
		}
	}

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Function.Body = p.parseBlockStatement()

	if stmt.Function.Body != nil {
		ast.AnalyzeFunctionLocals(stmt.Function)
	}

	return stmt
}

// errMultipleBases is the error for a class naming bases beyond one (or a
// str, int or float mixin and an enum base).
const errMultipleBases = "multiple inheritance is not supported: a class has one base class, or a str, int or float mixin and an Enum base, as in class Color(str, Enum)"

func isEnumMixinName(name string) bool {
	return name == "str" || name == "int" || name == "float"
}

func (p *Parser) parseClassStatement() *ast.ClassStatement {
	stmt := &ast.ClassStatement{Token: p.nodeLine()}

	p.markNestedFunc() // class body contains __init__ etc., mark parent

	if !p.expectPeek(token.IDENT) {
		return nil
	}

	stmt.Name = p.ident(p.curToken.Literal)
	p.scopes = append(p.scopes, p.curToken.Literal)
	defer func() { p.scopes = p.scopes[:len(p.scopes)-1] }()

	// Check for optional base class: class Name(BaseClass):
	// BaseClass can be a dotted name like html.parser.HTMLParser
	if p.peekTokenIs(token.LPAREN) {
		p.nextToken() // consume (
		p.nextToken() // move to base class expression
		stmt.BaseClass = p.parseExpression(LOWEST)
		bad := false
		// class Color(str, Enum): a builtin str, int or float mixin
		// before the base, the one form of two bases accepted (the
		// evaluator checks the base is an enum).
		if mixin, ok := stmt.BaseClass.(*ast.Identifier); ok && p.peekTokenIs(token.COMMA) && isEnumMixinName(mixin.Value()) {
			p.nextToken() // consume ,
			p.nextToken() // move to the base
			stmt.Mixin = mixin.Value()
			stmt.BaseClass = p.parseExpression(LOWEST)
			base, ok := stmt.BaseClass.(*ast.Identifier)
			bad = ok && isEnumMixinName(base.Value())
		}
		if (bad || p.peekTokenIs(token.COMMA)) && p.tooDeep == "" {
			p.errors = append(p.errors, fmt.Sprintf("line %d: %s", p.curToken.Line, errMultipleBases))
			// Skip the other bases so this is the only error reported.
			for !p.peekTokenIs(token.RPAREN) && !p.peekTokenIs(token.EOF) && !p.peekTokenIs(token.NEWLINE) {
				p.nextToken()
			}
		}
		if !p.expectPeek(token.RPAREN) {
			return nil
		}
	}

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Body = p.parseBlockStatement()

	return stmt
}

func (p *Parser) parseFunctionParameters() ([]*ast.Identifier, map[string]ast.Expression, *ast.Identifier, *ast.Identifier, int, int) {
	var identifiers []*ast.Identifier
	var defaults map[string]ast.Expression
	var variadic *ast.Identifier
	var kwargs *ast.Identifier
	keywordOnlyStart := -1
	posOnly := 0
	slashSeen := false

	if p.peekTokenIs(token.RPAREN) {
		p.nextToken()
		return identifiers, defaults, nil, nil, keywordOnlyStart, posOnly
	}

	p.nextToken()

	for {
		if p.curTokenIs(token.ASTERISK) {
			if keywordOnlyStart == -1 {
				keywordOnlyStart = len(identifiers)
			}

			if p.peekTokenIs(token.IDENT) {
				p.nextToken()
				variadic = p.ident(p.curToken.Literal)
				if p.peekTokenIs(token.COLON) {
					if !p.skipAnnotation() {
						return nil, nil, nil, nil, keywordOnlyStart, posOnly
					}
				}
			} else if p.peekTokenIs(token.COMMA) {
				// Bare * marks following parameters as keyword-only.
			} else {
				if !p.expectPeek(token.IDENT) {
					return nil, nil, nil, nil, keywordOnlyStart, posOnly
				}
			}
		} else if p.curTokenIs(token.POW) {
			if !p.expectPeek(token.IDENT) {
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			kwargs = p.ident(p.curToken.Literal)
			if p.peekTokenIs(token.COLON) {
				if !p.skipAnnotation() {
					return nil, nil, nil, nil, keywordOnlyStart, posOnly
				}
			}
			if p.peekTokenIs(token.COMMA) {
				p.nextToken()
			}
			if !p.expectPeek(token.RPAREN) {
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
		} else if p.curTokenIs(token.SLASH) {
			// Positional-only marker (def f(a, /, b)): every parameter before
			// the slash is positional-only. Python allows the marker at most
			// once, and only before *.
			if slashSeen {
				p.errors = append(p.errors, fmt.Sprintf("line %d: '/' may appear at most once in a parameter list", p.curToken.Line))
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			if keywordOnlyStart != -1 {
				p.errors = append(p.errors, fmt.Sprintf("line %d: '/' must precede '*' in a parameter list", p.curToken.Line))
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			slashSeen = true
			posOnly = len(identifiers)
		} else {
			ident := p.ident(p.curToken.Literal)
			identifiers = append(identifiers, ident)

			// Optional type annotation: def f(a: int) — parsed and discarded.
			if p.peekTokenIs(token.COLON) {
				if !p.skipAnnotation() {
					return nil, nil, nil, nil, keywordOnlyStart, posOnly
				}
			}

			// Check for default value
			if p.peekTokenIs(token.ASSIGN) {
				if defaults == nil {
					defaults = make(map[string]ast.Expression, 2)
				}
				p.nextToken() // consume =
				p.nextToken()
				defaults[ident.Value()] = p.parseExpression(LOWEST)
			}
		}

		if p.peekTokenIs(token.COMMA) {
			p.nextToken()
			if p.peekTokenIs(token.RPAREN) {
				p.nextToken()
				return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
			}
			p.nextToken()
			continue
		}

		if !p.expectPeek(token.RPAREN) {
			return nil, nil, nil, nil, keywordOnlyStart, posOnly
		}
		return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
	}
}

// skipAnnotation consumes a parameter annotation ("a: int"), evaluating
// nothing. Annotations are parsed as expressions purely so any valid type
// expression (dict[str, int], int | None, "ForwardRef") is accepted and
// discarded, matching Python's runtime treatment of them as inert metadata.
// The caller has verified peekTokenIs(token.COLON); on entry the current
// token is the parameter name.
func (p *Parser) skipAnnotation() bool {
	p.nextToken() // consume :
	p.nextToken() // move to the annotation expression
	return p.parseExpression(LOWEST) != nil
}

// parseForTarget parses one for-loop target: a name, a nested group, or a
// starred name (for a, *rest in ...) that collects the surplus into a list.
func (p *Parser) parseForTarget() ast.Expression {
	if p.curTokenIs(token.ASTERISK) {
		tok := p.nodeLine()
		p.nextToken()
		inner := p.parseExpression(EQUALS)
		if inner == nil {
			return nil
		}
		return &ast.StarredElement{Token: tok, Value: inner}
	}
	return p.parseExpression(EQUALS)
}

func (p *Parser) parseForStatement() *ast.ForStatement {
	stmt := &ast.ForStatement{Token: p.nodeLine()}

	p.nextToken() // move to first variable

	// Parse the variable list (can be single or multiple separated by commas)
	stmt.Variables = make([]ast.Expression, 0, 2)
	stmt.Variables = append(stmt.Variables, p.parseForTarget())

	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		if p.peekTokenIs(token.IN) {
			// trailing comma: for a, in ... unpacks a one-item sequence
			stmt.Variables = []ast.Expression{&ast.TupleLiteral{Elements: stmt.Variables}}
			break
		}
		p.nextToken() // move to next expression
		stmt.Variables = append(stmt.Variables, p.parseForTarget())
	}

	// for a, *rest in ...: keep the flat-target loop path star-free by
	// presenting the whole target list as one nested group.
	for _, v := range stmt.Variables {
		if _, starred := v.(*ast.StarredElement); starred {
			stmt.Variables = []ast.Expression{&ast.TupleLiteral{Elements: stmt.Variables}}
			break
		}
	}

	if !p.expectPeek(token.IN) {
		return nil
	}

	p.nextToken()
	stmt.Iterable = p.parseExpression(LOWEST)

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Body = p.parseBlockStatement()

	if p.peekTokenIs(token.ELSE) {
		p.nextToken()
		if !p.expectPeek(token.COLON) {
			return nil
		}
		stmt.Else = p.parseBlockStatement()
	}

	return stmt
}

func (p *Parser) parseListLiteral() ast.Expression {
	list := &ast.ListLiteral{}

	// Check for empty list
	if p.peekTokenIs(token.RBRACKET) {
		p.nextToken()
		return list
	}

	p.nextToken()
	var firstExpr ast.Expression
	if p.curTokenIs(token.ASTERISK) {
		p.nextToken()
		firstExpr = &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST)}
	} else {
		firstExpr = p.parseExpression(LOWEST)
	}

	// Check if this is a list comprehension
	if p.peekTokenIs(token.FOR) {
		return p.parseListComprehension(firstExpr)
	}

	// Regular list literal
	elements := make([]ast.Expression, 1, 4)
	elements[0] = firstExpr

	for p.peekTokenIs(token.COMMA) {
		p.nextToken()
		if p.peekTokenIs(token.RBRACKET) {
			break
		}
		p.nextToken()
		if p.curTokenIs(token.ASTERISK) {
			p.nextToken()
			elements = append(elements, &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST)})
			continue
		}
		elements = append(elements, p.parseExpression(LOWEST))
	}

	if !p.expectPeek(token.RBRACKET) {
		return nil
	}

	list.Elements = elements
	return list
}

func (p *Parser) parseListComprehension(expr ast.Expression) ast.Expression {
	return p.parseComprehensionCore(expr, token.RBRACKET)
}

// parseGeneratorExpression parses generator expressions like (x for x in list).
func (p *Parser) parseGeneratorExpression(expr ast.Expression) ast.Expression {
	return p.parseGeneratorCore(expr, token.RPAREN)
}

// parseGeneratorExpressionInCall parses generator expressions in function calls
// like: func(x for x in list) - without surrounding parens
func (p *Parser) parseGeneratorExpressionInCall(expr ast.Expression, end token.TokenType) ast.Expression {
	return p.parseGeneratorCore(expr, end)
}

// parseGeneratorCore parses a generator expression: a comprehension marked to
// run lazily. Its generator keeps the enclosing scope alive after the
// enclosing call returns, so unless the call it is passed to makes it eager
// (eagerGenexpArg), its function counts as containing a nested function.
func (p *Parser) parseGeneratorCore(expr ast.Expression, end token.TokenType) ast.Expression {
	comp, ok := p.parseComprehensionCore(expr, end).(*ast.ListComprehension)
	if !ok || comp == nil {
		return nil
	}
	comp.Generator = true
	if len(p.nestedFuncStack) > 0 {
		p.genexps = append(p.genexps, comp)
	}
	return comp
}

// eagerConsumers are the builtins that take the whole of their one argument.
// A generator expression passed as their only argument is built as a list
// instead: they consume every element anyway, and a list comprehension is
// several times cheaper per element than resuming a generator. A script that
// rebinds one of these names receives a list rather than a generator.
var eagerConsumers = map[string]bool{
	"sum": true, "min": true, "max": true, "sorted": true, "list": true,
	"tuple": true, "set": true, "frozenset": true, "dict": true,
}

// eagerGenexpArg turns a generator expression that is the only argument of
// one of eagerConsumers, or of a .join method call, into a list
// comprehension. The decision is made from the syntax alone.
func eagerGenexpArg(callee string, args []ast.Expression, overflow bool) {
	if len(args) != 1 || overflow {
		return
	}
	if comp, ok := args[0].(*ast.ListComprehension); ok && comp.Generator && (callee == "join" || eagerConsumers[callee]) {
		comp.Generator = false
	}
}

// parseAdditionalClauses parses zero or more additional `for var in iter [if cond]` clauses
// parseComprehensionCondition parses the condition of a comprehension
// clause: one or more `if` expressions chained with `and` (Python allows
// multiple if clauses; `if a if b` means `if a and b`).
func (p *Parser) parseComprehensionCondition() ast.Expression {
	var cond ast.Expression
	for p.peekTokenIs(token.IF) {
		p.nextToken() // consume IF
		p.nextToken() // move to the condition expression
		next := p.parseExpression(CONDITIONAL)
		if next == nil {
			return nil
		}
		if cond == nil {
			cond = next
		} else {
			cond = &ast.InfixExpression{Operator: ast.OpAnd, Left: cond, Right: next}
		}
	}
	return cond
}

func (p *Parser) parseAdditionalClauses() []ast.ComprehensionClause {
	var clauses []ast.ComprehensionClause
	for p.peekTokenIs(token.FOR) {
		p.nextToken() // consume FOR
		p.nextToken() // move to variable
		vars := make([]ast.Expression, 1, 2)
		vars[0] = p.parseForTarget()
		for p.peekTokenIs(token.COMMA) {
			p.nextToken()
			if p.peekTokenIs(token.IN) {
				vars = []ast.Expression{&ast.TupleLiteral{Elements: vars}}
				break
			}
			p.nextToken()
			vars = append(vars, p.parseForTarget())
		}
		for _, v := range vars {
			if _, isStar := v.(*ast.StarredElement); isStar {
				vars = []ast.Expression{&ast.TupleLiteral{Elements: vars}}
				break
			}
		}
		if !p.expectPeek(token.IN) {
			return nil
		}
		p.nextToken()
		iter := p.parseExpression(CONDITIONAL)
		cond := p.parseComprehensionCondition()
		clauses = append(clauses, ast.ComprehensionClause{Variables: vars, Iterable: iter, Condition: cond})
	}
	return clauses
}

// parseComprehensionCore is the unified implementation for list comprehensions and generator expressions
func (p *Parser) parseComprehensionCore(expr ast.Expression, endToken token.TokenType) ast.Expression {
	comp := &ast.ListComprehension{
		Expression: expr,
	}

	if !p.expectPeek(token.FOR) {
		return nil
	}

	p.nextToken()
	comp.Variables = make([]ast.Expression, 1, 2)
	comp.Variables[0] = p.parseForTarget()
	for p.peekTokenIs(token.COMMA) {
		p.nextToken()
		if p.peekTokenIs(token.IN) {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
		p.nextToken()
		comp.Variables = append(comp.Variables, p.parseForTarget())
	}
	// [x for *a, x in ...]: present a starred target list as one group,
	// as a for statement does.
	for _, v := range comp.Variables {
		if _, starred := v.(*ast.StarredElement); starred {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
	}

	if !p.expectPeek(token.IN) {
		return nil
	}
	p.nextToken()
	comp.Iterable = p.parseExpression(CONDITIONAL)

	comp.Condition = p.parseComprehensionCondition()

	comp.AdditionalClauses = p.parseAdditionalClauses()

	if !p.expectPeek(endToken) {
		return nil
	}
	return comp
}

func (p *Parser) parseLambda() ast.Expression {
	p.markNestedFunc() // lambda is a nested func, mark parent

	lambda := &ast.Lambda{}

	// Track lambdas nested inside this one, as parseFunctionStatement does
	// for a def's body.
	p.pushFuncBody()
	defer func() {
		lambda.HasNestedFunc = p.popFuncBody()
	}()

	if !p.peekTokenIs(token.COLON) {
		params, defaults, variadic, kwargs, keywordOnlyStart, posOnly := p.parseLambdaParameters()
		lambda.Parameters = params
		lambda.SetFuncOverflow(defaults, variadic, kwargs, keywordOnlyStart)
		lambda.SetPositionalOnly(posOnly)
	}

	if !p.expectPeek(token.COLON) {
		return nil
	}

	p.nextToken()
	lambda.Body = p.parseExpression(LOWEST)

	if len(lambda.Parameters) > 0 || lambda.GetVariadic() != nil || lambda.GetKwargs() != nil {
		ast.AnalyzeLambdaLocals(lambda)
	}

	return lambda
}

func (p *Parser) parseLambdaParameters() ([]*ast.Identifier, map[string]ast.Expression, *ast.Identifier, *ast.Identifier, int, int) {
	var identifiers []*ast.Identifier
	var defaults map[string]ast.Expression
	var variadic *ast.Identifier
	var kwargs *ast.Identifier
	keywordOnlyStart := -1
	posOnly := 0
	slashSeen := false

	p.nextToken()

	if p.curTokenIs(token.COLON) {
		return identifiers, defaults, nil, nil, keywordOnlyStart, posOnly
	}

	for {
		if p.curTokenIs(token.ASTERISK) {
			if keywordOnlyStart == -1 {
				keywordOnlyStart = len(identifiers)
			}

			if p.peekTokenIs(token.IDENT) {
				p.nextToken()
				variadic = p.ident(p.curToken.Literal)
			} else if p.peekTokenIs(token.COMMA) {
				// Bare * marks following parameters as keyword-only.
			} else {
				if !p.expectPeek(token.IDENT) {
					return nil, nil, nil, nil, keywordOnlyStart, posOnly
				}
			}
		} else if p.curTokenIs(token.POW) {
			if !p.expectPeek(token.IDENT) {
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			kwargs = p.ident(p.curToken.Literal)
			if p.peekTokenIs(token.COMMA) {
				p.nextToken()
			}
			return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
		} else if p.curTokenIs(token.SLASH) {
			if slashSeen {
				p.errors = append(p.errors, fmt.Sprintf("line %d: '/' may appear at most once in a parameter list", p.curToken.Line))
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			if keywordOnlyStart != -1 {
				p.errors = append(p.errors, fmt.Sprintf("line %d: '/' must precede '*' in a parameter list", p.curToken.Line))
				return nil, nil, nil, nil, keywordOnlyStart, posOnly
			}
			slashSeen = true
			posOnly = len(identifiers)
		} else {
			ident := p.ident(p.curToken.Literal)
			identifiers = append(identifiers, ident)

			// Check for default value
			if p.peekTokenIs(token.ASSIGN) {
				if defaults == nil {
					defaults = make(map[string]ast.Expression, 2)
				}
				p.nextToken() // consume =
				p.nextToken()
				defaults[ident.Value()] = p.parseExpression(LOWEST)
			}
		}

		if p.peekTokenIs(token.COMMA) {
			p.nextToken()
			if p.curTokenIs(token.COLON) {
				return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
			}
			p.nextToken()
			continue
		}

		return identifiers, defaults, variadic, kwargs, keywordOnlyStart, posOnly
	}
}

func (p *Parser) skipWhitespace() {
	for p.peekTokenIs(token.NEWLINE) || p.peekTokenIs(token.INDENT) || p.peekTokenIs(token.DEDENT) {
		p.peekToken = p.l.NextToken()
	}
}

func (p *Parser) parseDictLiteral() ast.Expression {
	tok := p.nodeLine()
	dict := &ast.DictLiteral{}

	p.skipWhitespace()
	if p.peekTokenIs(token.RBRACE) {
		p.nextToken()
		return dict
	}

	p.nextToken()

	for {
		// Skip whitespace before key
		for p.curTokenIs(token.NEWLINE) || p.curTokenIs(token.INDENT) || p.curTokenIs(token.DEDENT) {
			p.nextToken()
		}

		if p.curTokenIs(token.RBRACE) {
			return dict
		}

		// {**mapping, ...} unpacks another mapping's pairs in place.
		if p.curTokenIs(token.POW) {
			p.nextToken()
			dict.Pairs = append(dict.Pairs, ast.DictPairLiteral{
				Key:   nil, // nil key: unpack Value's pairs
				Value: p.parseExpression(LOWEST),
			})
			p.skipWhitespace()
			if !p.peekTokenIs(token.COMMA) {
				break
			}
			p.nextToken()
			p.skipWhitespace()
			if p.peekTokenIs(token.RBRACE) {
				break
			}
			p.nextToken()
			continue
		}

		var first ast.Expression
		if p.curTokenIs(token.ASTERISK) {
			// {*iterable, ...}: a set literal with unpacking.
			p.nextToken()
			first = &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST)}
		} else {
			first = p.parseExpression(LOWEST)
		}

		// Peek past whitespace to determine dict vs set
		p.skipWhitespace()
		if p.peekTokenIs(token.FOR) {
			// Set comprehension: {expr for var in iterable}
			return p.parseSetComprehension(tok, first)
		}

		if p.peekTokenIs(token.COMMA) || p.peekTokenIs(token.RBRACE) {
			// Set literal: {expr, expr, ...} or {expr}
			return p.parseSetLiteralFrom(tok, first)
		}

		p.skipWhitespace()
		if !p.expectPeek(token.COLON) {
			return nil
		}

		p.nextToken()
		// Skip whitespace after colon
		for p.curTokenIs(token.NEWLINE) || p.curTokenIs(token.INDENT) || p.curTokenIs(token.DEDENT) {
			p.nextToken()
		}

		value := p.parseExpression(LOWEST)

		// Check for dict comprehension: {k: v for ...}
		if p.peekTokenIs(token.FOR) {
			return p.parseDictComprehension(tok, first, value)
		}

		dict.Pairs = append(dict.Pairs, ast.DictPairLiteral{
			Key:   first,
			Value: value,
		})

		p.skipWhitespace()
		if !p.peekTokenIs(token.COMMA) {
			break
		}
		p.nextToken()
		p.skipWhitespace()
		if p.peekTokenIs(token.RBRACE) {
			break
		}
		p.nextToken()
	}

	p.skipWhitespace()
	if !p.expectPeek(token.RBRACE) {
		return nil
	}

	return dict
}

func (p *Parser) parseDictComprehension(_ ast.LineInfo, keyExpr, valueExpr ast.Expression) ast.Expression {
	comp := &ast.DictComprehension{
		Key:   keyExpr,
		Value: valueExpr,
	}

	if !p.expectPeek(token.FOR) {
		return nil
	}

	p.nextToken()
	comp.Variables = make([]ast.Expression, 1, 2)
	comp.Variables[0] = p.parseForTarget()
	for p.peekTokenIs(token.COMMA) {
		p.nextToken()
		if p.peekTokenIs(token.IN) {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
		p.nextToken()
		comp.Variables = append(comp.Variables, p.parseForTarget())
	}
	// [x for *a, x in ...]: present a starred target list as one group,
	// as a for statement does.
	for _, v := range comp.Variables {
		if _, starred := v.(*ast.StarredElement); starred {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
	}

	if !p.expectPeek(token.IN) {
		return nil
	}
	p.nextToken()
	comp.Iterable = p.parseExpression(CONDITIONAL)

	comp.Condition = p.parseComprehensionCondition()

	comp.AdditionalClauses = p.parseAdditionalClauses()

	if !p.expectPeek(token.RBRACE) {
		return nil
	}
	return comp
}

func (p *Parser) parseSetComprehension(_ ast.LineInfo, expr ast.Expression) ast.Expression {
	comp := &ast.SetComprehension{
		Expression: expr,
	}

	if !p.expectPeek(token.FOR) {
		return nil
	}

	p.nextToken()
	comp.Variables = make([]ast.Expression, 1, 2)
	comp.Variables[0] = p.parseForTarget()
	for p.peekTokenIs(token.COMMA) {
		p.nextToken()
		if p.peekTokenIs(token.IN) {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
		p.nextToken()
		comp.Variables = append(comp.Variables, p.parseForTarget())
	}
	// [x for *a, x in ...]: present a starred target list as one group,
	// as a for statement does.
	for _, v := range comp.Variables {
		if _, starred := v.(*ast.StarredElement); starred {
			comp.Variables = []ast.Expression{&ast.TupleLiteral{Elements: comp.Variables}}
			break
		}
	}

	if !p.expectPeek(token.IN) {
		return nil
	}
	p.nextToken()
	comp.Iterable = p.parseExpression(CONDITIONAL)

	comp.Condition = p.parseComprehensionCondition()

	comp.AdditionalClauses = p.parseAdditionalClauses()

	if !p.expectPeek(token.RBRACE) {
		return nil
	}
	return comp
}

func (p *Parser) parseSetLiteralFrom(_ ast.LineInfo, first ast.Expression) ast.Expression {
	set := &ast.SetLiteral{Elements: make([]ast.Expression, 1, 4)}
	set.Elements[0] = first

	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		p.skipWhitespace()
		if p.peekTokenIs(token.RBRACE) {
			break
		}
		p.nextToken()
		for p.curTokenIs(token.NEWLINE) || p.curTokenIs(token.INDENT) || p.curTokenIs(token.DEDENT) {
			p.nextToken()
		}
		if p.curTokenIs(token.ASTERISK) {
			p.nextToken()
			set.Elements = append(set.Elements, &ast.StarredElement{Token: p.nodeLine(), Value: p.parseExpression(LOWEST)})
			continue
		}
		set.Elements = append(set.Elements, p.parseExpression(LOWEST))
	}

	p.skipWhitespace()
	if !p.expectPeek(token.RBRACE) {
		return nil
	}
	return set
}

func (p *Parser) parseTryStatement() *ast.TryStatement {
	stmt := &ast.TryStatement{Token: p.nodeLine()}
	if len(p.scopes) > 0 {
		stmt.Scope = p.scopes[len(p.scopes)-1]
	}

	if !p.expectPeek(token.COLON) {
		return nil
	}

	stmt.Body = p.parseBlockStatement()

	// Parse except clauses (can have multiple)
	for p.peekTokenIs(token.EXCEPT) {
		if stmt.ExceptClauses == nil {
			stmt.ExceptClauses = make([]*ast.ExceptClause, 0, 2)
		}
		p.nextToken() // consume except
		exceptClause := &ast.ExceptClause{Token: p.nodeLine()}

		// Support bare except, single exception types, dotted names, and tuples
		// like `except (TypeError, ValueError):`.
		if !p.peekTokenIs(token.COLON) {
			p.nextToken()
			exceptClause.ExceptType = p.parseExpression(LOWEST)
			if p.peekTokenIs(token.AS) {
				p.nextToken() // consume 'as'
				if p.expectPeek(token.IDENT) {
					exceptClause.ExceptVar = p.ident(p.curToken.Literal)
				}
			}
		}

		if !p.expectPeek(token.COLON) {
			return nil
		}
		exceptClause.Body = p.parseBlockStatement()
		stmt.ExceptClauses = append(stmt.ExceptClauses, exceptClause)
	}

	// Parse else clause (optional, runs only when no exception was raised)
	if p.peekTokenIs(token.ELSE) {
		p.nextToken()
		if !p.expectPeek(token.COLON) {
			return nil
		}
		stmt.Else = p.parseBlockStatement()
	}

	// Parse finally clause (optional)
	if p.peekTokenIs(token.FINALLY) {
		p.nextToken()
		if !p.expectPeek(token.COLON) {
			return nil
		}
		stmt.Finally = p.parseBlockStatement()
	}

	return stmt
}

func (p *Parser) parseRaiseStatement() *ast.RaiseStatement {
	stmt := &ast.RaiseStatement{Token: p.nodeLine()}

	if !p.peekTokenIs(token.NEWLINE) && !p.peekTokenIs(token.SEMICOLON) && !p.peekTokenIs(token.EOF) && !p.peekTokenIs(token.DEDENT) {
		p.nextToken()
		stmt.Message = p.parseExpression(LOWEST)
		// `raise X from cause`: the cause is parsed (and evaluated for its
		// effects); exception chaining itself is not modelled yet.
		if p.peekTokenIs(token.FROM) {
			p.nextToken() // consume from
			if !p.peekTokenIs(token.NEWLINE) && !p.peekTokenIs(token.EOF) && !p.peekTokenIs(token.DEDENT) {
				p.nextToken()
				stmt.Cause = p.parseExpression(LOWEST)
			}
		}
	}

	return stmt
}

func (p *Parser) parseGlobalStatement() *ast.GlobalStatement {
	stmt := &ast.GlobalStatement{Token: p.nodeLine()}
	stmt.Names = make([]*ast.Identifier, 0, 2)

	if !p.expectPeek(token.IDENT) {
		return nil
	}

	stmt.Names = append(stmt.Names, p.ident(p.curToken.Literal))

	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		stmt.Names = append(stmt.Names, p.ident(p.curToken.Literal))
	}

	return stmt
}

func (p *Parser) parseNonlocalStatement() *ast.NonlocalStatement {
	stmt := &ast.NonlocalStatement{Token: p.nodeLine()}
	stmt.Names = make([]*ast.Identifier, 0, 2)

	if !p.expectPeek(token.IDENT) {
		return nil
	}

	stmt.Names = append(stmt.Names, p.ident(p.curToken.Literal))

	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		stmt.Names = append(stmt.Names, p.ident(p.curToken.Literal))
	}

	return stmt
}

func (p *Parser) parseDecoratedStatement() ast.Statement {
	// Collect all decorator expressions
	var decorators []ast.Expression
	for p.curTokenIs(token.AT) {
		p.nextToken() // consume '@', move to decorator name
		dec := p.parseExpression(LOWEST)
		if dec == nil {
			return nil
		}
		decorators = append(decorators, dec)
		// nextToken is called by ParseProgram/parseBlockStatement after each statement,
		// but here we need to advance past the decorator line manually.
		// After parseExpression the curToken is the last token of the decorator.
		// The NEWLINE was already consumed by nextToken's skip logic, so peekToken
		// should be AT, DEF, or CLASS.
		p.nextToken()
	}
	switch p.curToken.Type {
	case token.DEF:
		stmt := p.parseFunctionStatement()
		if stmt != nil {
			stmt.SetDecorators(decorators)
		}
		return stmt
	case token.CLASS:
		stmt := p.parseClassStatement()
		if stmt != nil {
			stmt.SetDecorators(decorators)
		}
		return stmt
	default:
		p.errors = append(p.errors, fmt.Sprintf("line %d: expected def or class after decorator, got %s", p.curToken.Line, p.curToken.Type))
		return nil
	}
}

// parseWithStatement parses a with statement. Several context managers —
// with a() as x, b() as y: or the parenthesised with (a() as x, b() as y): —
// desugar to nested with statements, which is exactly Python's semantics:
// enter left to right, exit right to left, each __exit__ seeing (and able to
// suppress) what the inner ones let through.
func (p *Parser) parseWithStatement() *ast.WithStatement {
	tok := p.nodeLine()
	p.nextToken()
	var items []*ast.WithStatement
	if p.curTokenIs(token.LPAREN) && !p.peekTokenIs(token.RPAREN) {
		// A parenthesised item list, or a parenthesised expression that
		// starts the context expression: (a() as x, b()) vs (a or b).c().
		p.nextToken()
		first := p.parseWithItem(tok, p.parseExpression(LOWEST))
		if first == nil {
			return nil
		}
		items = append(items, first)
		grouped := first.Target != nil
		for p.peekTokenIs(token.COMMA) {
			p.nextToken() // consume comma
			grouped = true
			if p.peekTokenIs(token.RPAREN) {
				break // trailing comma
			}
			p.nextToken()
			item := p.parseWithItem(tok, p.parseExpression(LOWEST))
			if item == nil {
				return nil
			}
			items = append(items, item)
		}
		if !p.expectPeek(token.RPAREN) {
			return nil
		}
		if !grouped && !p.peekTokenIs(token.COLON) {
			// (expr) begins a longer context expression: continue it.
			items = items[:0]
			expr := p.parseExpressionFrom(first.ContextExpr, LOWEST)
			if expr == nil {
				return nil
			}
			items = append(items, p.parseWithItem(tok, expr))
		}
	} else {
		items = append(items, p.parseWithItem(tok, p.parseExpression(LOWEST)))
	}
	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		p.nextToken()
		items = append(items, p.parseWithItem(tok, p.parseExpression(LOWEST)))
	}
	for _, item := range items {
		if item == nil {
			return nil
		}
	}
	if !p.expectPeek(token.COLON) {
		return nil
	}
	body := p.parseBlockStatement()
	for i := len(items) - 1; i >= 0; i-- {
		items[i].Body = body
		body = &ast.BlockStatement{Token: tok, Statements: []ast.Statement{items[i]}}
	}
	return items[0]
}

// parseWithItem finishes one with item whose context expression has been
// parsed, reading an optional `as name`.
func (p *Parser) parseWithItem(tok ast.LineInfo, expr ast.Expression) *ast.WithStatement {
	if expr == nil {
		return nil
	}
	item := &ast.WithStatement{Token: tok, ContextExpr: expr}
	if p.peekTokenIs(token.AS) {
		p.nextToken() // consume 'as'
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		item.Target = p.ident(p.curToken.Literal)
	}
	return item
}

func (p *Parser) parseAssertStatement() *ast.AssertStatement {
	stmt := &ast.AssertStatement{Token: p.nodeLine()}
	p.nextToken()

	// Parse the condition expression
	stmt.Condition = p.parseExpression(LOWEST)

	// Check for optional message after comma
	if p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		p.nextToken() // move to the message expression
		stmt.Message = p.parseExpression(LOWEST)
	}

	return stmt
}

func (p *Parser) parseIndexExpression(left ast.Expression) ast.Expression {
	if p.curTokenIs(token.DOT) {
		// Method call or member access: obj.method() or obj.member
		// Allow keywords as attribute names (e.g., re.match, obj.class)
		p.nextToken()
		if p.curToken.Type != token.IDENT && !p.isKeyword(p.curToken.Type) {
			p.errors = append(p.errors, fmt.Sprintf("line %d: expected identifier after '.', got %s", p.curToken.Line, p.curToken.Type))
			return nil
		}
		methodName := p.ident(p.curToken.Literal)

		// Check if this is a method call (followed by parentheses)
		if p.peekTokenIs(token.LPAREN) {
			p.nextToken()
			methodCall := &ast.MethodCallExpression{
				Receiver: left,
				Method:   methodName,
			}
			var unpackAt []int
			var kwOrder []string
			args, keywords, argsUnpack, kwargsUnpack := p.parseCallArguments(&unpackAt, &kwOrder)
			methodCall.Arguments = args
			methodCall.SetOverflow(keywords, argsUnpack, kwargsUnpack)
			methodCall.SetKeywordOrder(kwOrder)
			methodCall.SetArgsUnpackAt(unpackAt, len(args))
			if methodName.Value() == "join" {
				eagerGenexpArg("join", args, methodCall.HasOverflow())
			}
			return methodCall
		}

		// Regular member access: obj.member
		exp := &ast.IndexExpression{Token: p.nodeLine(), Left: left, IsDotAccess: true}
		exp.Index = &ast.StringLiteral{Value: strings.Clone(p.curToken.Literal)}
		return exp
	}

	// Bracket access: obj[index] or obj[start:end]
	tok := p.nodeLine()
	p.nextToken()

	// Check for slice notation
	if p.curTokenIs(token.COLON) {
		// Slice with no start: [:end] or [:end:step]
		slice := &ast.SliceExpression{Left: left, Start: nil}
		if !p.peekTokenIs(token.RBRACKET) && !p.peekTokenIs(token.COLON) {
			p.nextToken()
			slice.End = p.parseExpression(LOWEST)
		}
		// Check for step parameter
		if p.peekTokenIs(token.COLON) {
			p.nextToken() // consume second colon
			if !p.peekTokenIs(token.RBRACKET) {
				p.nextToken()
				slice.SetStep(p.parseExpression(LOWEST))
			}
		}
		if !p.expectPeek(token.RBRACKET) {
			return nil
		}
		return slice
	}

	start := p.parseExpression(LOWEST)

	// Comma-separated subscripts parse as a tuple index. Real code uses this
	// for numpy-style a[i, j]; type annotations use it heavily
	// (dict[str, int], tuple[int, ...]). Annotations are never evaluated, but
	// they must parse.
	if p.peekTokenIs(token.COMMA) {
		elements := []ast.Expression{start}
		for p.peekTokenIs(token.COMMA) {
			p.nextToken() // consume comma
			if p.peekTokenIs(token.RBRACKET) {
				break // tolerate a trailing comma
			}
			p.nextToken() // move to the next subscript element
			elem := p.parseExpression(LOWEST)
			if elem == nil {
				return nil
			}
			elements = append(elements, elem)
		}
		if !p.expectPeek(token.RBRACKET) {
			return nil
		}
		return &ast.IndexExpression{Token: tok, Left: left, Index: &ast.TupleLiteral{Elements: elements}}
	}

	if p.peekTokenIs(token.COLON) {
		// Slice notation: [start:end] or [start:end:step]
		p.nextToken() // consume colon
		slice := &ast.SliceExpression{Left: left, Start: start}
		if !p.peekTokenIs(token.RBRACKET) && !p.peekTokenIs(token.COLON) {
			p.nextToken()
			slice.End = p.parseExpression(LOWEST)
		}
		// Check for step parameter
		if p.peekTokenIs(token.COLON) {
			p.nextToken() // consume second colon
			if !p.peekTokenIs(token.RBRACKET) {
				p.nextToken()
				slice.SetStep(p.parseExpression(LOWEST))
			}
		}
		if !p.expectPeek(token.RBRACKET) {
			return nil
		}
		return slice
	}

	// Regular index: [index]
	exp := &ast.IndexExpression{Token: tok, Left: left, Index: start}
	if !p.expectPeek(token.RBRACKET) {
		return nil
	}
	return exp
}

func (p *Parser) parseMatchStatement() *ast.MatchStatement {
	stmt := &ast.MatchStatement{Token: p.nodeLine()}

	p.nextToken()
	stmt.Subject = p.parseTuplePackingTail(stmt.Token, p.parseExpression(LOWEST_PRECEDENCE))
	return p.parseMatchCases(stmt)
}

// matchSubjectFrom recognises `match (a, b)` and `match [a, b]`, which parse
// as a call or subscript of the name match, and returns the subject they
// spell; nil for anything else.
func matchSubjectFrom(expr ast.Expression) ast.Expression {
	switch e := expr.(type) {
	case *ast.CallExpression:
		if id, ok := e.Function.(*ast.Identifier); ok && id.Value() == "match" && !e.HasOverflow() {
			if len(e.Arguments) == 1 {
				return e.Arguments[0]
			}
			return &ast.TupleLiteral{Elements: e.Arguments}
		}
	case *ast.IndexExpression:
		if id, ok := e.Left.(*ast.Identifier); ok && id.Value() == "match" && !e.IsDotAccess {
			if t, ok := e.Index.(*ast.TupleLiteral); ok {
				return &ast.ListLiteral{Elements: t.Elements}
			}
			return &ast.ListLiteral{Elements: []ast.Expression{e.Index}}
		}
	}
	return nil
}

// parseMatchCases parses a match statement's colon and case clauses once
// its subject has been parsed.
func (p *Parser) parseMatchCases(stmt *ast.MatchStatement) *ast.MatchStatement {
	if !p.expectPeek(token.COLON) {
		return nil
	}

	// Expect INDENT (parseBlockStatement-style, which handles NEWLINE internally via expectPeek)
	if !p.expectPeek(token.INDENT) {
		return nil
	}

	p.nextToken()

	// Parse case clauses
	for p.curTokenIs(token.IDENT) && p.curToken.Literal == "case" {
		if stmt.Cases == nil {
			stmt.Cases = make([]*ast.CaseClause, 0, 2)
		}
		caseClause := p.parseCaseClause()
		if caseClause == nil {
			return nil
		}
		stmt.Cases = append(stmt.Cases, caseClause)
		p.nextToken()
	}

	if len(stmt.Cases) == 0 {
		p.errors = append(p.errors, "match statement must have at least one case clause")
		return nil
	}

	// Current token should be DEDENT
	if !p.curTokenIs(token.DEDENT) {
		p.errors = append(p.errors, "expected DEDENT after match cases")
		return nil
	}

	return stmt
}

func (p *Parser) parseCaseClause() *ast.CaseClause {
	clause := &ast.CaseClause{Token: p.nodeLine()}

	p.nextToken()
	// Parse pattern - stop before 'if' (guard) or 'as' (capture) or ':'
	clause.Pattern = p.parseCasePattern()

	// Check for 'as' capture variable
	if p.peekTokenIs(token.AS) {
		p.nextToken() // consume 'as'
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		clause.CaptureAs = p.ident(p.curToken.Literal)
	}

	// Check for guard condition (if clause)
	if p.peekTokenIs(token.IF) {
		p.nextToken() // consume 'if'
		p.nextToken()
		clause.Guard = p.parseExpression(LOWEST_PRECEDENCE)
	}

	if !p.expectPeek(token.COLON) {
		return nil
	}

	clause.Body = p.parseBlockStatement()

	return clause
}

// parseCasePattern parses a case clause's pattern, following Python's
// pattern grammar: an open sequence (case a, *rest:) becomes a tuple
// pattern; or-patterns, "as" captures, groups, sequences, mappings and class
// patterns nest at any depth. Patterns are built from the expression nodes
// the matcher walks: literals, names (captures), dotted names (values),
// list/tuple/dict literals, calls (class patterns), OrPattern and AsPattern.
// It leaves the current token on the pattern's last token.
func (p *Parser) parseCasePattern() ast.Expression {
	first := p.parseMaybeStarPattern()
	if !p.peekTokenIs(token.COMMA) {
		return first
	}
	elements := []ast.Expression{first}
	for p.peekTokenIs(token.COMMA) {
		p.nextToken() // consume comma
		if p.peekTokenIs(token.COLON) || p.peekTokenIs(token.IF) {
			break // trailing comma
		}
		p.nextToken()
		elements = append(elements, p.parseMaybeStarPattern())
	}
	return &ast.TupleLiteral{Elements: elements}
}

// parseMaybeStarPattern parses *name (a sequence's rest) or a pattern.
func (p *Parser) parseMaybeStarPattern() ast.Expression {
	if p.curTokenIs(token.ASTERISK) {
		tok := p.nodeLine()
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		return &ast.StarredElement{Token: tok, Value: p.ident(p.curToken.Literal)}
	}
	return p.parseAsPattern()
}

// parseAsPattern parses an or-pattern and an optional "as name".
func (p *Parser) parseAsPattern() ast.Expression {
	pattern := p.parseOrPattern()
	for p.peekTokenIs(token.AS) {
		p.nextToken() // consume 'as'
		if !p.expectPeek(token.IDENT) {
			return nil
		}
		if p.curToken.Literal == "_" {
			p.errors = append(p.errors, fmt.Sprintf("line %d: cannot use '_' as a target", p.curToken.Line))
			return nil
		}
		pattern = &ast.AsPattern{Pattern: pattern, Name: p.ident(p.curToken.Literal)}
	}
	return pattern
}

// parseOrPattern parses closed patterns separated by |.
func (p *Parser) parseOrPattern() ast.Expression {
	first := p.parseClosedPattern()
	if !p.peekTokenIs(token.PIPE) {
		return first
	}
	alts := []ast.Expression{first}
	for p.peekTokenIs(token.PIPE) {
		p.nextToken() // consume '|'
		p.nextToken()
		alts = append(alts, p.parseClosedPattern())
	}
	return &ast.OrPattern{Patterns: alts}
}

// parseClosedPattern parses a literal, capture, wildcard, value, group,
// sequence, mapping or class pattern.
func (p *Parser) parseClosedPattern() ast.Expression {
	switch p.curToken.Type {
	case token.MINUS, token.INT, token.FLOAT, token.STRING, token.BYTES, token.TRUE, token.FALSE, token.NONE:
		// A literal: parsed at prefix precedence so -1 is one literal and
		// the parse stops at |, as, a comma or a closing bracket.
		return p.parseExpression(PREFIX)
	case token.IDENT:
		// A bare name captures; a dotted name is a value pattern.
		var name ast.Expression = p.ident(p.curToken.Literal)
		for p.peekTokenIs(token.DOT) {
			p.nextToken() // consume '.'
			if !p.expectPeek(token.IDENT) {
				return nil
			}
			name = &ast.IndexExpression{Token: p.nodeLine(), Left: name, IsDotAccess: true, Index: &ast.StringLiteral{Value: strings.Clone(p.curToken.Literal)}}
		}
		if p.peekTokenIs(token.LPAREN) {
			p.nextToken()
			return p.parseClassPattern(name)
		}
		return name
	case token.LPAREN:
		if p.peekTokenIs(token.RPAREN) {
			p.nextToken()
			return &ast.TupleLiteral{}
		}
		p.nextToken()
		first := p.parseMaybeStarPattern()
		if !p.peekTokenIs(token.COMMA) {
			// A group: (pattern).
			if _, starred := first.(*ast.StarredElement); starred {
				p.errors = append(p.errors, fmt.Sprintf("line %d: cannot use starred expression here", p.curToken.Line))
				return nil
			}
			if !p.expectPeek(token.RPAREN) {
				return nil
			}
			return first
		}
		elements := []ast.Expression{first}
		for p.peekTokenIs(token.COMMA) {
			p.nextToken() // consume comma
			if p.peekTokenIs(token.RPAREN) {
				break
			}
			p.nextToken()
			elements = append(elements, p.parseMaybeStarPattern())
		}
		if !p.expectPeek(token.RPAREN) {
			return nil
		}
		return &ast.TupleLiteral{Elements: elements}
	case token.LBRACKET:
		elements := []ast.Expression{}
		for !p.peekTokenIs(token.RBRACKET) {
			p.nextToken()
			elements = append(elements, p.parseMaybeStarPattern())
			if !p.peekTokenIs(token.COMMA) {
				break
			}
			p.nextToken() // consume comma
		}
		if !p.expectPeek(token.RBRACKET) {
			return nil
		}
		return &ast.ListLiteral{Elements: elements}
	case token.LBRACE:
		return p.parseMappingPattern()
	}
	p.errors = append(p.errors, fmt.Sprintf("line %d: invalid pattern: unexpected %q", p.curToken.Line, p.curToken.Literal))
	return nil
}

// parseMappingPattern parses {key: pattern, ..., **rest}.
func (p *Parser) parseMappingPattern() ast.Expression {
	dict := &ast.DictLiteral{}
	for !p.peekTokenIs(token.RBRACE) {
		p.nextToken()
		if p.curTokenIs(token.POW) {
			if !p.expectPeek(token.IDENT) {
				return nil
			}
			dict.Pairs = append(dict.Pairs, ast.DictPairLiteral{Value: p.ident(p.curToken.Literal)})
		} else {
			// A key is a literal or a dotted value name in Python; any
			// expression is accepted here, evaluated when the case is tried.
			key := p.parseExpression(LOWEST)
			if !p.expectPeek(token.COLON) {
				return nil
			}
			p.nextToken()
			dict.Pairs = append(dict.Pairs, ast.DictPairLiteral{Key: key, Value: p.parseAsPattern()})
		}
		if !p.peekTokenIs(token.COMMA) {
			break
		}
		p.nextToken() // consume comma
	}
	if !p.expectPeek(token.RBRACE) {
		return nil
	}
	return dict
}

// parseClassPattern parses Cls(p1, p2, attr=p3) with the current token on
// the opening parenthesis.
func (p *Parser) parseClassPattern(cls ast.Expression) ast.Expression {
	call := &ast.CallExpression{Function: cls, Arguments: []ast.Expression{}}
	var keywords map[string]ast.Expression
	var order []string
	for !p.peekTokenIs(token.RPAREN) {
		p.nextToken()
		if p.curTokenIs(token.IDENT) && p.peekTokenIs(token.ASSIGN) {
			name := p.curToken.Literal
			p.nextToken() // consume '='
			p.nextToken()
			if keywords == nil {
				keywords = make(map[string]ast.Expression)
			}
			if _, dup := keywords[name]; dup {
				p.errors = append(p.errors, fmt.Sprintf("line %d: attribute name repeated in class pattern: %s", p.curToken.Line, name))
				return nil
			}
			keywords[name] = p.parseAsPattern()
			order = append(order, name)
		} else {
			if keywords != nil {
				p.errors = append(p.errors, fmt.Sprintf("line %d: positional patterns follow keyword patterns", p.curToken.Line))
				return nil
			}
			call.Arguments = append(call.Arguments, p.parseAsPattern())
		}
		if !p.peekTokenIs(token.COMMA) {
			break
		}
		p.nextToken() // consume comma
	}
	if !p.expectPeek(token.RPAREN) {
		return nil
	}
	if keywords != nil {
		call.SetOverflow(keywords, nil, nil)
		call.SetKeywordOrder(order)
	}
	return call
}

func (p *Parser) isKeyword(t token.TokenType) bool {
	switch t {
	case token.TRUE, token.FALSE, token.NONE, token.IMPORT, token.FROM,
		token.IF, token.ELIF, token.ELSE, token.WHILE, token.FOR, token.IN,
		token.DEF, token.CLASS, token.RETURN, token.BREAK, token.CONTINUE,
		token.PASS, token.DEL, token.AND, token.OR, token.NOT, token.IS, token.TRY,
		token.EXCEPT, token.FINALLY, token.RAISE, token.GLOBAL, token.NONLOCAL,
		token.LAMBDA, token.AS, token.ASSERT, token.WITH:
		return true
	default:
		return false
	}
}
