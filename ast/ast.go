package ast

import (
	"strings"
	"sync/atomic"

	"github.com/paularlott/scriptling/token"
)

type Op byte

const (
	OpNil Op = iota

	// Arithmetic group (1-12): OpAdd..OpDiv
	OpAdd
	OpSub
	OpMul
	OpFloorDiv
	OpMod
	OpPow
	OpBitAnd
	OpBitOr
	OpBitXor
	OpLShift
	OpRShift
	OpDiv

	// Comparison group (13-18): OpLt..OpNeq
	OpLt
	OpGt
	OpLte
	OpGte
	OpEq
	OpNeq

	// Short-circuit logical
	OpAnd
	OpOr

	// Membership/Identity
	OpIn
	OpNotIn
	OpIs
	OpIsNot

	// Prefix
	OpNot
	OpBitNot
	OpPos

	// Augmented assignment: base op + opAugOffset
	OpAddEq
	OpSubEq
	OpMulEq
	OpFloorDivEq
	OpModEq
	OpPowEq
	OpBitAndEq
	OpBitOrEq
	OpBitXorEq
	OpLShiftEq
	OpRShiftEq
	OpDivEq
)

const opAugOffset = OpAddEq - OpAdd

var opStrings = [...]string{
	OpNil:        "",
	OpAdd:        "+",
	OpSub:        "-",
	OpMul:        "*",
	OpFloorDiv:   "//",
	OpMod:        "%",
	OpPow:        "**",
	OpBitAnd:     "&",
	OpBitOr:      "|",
	OpBitXor:     "^",
	OpLShift:     "<<",
	OpRShift:     ">>",
	OpDiv:        "/",
	OpLt:         "<",
	OpGt:         ">",
	OpLte:        "<=",
	OpGte:        ">=",
	OpEq:         "==",
	OpNeq:        "!=",
	OpAnd:        "and",
	OpOr:         "or",
	OpIn:         "in",
	OpNotIn:      "not in",
	OpIs:         "is",
	OpIsNot:      "is not",
	OpNot:        "not",
	OpBitNot:     "~",
	OpPos:        "+",
	OpAddEq:      "+=",
	OpSubEq:      "-=",
	OpMulEq:      "*=",
	OpFloorDivEq: "//=",
	OpModEq:      "%=",
	OpPowEq:      "**=",
	OpBitAndEq:   "&=",
	OpBitOrEq:    "|=",
	OpBitXorEq:   "^=",
	OpLShiftEq:   "<<=",
	OpRShiftEq:   ">>=",
	OpDivEq:      "/=",
}

func (op Op) String() string {
	if int(op) < len(opStrings) {
		return opStrings[op]
	}
	return ""
}

var opLookup = map[string]Op{
	"+":      OpAdd,
	"-":      OpSub,
	"*":      OpMul,
	"/":      OpDiv,
	"//":     OpFloorDiv,
	"%":      OpMod,
	"**":     OpPow,
	"<":      OpLt,
	">":      OpGt,
	"<=":     OpLte,
	">=":     OpGte,
	"==":     OpEq,
	"!=":     OpNeq,
	"and":    OpAnd,
	"or":     OpOr,
	"in":     OpIn,
	"not in": OpNotIn,
	"is":     OpIs,
	"is not": OpIsNot,
	"&":      OpBitAnd,
	"|":      OpBitOr,
	"^":      OpBitXor,
	"<<":     OpLShift,
	">>":     OpRShift,
	"not":    OpNot,
	"~":      OpBitNot,
	"+=":     OpAddEq,
	"-=":     OpSubEq,
	"*=":     OpMulEq,
	"/=":     OpDivEq,
	"//=":    OpFloorDivEq,
	"%=":     OpModEq,
	"**=":    OpPowEq,
	"&=":     OpBitAndEq,
	"|=":     OpBitOrEq,
	"^=":     OpBitXorEq,
	"<<=":    OpLShiftEq,
	">>=":    OpRShiftEq,
}

func ParseOp(s string) Op {
	if op, ok := opLookup[s]; ok {
		return op
	}
	return OpNil
}

func (op Op) IsComparison() bool {
	return op >= OpLt && op <= OpNeq
}

func (op Op) IsArithmetic() bool {
	return op >= OpAdd && op <= OpDiv
}

func (op Op) BaseOp() Op {
	if op >= OpAddEq && op <= OpDivEq {
		return op - opAugOffset
	}
	return op
}

type LineInfo struct {
	Line int32
}

func NewLineInfo(tok token.Token) LineInfo {
	return LineInfo{Line: int32(tok.Line)}
}

type SymbolTable struct {
	names []string
	ids   map[string]uint32
}

const symbolTableMapThreshold = 8

func NewSymbolTable() *SymbolTable {
	return &SymbolTable{}
}

func (st *SymbolTable) Intern(name string) uint32 {
	if st == nil || name == "" {
		return 0
	}
	if st.ids != nil {
		if id, ok := st.ids[name]; ok {
			return id
		}
	} else {
		for idx, existing := range st.names {
			if existing == name {
				return uint32(idx + 1)
			}
		}
	}
	id := uint32(len(st.names) + 1)
	name = strings.Clone(name)
	st.names = append(st.names, name)
	if st.ids != nil {
		st.ids[name] = id
	} else if len(st.names) >= symbolTableMapThreshold {
		st.ids = make(map[string]uint32, len(st.names))
		for idx, existing := range st.names {
			st.ids[existing] = uint32(idx + 1)
		}
	}
	return id
}

func (st *SymbolTable) Resolve(id uint32) string {
	if st == nil || id == 0 || int(id) > len(st.names) {
		return ""
	}
	return st.names[id-1]
}

func (st *SymbolTable) Freeze() {
	if st != nil {
		st.ids = nil
	}
}

type Node interface {
	TokenLiteral() string
	Line() int
}

type Statement interface {
	Node
	statementNode()
}

type Expression interface {
	Node
	expressionNode()
}

type Program struct {
	Statements []Statement
	Symbols    *SymbolTable

	LocalSlots     map[string]int
	LocalSlotNames []string

	// compiled caches the evaluator's compiled form of this program. It is an
	// atomic.Value holding an opaque value because ast cannot import the
	// evaluator's types; the evaluator stores and asserts the concrete type.
	compiled atomic.Value
}

// CompiledSlot caches the evaluator's compiled form of one expression on the
// node that owns it. It holds an opaque value because ast cannot import the
// evaluator's types; the evaluator stores and asserts the concrete type. The
// zero value is ready to use, and a slot is written at most once per process
// (two racing writers store equivalent closures).
type CompiledSlot struct{ v atomic.Value }

// Load returns the cached compiled form, or nil if none has been stored.
func (s *CompiledSlot) Load() any { return s.v.Load() }

// Store caches the compiled form.
func (s *CompiledSlot) Store(v any) { s.v.Store(v) }

// Compiled returns the evaluator's compiled form of this program, or nil if it
// has not been compiled yet.
func (p *Program) Compiled() any { return p.compiled.Load() }

// SetCompiled stores the evaluator's compiled form of this program.
func (p *Program) SetCompiled(v any) { p.compiled.Store(v) }

func (p *Program) TokenLiteral() string {
	if len(p.Statements) > 0 {
		return p.Statements[0].TokenLiteral()
	}
	return ""
}

func (p *Program) Line() int {
	if len(p.Statements) > 0 {
		return p.Statements[0].Line()
	}
	return 0
}

func lineOfExpr(expr Expression) int {
	if expr == nil {
		return 0
	}
	return expr.Line()
}

func lineOfStatement(stmt Statement) int {
	if stmt == nil {
		return 0
	}
	return stmt.Line()
}

func lineOfIdentifier(ident *Identifier) int {
	if ident == nil {
		return 0
	}
	return ident.Line()
}

func lineOfExprSlice(exprs []Expression) int {
	for _, expr := range exprs {
		if line := lineOfExpr(expr); line != 0 {
			return line
		}
	}
	return 0
}

func lineOfIdentifierSlice(idents []*Identifier) int {
	for _, ident := range idents {
		if line := lineOfIdentifier(ident); line != 0 {
			return line
		}
	}
	return 0
}

type Identifier struct {
	Token   LineInfo
	Symbols *SymbolTable
	Name    uint32
	// Slot cache for fast local variable access.
	// 0 = uncached (zero value), -1 = not a local slot, >0 = slot index + 1.
	SlotCache atomic.Int32
}

// EllipsisName is the identifier the parser gives the "..." literal. No
// script can bind it, so "..." is Ellipsis even where the name Ellipsis is
// rebound, and ast.literal_eval can tell the literal from the name.
const EllipsisName = "..."

func NewIdentifier(tok token.Token, symbols *SymbolTable, value string) *Identifier {
	return &Identifier{Token: NewLineInfo(tok), Symbols: symbols, Name: symbols.Intern(value)}
}

func NewIdentifierWithLine(line LineInfo, symbols *SymbolTable, value string) *Identifier {
	return &Identifier{Token: line, Symbols: symbols, Name: symbols.Intern(value)}
}

func (i *Identifier) expressionNode()      {}
func (i *Identifier) TokenLiteral() string { return i.Value() }
func (i *Identifier) Line() int            { return int(i.Token.Line) }
func (i *Identifier) Value() string        { return i.Symbols.Resolve(i.Name) }

type IntegerLiteral struct {
	Value int64
}

func (il *IntegerLiteral) expressionNode()      {}
func (il *IntegerLiteral) TokenLiteral() string { return "" }
func (il *IntegerLiteral) Line() int            { return 0 }

type FloatLiteral struct {
	Value float64
}

func (fl *FloatLiteral) expressionNode()      {}
func (fl *FloatLiteral) TokenLiteral() string { return "" }
func (fl *FloatLiteral) Line() int            { return 0 }

type StringLiteral struct {
	Value string
	// boxed caches the immutable runtime value the evaluator builds for this
	// literal. Re-evaluating a string literal is common and was allocating every
	// time — most visibly for attribute access, since `obj.attr` desugars to an
	// index by a string literal, so every field read boxed its own field name.
	//
	// Held as an atomic any for two reasons: literals are shared between
	// goroutines via the program cache, and ast must not import the object
	// package (object imports ast), so the concrete type is known only to the
	// evaluator. Racing writers store equal values, which is harmless.
	boxed atomic.Value
}

type BytesLiteral struct {
	Value []byte
}

func (bl *BytesLiteral) expressionNode()      {}
func (bl *BytesLiteral) TokenLiteral() string { return "b\"\"" }
func (bl *BytesLiteral) Line() int            { return 0 }

// Boxed returns the cached runtime value for this literal, or nil if unset.
func (sl *StringLiteral) Boxed() any { return sl.boxed.Load() }

// SetBoxed caches the runtime value for this literal. Callers must always pass
// the same concrete type, and that value must be immutable — it is shared by
// every evaluation of this literal.
func (sl *StringLiteral) SetBoxed(v any) { sl.boxed.Store(v) }

func (sl *StringLiteral) expressionNode()      {}
func (sl *StringLiteral) TokenLiteral() string { return sl.Value }
func (sl *StringLiteral) Line() int            { return 0 }

type FStringOverflow struct {
	FormatSpecs []string
	Conversions []string // per-expression conversion flag: "r", "s", "a" or ""
	DebugTexts  []string // per-expression "=" debug prefix (f"{x=}"), or ""
}

type FStringLiteral struct {
	Value       string
	Expressions []Expression
	Parts       []string
	overflow    *FStringOverflow
}

func (fsl *FStringLiteral) GetFormatSpecs() []string {
	if fsl.overflow == nil {
		return nil
	}
	return fsl.overflow.FormatSpecs
}

func (fsl *FStringLiteral) SetFormatSpecs(specs []string) {
	hasNonEmpty := false
	for _, s := range specs {
		if s != "" {
			hasNonEmpty = true
			break
		}
	}
	if !hasNonEmpty {
		return
	}
	if fsl.overflow == nil {
		fsl.overflow = &FStringOverflow{FormatSpecs: specs}
		return
	}
	fsl.overflow.FormatSpecs = specs
}

// GetConversions returns the per-expression conversion flags ("r", "s", "a"
// or ""), aligned with Expressions.
func (fsl *FStringLiteral) GetConversions() []string {
	if fsl.overflow == nil {
		return nil
	}
	return fsl.overflow.Conversions
}

// SetConversions stores per-expression conversion flags, creating the
// overflow lazily so plain f-strings without specs stay allocation-free.
func (fsl *FStringLiteral) SetConversions(convs []string) {
	hasAny := false
	for _, c := range convs {
		if c != "" {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return
	}
	if fsl.overflow == nil {
		fsl.overflow = &FStringOverflow{Conversions: convs}
		return
	}
	fsl.overflow.Conversions = convs
}

// GetDebugTexts returns the per-expression "=" debug prefixes, aligned with
// Expressions (empty when the field has no = suffix).
func (fsl *FStringLiteral) GetDebugTexts() []string {
	if fsl.overflow == nil {
		return nil
	}
	return fsl.overflow.DebugTexts
}

// SetDebugTexts stores per-expression debug prefixes, creating the overflow
// lazily like the other f-string extras.
func (fsl *FStringLiteral) SetDebugTexts(texts []string) {
	hasAny := false
	for _, t := range texts {
		if t != "" {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return
	}
	if fsl.overflow == nil {
		fsl.overflow = &FStringOverflow{DebugTexts: texts}
		return
	}
	fsl.overflow.DebugTexts = texts
}

func (fsl *FStringLiteral) expressionNode()      {}
func (fsl *FStringLiteral) TokenLiteral() string { return fsl.Value }
func (fsl *FStringLiteral) Line() int            { return 0 }

var (
	BoolTrue    = &Boolean{Value: true}
	BoolFalse   = &Boolean{Value: false}
	NoneLiteral = &None{}
)

type Boolean struct {
	Value bool
}

func (b *Boolean) expressionNode() {}
func (b *Boolean) TokenLiteral() string {
	if b.Value {
		return "True"
	}
	return "False"
}
func (b *Boolean) Line() int { return 0 }

type None struct {
}

func (n *None) expressionNode()      {}
func (n *None) TokenLiteral() string { return "None" }
func (n *None) Line() int            { return 0 }

type PrefixExpression struct {
	Operator Op
	Right    Expression
}

func (pe *PrefixExpression) expressionNode()      {}
func (pe *PrefixExpression) TokenLiteral() string { return pe.Operator.String() }
func (pe *PrefixExpression) Line() int            { return lineOfExpr(pe.Right) }

// IntFastKind classifies an infix node for the evaluator's unboxed-integer fast
// path (see evaluator/intfast.go). It is a purely structural classification
// computed once by the parser: it says nothing about runtime types, since a
// variable may still turn out to hold a float. Its job is to let the evaluator
// reject the overwhelming majority of nodes with a single byte comparison rather
// than re-inspecting the tree on every evaluation.
type IntFastKind uint8

const (
	// IntFastNone: not a candidate. Either an operand is not integer-shaped
	// (a call, an attribute, a float literal, a string) or the operator does not
	// take integer operands.
	IntFastNone IntFastKind = iota
	// IntFastArith: integer-shaped operands, integer result.
	IntFastArith
	// IntFastCompare: integer-shaped operands, boolean result.
	IntFastCompare
)

type InfixExpression struct {
	Left     Expression
	Operator Op
	// IntFast is set by the parser; see IntFastKind. It occupies padding next to
	// Operator, so it costs no extra memory per node.
	IntFast IntFastKind
	Right   Expression
}

// ChainedLink is one link of a ChainedComparison: Operand compared to the
// previous operand with Op.
type ChainedLink struct {
	Op      Op
	Operand Expression
}

// ChainedComparison is a comparison chain, as in a < b <= c or x in ys ==
// flag. Python semantics: operands evaluate left to right, each at most
// once, and the chain stops at the first false comparison, so later
// operands are never evaluated. (Desugaring to (a < b) and (b < c) would
// evaluate b twice.)
type ChainedComparison struct {
	First Expression
	Links []ChainedLink
}

func (cc *ChainedComparison) expressionNode()      {}
func (cc *ChainedComparison) TokenLiteral() string { return cc.Links[0].Op.String() }
func (cc *ChainedComparison) Line() int            { return lineOfExpr(cc.First) }

// IsIntShaped reports whether e can evaluate to an integer using only
// side-effect-free operations: an integer literal, an identifier read, or
// integer arithmetic over two such subtrees.
func IsIntShaped(e Expression) bool {
	switch n := e.(type) {
	case *IntegerLiteral:
		return true
	case *Identifier:
		return true
	case *InfixExpression:
		// Only the arithmetic kind yields an integer; a comparison yields a bool.
		return n.IntFast == IntFastArith
	}
	return false
}

// IsIntResultOp reports whether op yields an integer when applied to two
// integers. OpDiv is excluded because it always produces a float, and OpPow
// because it promotes to float for large or negative exponents.
func IsIntResultOp(op Op) bool {
	switch op {
	case OpAdd, OpSub, OpMul, OpFloorDiv, OpMod,
		OpBitAnd, OpBitOr, OpBitXor, OpLShift, OpRShift:
		return true
	}
	return false
}

// SetIntFast computes and stores ie.IntFast from its operands. Callers that
// build or rewrite an InfixExpression must call this so the evaluator's fast
// path stays available; leaving it unset only costs performance, never
// correctness.
func (ie *InfixExpression) SetIntFast() {
	if !IsIntShaped(ie.Left) || !IsIntShaped(ie.Right) {
		ie.IntFast = IntFastNone
		return
	}
	switch {
	case IsIntResultOp(ie.Operator):
		ie.IntFast = IntFastArith
	case ie.Operator >= OpLt && ie.Operator <= OpNeq:
		ie.IntFast = IntFastCompare
	default:
		ie.IntFast = IntFastNone
	}
}

func (ie *InfixExpression) expressionNode()      {}
func (ie *InfixExpression) TokenLiteral() string { return ie.Operator.String() }
func (ie *InfixExpression) Line() int {
	if line := lineOfExpr(ie.Left); line != 0 {
		return line
	}
	return lineOfExpr(ie.Right)
}

type ConditionalExpression struct {
	TrueExpr  Expression
	Condition Expression
	FalseExpr Expression
}

func (ce *ConditionalExpression) expressionNode()      {}
func (ce *ConditionalExpression) TokenLiteral() string { return "if" }
func (ce *ConditionalExpression) Line() int {
	if line := lineOfExpr(ce.Condition); line != 0 {
		return line
	}
	if line := lineOfExpr(ce.TrueExpr); line != 0 {
		return line
	}
	return lineOfExpr(ce.FalseExpr)
}

// WalrusExpression is an assignment expression (name := value). It binds the
// value to the target name with the same scoping as an assignment statement
// and yields the value, so it can be used inline in conditions and calls.
type WalrusExpression struct {
	Target *Identifier
	Value  Expression
}

func (we *WalrusExpression) expressionNode()      {}
func (we *WalrusExpression) TokenLiteral() string { return ":=" }
func (we *WalrusExpression) Line() int {
	if we.Target != nil {
		return we.Target.Line()
	}
	return lineOfExpr(we.Value)
}

type AssignStatement struct {
	Token   LineInfo
	Left    Expression
	Value   Expression
	Chained *AssignStatement // for chained assignment: a = b = 5
}

func (as *AssignStatement) statementNode() {}
func (as *AssignStatement) TokenLiteral() string {
	if as.Left != nil {
		return as.Left.TokenLiteral()
	}
	return "="
}
func (as *AssignStatement) Line() int { return int(as.Token.Line) }

type AugmentedAssignStatement struct {
	Token    LineInfo
	Name     *Identifier
	Left     Expression
	Operator Op
	Value    Expression
}

func (aas *AugmentedAssignStatement) statementNode()       {}
func (aas *AugmentedAssignStatement) TokenLiteral() string { return aas.Operator.String() }
func (aas *AugmentedAssignStatement) Line() int            { return int(aas.Token.Line) }

type MultipleAssignStatement struct {
	Token        LineInfo
	Names        []*Identifier
	Value        Expression
	StarredIndex int // Index of starred variable (-1 if none)
}

func (mas *MultipleAssignStatement) statementNode() {}
func (mas *MultipleAssignStatement) TokenLiteral() string {
	if len(mas.Names) > 0 && mas.Names[0] != nil {
		return mas.Names[0].TokenLiteral()
	}
	return "="
}
func (mas *MultipleAssignStatement) Line() int { return int(mas.Token.Line) }

type ExpressionStatement struct {
	Token      LineInfo
	Expression Expression
}

func (es *ExpressionStatement) statementNode() {}
func (es *ExpressionStatement) TokenLiteral() string {
	if es.Expression == nil {
		return ""
	}
	return es.Expression.TokenLiteral()
}
func (es *ExpressionStatement) Line() int { return int(es.Token.Line) }

type BlockStatement struct {
	Token      LineInfo
	Statements []Statement

	// Compiled caches the evaluator's compiled form of this block for
	// function objects assembled without one (see evaluator.functionBody).
	Compiled CompiledSlot
}

func (bs *BlockStatement) statementNode() {}
func (bs *BlockStatement) TokenLiteral() string {
	if len(bs.Statements) > 0 {
		return bs.Statements[0].TokenLiteral()
	}
	return ""
}
func (bs *BlockStatement) Line() int { return int(bs.Token.Line) }

type ElifClause struct {
	Token       LineInfo
	Condition   Expression
	Consequence *BlockStatement
}

type IfStatement struct {
	Token       LineInfo
	Condition   Expression
	Consequence *BlockStatement
	ElifClauses []*ElifClause
	Alternative *BlockStatement
}

func (is *IfStatement) statementNode()       {}
func (is *IfStatement) TokenLiteral() string { return "if" }
func (is *IfStatement) Line() int            { return int(is.Token.Line) }

type WhileStatement struct {
	Token     LineInfo
	Condition Expression
	Body      *BlockStatement
	Else      *BlockStatement // optional else clause
}

func (ws *WhileStatement) statementNode()       {}
func (ws *WhileStatement) TokenLiteral() string { return "while" }
func (ws *WhileStatement) Line() int            { return int(ws.Token.Line) }

type FuncOverflow struct {
	DefaultValues    map[string]Expression
	Variadic         *Identifier
	Kwargs           *Identifier
	KeywordOnlyStart int
	// PositionalOnly is the number of leading parameters before a '/' marker;
	// 0 means no marker. Those parameters cannot be passed by keyword.
	PositionalOnly int
}

type FunctionLiteral struct {
	Parameters    []*Identifier
	overflow      *FuncOverflow
	Body          *BlockStatement
	HasNestedFunc bool
	// HasYield marks a generator function (the body contains a yield
	// statement): calls construct a generator instead of running the body.
	HasYield bool

	LocalSlots       map[string]int
	LocalSlotNames   []string
	ParamSlotIndexes []int
}

// AnnotatedAssignStatement is an annotated assignment (count: int = 5, or a
// bare annotation with no value). The annotation itself is parsed and
// recorded but never evaluated; the value, when present, assigns as usual.
// In class bodies the names become ordered field metadata for @dataclass.
type AnnotatedAssignStatement struct {
	Token      LineInfo
	Target     *Identifier
	Annotation Expression // parsed, not evaluated
	Value      Expression // nil for a bare annotation
}

func (as *AnnotatedAssignStatement) statementNode()       {}
func (as *AnnotatedAssignStatement) TokenLiteral() string { return as.Target.TokenLiteral() }
func (as *AnnotatedAssignStatement) Line() int            { return int(as.Token.Line) }

// StarredElement is an unpacking element inside a list or set display:
// [*rest, 3] / {*items, 4}. Evaluation splices the iterable's elements.
type StarredElement struct {
	Token LineInfo
	Value Expression
}

func (se *StarredElement) expressionNode()      {}
func (se *StarredElement) TokenLiteral() string { return "*" }
func (se *StarredElement) Line() int            { return int(se.Token.Line) }

// YieldStatement suspends a generator, producing Value (or None). It is a
// statement, or the whole right-hand side of an assignment (x = yield v), in
// which case Target receives the value sent into the generator. From marks
// `yield from Value`, which delegates to an iterable and evaluates to the
// delegated generator's return value.
type YieldStatement struct {
	Token  LineInfo
	Value  Expression // nil yields None
	Target Expression // optional: assignment target receiving the sent value
	From   bool
}

func (ys *YieldStatement) statementNode()       {}
func (ys *YieldStatement) TokenLiteral() string { return "yield" }
func (ys *YieldStatement) Line() int            { return int(ys.Token.Line) }

func (fl *FunctionLiteral) GetDefaultValues() map[string]Expression {
	if fl.overflow == nil {
		return nil
	}
	return fl.overflow.DefaultValues
}

func (fl *FunctionLiteral) GetVariadic() *Identifier {
	if fl.overflow == nil {
		return nil
	}
	return fl.overflow.Variadic
}

func (fl *FunctionLiteral) GetKwargs() *Identifier {
	if fl.overflow == nil {
		return nil
	}
	return fl.overflow.Kwargs
}

func (fl *FunctionLiteral) GetKeywordOnlyStart() int {
	if fl.overflow == nil {
		return -1
	}
	return fl.overflow.KeywordOnlyStart
}

func (fl *FunctionLiteral) SetFuncOverflow(dv map[string]Expression, variadic, kwargs *Identifier, keywordOnlyStart int) {
	if dv == nil && variadic == nil && kwargs == nil && keywordOnlyStart == -1 {
		return
	}
	fl.overflow = &FuncOverflow{
		DefaultValues:    dv,
		Variadic:         variadic,
		Kwargs:           kwargs,
		KeywordOnlyStart: keywordOnlyStart,
	}
}

// GetPositionalOnly returns the number of leading positional-only parameters
// (0 when the parameter list has no '/' marker).
func (fl *FunctionLiteral) GetPositionalOnly() int {
	if fl.overflow == nil {
		return 0
	}
	return fl.overflow.PositionalOnly
}

// SetPositionalOnly records the number of leading positional-only parameters.
func (fl *FunctionLiteral) SetPositionalOnly(n int) {
	if n <= 0 {
		return
	}
	if fl.overflow == nil {
		fl.overflow = &FuncOverflow{KeywordOnlyStart: -1}
	}
	fl.overflow.PositionalOnly = n
}

func (fl *FunctionLiteral) expressionNode()      {}
func (fl *FunctionLiteral) TokenLiteral() string { return "def" }
func (fl *FunctionLiteral) Line() int {
	if line := lineOfIdentifierSlice(fl.Parameters); line != 0 {
		return line
	}
	if line := lineOfIdentifier(fl.GetVariadic()); line != 0 {
		return line
	}
	if line := lineOfIdentifier(fl.GetKwargs()); line != 0 {
		return line
	}
	return lineOfStatement(fl.Body)
}

type DecoratorsOverflow struct {
	Decorators []Expression
}

type FunctionStatement struct {
	Token    LineInfo
	Name     *Identifier
	Function *FunctionLiteral
	overflow *DecoratorsOverflow
}

func (fs *FunctionStatement) GetDecorators() []Expression {
	if fs.overflow == nil {
		return nil
	}
	return fs.overflow.Decorators
}

func (fs *FunctionStatement) SetDecorators(decorators []Expression) {
	if decorators == nil {
		return
	}
	fs.overflow = &DecoratorsOverflow{Decorators: decorators}
}

func (fs *FunctionStatement) statementNode()       {}
func (fs *FunctionStatement) TokenLiteral() string { return "def" }
func (fs *FunctionStatement) Line() int            { return int(fs.Token.Line) }

type ClassStatement struct {
	Token     LineInfo
	Name      *Identifier
	BaseClass Expression
	// Mixin is the builtin type named before an enum base, "str" in
	// class Color(str, Enum); "" for a single base.
	Mixin    string
	Body     *BlockStatement
	overflow *DecoratorsOverflow
}

func (cs *ClassStatement) GetDecorators() []Expression {
	if cs.overflow == nil {
		return nil
	}
	return cs.overflow.Decorators
}

func (cs *ClassStatement) SetDecorators(decorators []Expression) {
	if decorators == nil {
		return
	}
	cs.overflow = &DecoratorsOverflow{Decorators: decorators}
}

func (cs *ClassStatement) statementNode()       {}
func (cs *ClassStatement) TokenLiteral() string { return "class" }
func (cs *ClassStatement) Line() int            { return int(cs.Token.Line) }

type CallOverflow struct {
	Keywords map[string]Expression
	// KeywordOrder holds the keyword names in the order written. It is nil
	// for a call built without it, whose keywords are then taken in sorted
	// order.
	KeywordOrder []string
	ArgsUnpack   []Expression
	KwargsUnpack Expression
	// ArgsUnpackAt[i] is the number of positional arguments written before
	// ArgsUnpack[i]. It is nil when every unpack comes after all positional
	// arguments (f(a, *xs)), the common case; set only for calls such as
	// f(*xs, b) where order matters.
	ArgsUnpackAt []int
}

type CallExpression struct {
	Function  Expression
	Arguments []Expression
	overflow  *CallOverflow
	// calleeCache caches the resolved location of an identifier callee in the
	// environment chain, avoiding repeated map lookups for the common case of
	// calling a function defined in an enclosing scope (e.g. recursion, helpers).
	// Encoding: 0 = uncached, -1 = uncacheable (callee lives in a store map or is
	// a builtin), >0 = (hops << 32) | (slotIndex + 1). The cached value is a
	// *location*, so callee reassignment is reflected automatically; a name guard
	// at read time catches stale layouts from AST shared via the parse cache.
	calleeCache atomic.Int64
}

// CalleeCache returns the raw cached callee location (see calleeCache encoding).
func (ce *CallExpression) CalleeCache() int64 { return ce.calleeCache.Load() }

// SetCalleeCache stores a resolved callee location.
func (ce *CallExpression) SetCalleeCache(v int64) { ce.calleeCache.Store(v) }

// EncodeCalleeLocation packs an environment-chain location into the calleeCache
// representation (always > 0 since slotIdx >= 0).
func EncodeCalleeLocation(hops, slotIdx int) int64 {
	return int64(hops)<<32 | int64(slotIdx+1)
}

// DecodeCalleeLocation unpacks a packed location into hops and slot index.
func DecodeCalleeLocation(v int64) (hops, slotIdx int) {
	return int(v >> 32), int(v&0xffffffff) - 1
}

func (ce *CallExpression) GetKeywords() map[string]Expression {
	if ce.overflow == nil {
		return nil
	}
	return ce.overflow.Keywords
}

// SetKeywordOrder records the order the call's keywords were written in.
func (ce *CallExpression) SetKeywordOrder(order []string) {
	if ce.overflow != nil && len(order) > 0 {
		ce.overflow.KeywordOrder = order
	}
}

// GetKeywordOrder returns the keyword names in the order written, or nil
// when it was not recorded.
func (ce *CallExpression) GetKeywordOrder() []string {
	if ce.overflow == nil {
		return nil
	}
	return ce.overflow.KeywordOrder
}

func (ce *CallExpression) GetArgsUnpack() []Expression {
	if ce.overflow == nil {
		return nil
	}
	return ce.overflow.ArgsUnpack
}

func (ce *CallExpression) GetKwargsUnpack() Expression {
	if ce.overflow == nil {
		return nil
	}
	return ce.overflow.KwargsUnpack
}

func (ce *CallExpression) SetOverflow(keywords map[string]Expression, argsUnpack []Expression, kwargsUnpack Expression) {
	if keywords == nil && argsUnpack == nil && kwargsUnpack == nil {
		return
	}
	ce.overflow = &CallOverflow{
		Keywords:     keywords,
		ArgsUnpack:   argsUnpack,
		KwargsUnpack: kwargsUnpack,
	}
}

// GetArgsUnpackAt returns, per *unpack, how many positional arguments precede
// it, or nil when all unpacks follow every positional argument.
func (ce *CallExpression) GetArgsUnpackAt() []int {
	if ce.overflow == nil {
		return nil
	}
	return ce.overflow.ArgsUnpackAt
}

// SetArgsUnpackAt records unpack positions; call after SetOverflow. A nil or
// all-trailing list is dropped so the common case stays untouched.
func (ce *CallExpression) SetArgsUnpackAt(at []int, positional int) {
	if ce.overflow == nil || !unpackOutOfOrder(at, positional) {
		return
	}
	ce.overflow.ArgsUnpackAt = at
}

func (ce *CallExpression) HasOverflow() bool {
	return ce.overflow != nil
}

func (ce *CallExpression) expressionNode()      {}
func (ce *CallExpression) TokenLiteral() string { return "(" }
func (ce *CallExpression) Line() int {
	if line := lineOfExpr(ce.Function); line != 0 {
		return line
	}
	if line := lineOfExprSlice(ce.Arguments); line != 0 {
		return line
	}
	if ce.overflow != nil {
		for _, expr := range ce.overflow.Keywords {
			if line := lineOfExpr(expr); line != 0 {
				return line
			}
		}
		if line := lineOfExprSlice(ce.overflow.ArgsUnpack); line != 0 {
			return line
		}
		return lineOfExpr(ce.overflow.KwargsUnpack)
	}
	return 0
}

type MethodCallExpression struct {
	Receiver  Expression
	Method    *Identifier
	Arguments []Expression
	overflow  *CallOverflow
}

func (mce *MethodCallExpression) GetKeywords() map[string]Expression {
	if mce.overflow == nil {
		return nil
	}
	return mce.overflow.Keywords
}

// SetKeywordOrder records the order the call's keywords were written in.
func (mce *MethodCallExpression) SetKeywordOrder(order []string) {
	if mce.overflow != nil && len(order) > 0 {
		mce.overflow.KeywordOrder = order
	}
}

// GetKeywordOrder returns the keyword names in the order written, or nil
// when it was not recorded.
func (mce *MethodCallExpression) GetKeywordOrder() []string {
	if mce.overflow == nil {
		return nil
	}
	return mce.overflow.KeywordOrder
}

func (mce *MethodCallExpression) GetArgsUnpack() []Expression {
	if mce.overflow == nil {
		return nil
	}
	return mce.overflow.ArgsUnpack
}

func (mce *MethodCallExpression) GetKwargsUnpack() Expression {
	if mce.overflow == nil {
		return nil
	}
	return mce.overflow.KwargsUnpack
}

func (mce *MethodCallExpression) SetOverflow(keywords map[string]Expression, argsUnpack []Expression, kwargsUnpack Expression) {
	if keywords == nil && argsUnpack == nil && kwargsUnpack == nil {
		return
	}
	mce.overflow = &CallOverflow{
		Keywords:     keywords,
		ArgsUnpack:   argsUnpack,
		KwargsUnpack: kwargsUnpack,
	}
}

// GetArgsUnpackAt returns, per *unpack, how many positional arguments precede
// it, or nil when all unpacks follow every positional argument.
func (mce *MethodCallExpression) GetArgsUnpackAt() []int {
	if mce.overflow == nil {
		return nil
	}
	return mce.overflow.ArgsUnpackAt
}

// SetArgsUnpackAt records unpack positions; call after SetOverflow. A nil or
// all-trailing list is dropped so the common case stays untouched.
func (mce *MethodCallExpression) SetArgsUnpackAt(at []int, positional int) {
	if mce.overflow == nil || !unpackOutOfOrder(at, positional) {
		return
	}
	mce.overflow.ArgsUnpackAt = at
}

func (mce *MethodCallExpression) HasOverflow() bool {
	return mce.overflow != nil
}

func (mce *MethodCallExpression) expressionNode()      {}
func (mce *MethodCallExpression) TokenLiteral() string { return "(" }
func (mce *MethodCallExpression) Line() int {
	if line := lineOfExpr(mce.Receiver); line != 0 {
		return line
	}
	if line := lineOfIdentifier(mce.Method); line != 0 {
		return line
	}
	if line := lineOfExprSlice(mce.Arguments); line != 0 {
		return line
	}
	if mce.overflow != nil {
		for _, expr := range mce.overflow.Keywords {
			if line := lineOfExpr(expr); line != 0 {
				return line
			}
		}
		if line := lineOfExprSlice(mce.overflow.ArgsUnpack); line != 0 {
			return line
		}
		return lineOfExpr(mce.overflow.KwargsUnpack)
	}
	return 0
}

type ReturnStatement struct {
	Token       LineInfo
	ReturnValue Expression
}

func (rs *ReturnStatement) statementNode()       {}
func (rs *ReturnStatement) TokenLiteral() string { return "return" }
func (rs *ReturnStatement) Line() int            { return int(rs.Token.Line) }

type BreakStatement struct {
	Token LineInfo
}

func (bs *BreakStatement) statementNode()       {}
func (bs *BreakStatement) TokenLiteral() string { return "break" }
func (bs *BreakStatement) Line() int            { return int(bs.Token.Line) }

type ContinueStatement struct {
	Token LineInfo
}

func (cs *ContinueStatement) statementNode()       {}
func (cs *ContinueStatement) TokenLiteral() string { return "continue" }
func (cs *ContinueStatement) Line() int            { return int(cs.Token.Line) }

type PassStatement struct {
	Token LineInfo
}

func (ps *PassStatement) statementNode()       {}
func (ps *PassStatement) TokenLiteral() string { return "pass" }
func (ps *PassStatement) Line() int            { return int(ps.Token.Line) }

type DelStatement struct {
	Token  LineInfo
	Target Expression
	// ExtraTargets holds additional targets for "del a, b, c".
	ExtraTargets []Expression
}

func (ds *DelStatement) statementNode()       {}
func (ds *DelStatement) TokenLiteral() string { return "del" }
func (ds *DelStatement) Line() int            { return int(ds.Token.Line) }

type ImportOverflow struct {
	Alias             *Identifier
	AdditionalNames   []*Identifier
	AdditionalAliases []*Identifier
}

type ImportStatement struct {
	Token    LineInfo
	Name     *Identifier
	overflow *ImportOverflow
}

func (is *ImportStatement) statementNode()       {}
func (is *ImportStatement) TokenLiteral() string { return "import" }
func (is *ImportStatement) Line() int            { return int(is.Token.Line) }

func (is *ImportStatement) GetAlias() *Identifier {
	if is.overflow == nil {
		return nil
	}
	return is.overflow.Alias
}

func (is *ImportStatement) GetAdditionalNames() []*Identifier {
	if is.overflow == nil {
		return nil
	}
	return is.overflow.AdditionalNames
}

func (is *ImportStatement) GetAdditionalAliases() []*Identifier {
	if is.overflow == nil {
		return nil
	}
	return is.overflow.AdditionalAliases
}

func (is *ImportStatement) SetImportOverflow(alias *Identifier, names, aliases []*Identifier) {
	if alias == nil && names == nil && aliases == nil {
		return
	}
	is.overflow = &ImportOverflow{
		Alias:             alias,
		AdditionalNames:   names,
		AdditionalAliases: aliases,
	}
}

func (is *ImportStatement) AppendAdditionalName(name *Identifier) {
	if is.overflow == nil {
		is.overflow = &ImportOverflow{}
	}
	if is.overflow.AdditionalNames == nil {
		is.overflow.AdditionalNames = make([]*Identifier, 0, 2)
	}
	is.overflow.AdditionalNames = append(is.overflow.AdditionalNames, name)
}

func (is *ImportStatement) AppendAdditionalAlias(alias *Identifier) {
	if is.overflow == nil {
		is.overflow = &ImportOverflow{}
	}
	if is.overflow.AdditionalAliases == nil {
		is.overflow.AdditionalAliases = make([]*Identifier, 0, 2)
	}
	is.overflow.AdditionalAliases = append(is.overflow.AdditionalAliases, alias)
}

// FullName returns the complete import name (handles dotted imports like urllib.parse)
func (is *ImportStatement) FullName() string {
	return is.Name.Value()
}

// FromImportStatement represents "from X import Y, Z" statements
// Also supports relative imports: "from . import X", "from .. import X", "from .module import X"
type FromImportStatement struct {
	Token         LineInfo      // The 'from' token
	Module        *Identifier   // The module name (e.g., "bs4" or "urllib.parse"), nil for "from . import X"
	Names         []*Identifier // The names to import (e.g., ["BeautifulSoup"])
	Aliases       []*Identifier // Optional aliases (for "import X as Y"), nil if no alias
	RelativeLevel int           // Number of leading dots for relative imports (0 = absolute, 1 = ".", 2 = "..", etc.)
	Star          bool          // "from X import *": Names and Aliases are empty
}

func (fis *FromImportStatement) statementNode()       {}
func (fis *FromImportStatement) TokenLiteral() string { return "from" }
func (fis *FromImportStatement) Line() int            { return int(fis.Token.Line) }

type ForStatement struct {
	Token     LineInfo
	Variables []Expression
	Iterable  Expression
	Body      *BlockStatement
	Else      *BlockStatement // optional else clause
}

func (fs *ForStatement) statementNode()       {}
func (fs *ForStatement) TokenLiteral() string { return "for" }
func (fs *ForStatement) Line() int            { return int(fs.Token.Line) }

type ListLiteral struct {
	Elements []Expression
}

func (ll *ListLiteral) expressionNode()      {}
func (ll *ListLiteral) TokenLiteral() string { return "[" }
func (ll *ListLiteral) Line() int            { return lineOfExprSlice(ll.Elements) }

type DictLiteral struct {
	Pairs []DictPairLiteral
}

func (dl *DictLiteral) expressionNode()      {}
func (dl *DictLiteral) TokenLiteral() string { return "{" }
func (dl *DictLiteral) Line() int {
	for _, pair := range dl.Pairs {
		if line := lineOfExpr(pair.Key); line != 0 {
			return line
		}
		if line := lineOfExpr(pair.Value); line != 0 {
			return line
		}
	}
	return 0
}

type DictPairLiteral struct {
	Key   Expression
	Value Expression
}

type SetLiteral struct {
	Elements []Expression
}

func (sl *SetLiteral) expressionNode()      {}
func (sl *SetLiteral) TokenLiteral() string { return "{" }
func (sl *SetLiteral) Line() int            { return lineOfExprSlice(sl.Elements) }

type IndexExpression struct {
	Token       LineInfo
	Left        Expression
	Index       Expression
	IsDotAccess bool // true when desugared from dot notation (obj.attr)

	// targetSlots caches the evaluator's compiled forms of Left and Index for
	// the paths that use this node as an assignment or deletion target rather
	// than as a value (d[k] = v, del d[k]). Allocated on first such use, so
	// the far more common value nodes pay one pointer.
	targetSlots atomic.Pointer[IndexTargetSlots]
}

// IndexTargetSlots holds the compiled sub-expressions of an IndexExpression
// used as an assignment or deletion target.
type IndexTargetSlots struct {
	Left, Index CompiledSlot
}

// TargetSlots returns the node's target slots, allocating them on first use.
func (ie *IndexExpression) TargetSlots() *IndexTargetSlots {
	if p := ie.targetSlots.Load(); p != nil {
		return p
	}
	ie.targetSlots.CompareAndSwap(nil, &IndexTargetSlots{})
	return ie.targetSlots.Load()
}

func (ie *IndexExpression) expressionNode() {}
func (ie *IndexExpression) TokenLiteral() string {
	if ie.IsDotAccess {
		return "."
	}
	return "["
}
func (ie *IndexExpression) Line() int { return int(ie.Token.Line) }

type SliceOverflow struct {
	Step Expression
}

type SliceExpression struct {
	Left     Expression
	Start    Expression
	End      Expression
	overflow *SliceOverflow

	// targetSlots caches the compiled parts when this node is an assignment
	// or deletion target (a[1:3] = xs, del a[1:3]). See IndexExpression.
	targetSlots atomic.Pointer[SliceTargetSlots]
}

// SliceTargetSlots holds the compiled parts of a SliceExpression used as an
// assignment or deletion target.
type SliceTargetSlots struct {
	Left, Start, End, Step CompiledSlot
}

// TargetSlots returns the node's target slots, allocating them on first use.
func (se *SliceExpression) TargetSlots() *SliceTargetSlots {
	if p := se.targetSlots.Load(); p != nil {
		return p
	}
	se.targetSlots.CompareAndSwap(nil, &SliceTargetSlots{})
	return se.targetSlots.Load()
}

func (se *SliceExpression) GetStep() Expression {
	if se.overflow == nil {
		return nil
	}
	return se.overflow.Step
}

func (se *SliceExpression) SetStep(step Expression) {
	if step == nil {
		return
	}
	se.overflow = &SliceOverflow{Step: step}
}

func (se *SliceExpression) expressionNode()      {}
func (se *SliceExpression) TokenLiteral() string { return "[" }
func (se *SliceExpression) Line() int {
	if line := lineOfExpr(se.Left); line != 0 {
		return line
	}
	if line := lineOfExpr(se.Start); line != 0 {
		return line
	}
	if line := lineOfExpr(se.End); line != 0 {
		return line
	}
	return lineOfExpr(se.GetStep())
}

type ExceptClause struct {
	Token      LineInfo
	ExceptType Expression  // exception type to catch
	ExceptVar  *Identifier // variable to bind exception to
	Body       *BlockStatement
}

type TryStatement struct {
	Token         LineInfo
	Body          *BlockStatement
	ExceptClauses []*ExceptClause // multiple except blocks
	Else          *BlockStatement // runs only when no exception was raised
	Finally       *BlockStatement
	// Scope names the function or class the try statement is in ("" at
	// module level), so an exception raised and caught in the same scope can
	// say which function raised it.
	Scope string
}

func (ts *TryStatement) statementNode()       {}
func (ts *TryStatement) TokenLiteral() string { return "try" }
func (ts *TryStatement) Line() int            { return int(ts.Token.Line) }

type RaiseStatement struct {
	Token   LineInfo
	Message Expression
	// Cause is the `from e` part of `raise X from e`: parsed and evaluated
	// for its effects; exception chaining is not modelled yet.
	Cause Expression
}

func (rs *RaiseStatement) statementNode()       {}
func (rs *RaiseStatement) TokenLiteral() string { return "raise" }
func (rs *RaiseStatement) Line() int            { return int(rs.Token.Line) }

type GlobalStatement struct {
	Token LineInfo
	Names []*Identifier
}

func (gs *GlobalStatement) statementNode()       {}
func (gs *GlobalStatement) TokenLiteral() string { return "global" }
func (gs *GlobalStatement) Line() int            { return int(gs.Token.Line) }

type NonlocalStatement struct {
	Token LineInfo
	Names []*Identifier
}

func (ns *NonlocalStatement) statementNode()       {}
func (ns *NonlocalStatement) TokenLiteral() string { return "nonlocal" }
func (ns *NonlocalStatement) Line() int            { return int(ns.Token.Line) }

type AssertStatement struct {
	Token     LineInfo
	Condition Expression
	Message   Expression // Optional
}

func (as *AssertStatement) statementNode()       {}
func (as *AssertStatement) TokenLiteral() string { return "assert" }
func (as *AssertStatement) Line() int            { return int(as.Token.Line) }

// ComprehensionClause represents an additional `for var in iterable [if cond]` clause
type ComprehensionClause struct {
	Variables []Expression
	Iterable  Expression
	Condition Expression // optional
}

type ListComprehension struct {
	Expression        Expression
	Variables         []Expression // supports tuple unpacking like: for h, t in ...
	Iterable          Expression
	Condition         Expression            // optional
	AdditionalClauses []ComprehensionClause // additional for clauses

	// Generator marks a generator expression, (expr for x in it): it
	// evaluates lazily to a generator instead of building a list.
	Generator bool
}

func (lc *ListComprehension) expressionNode()      {}
func (lc *ListComprehension) TokenLiteral() string { return "[" }
func (lc *ListComprehension) Line() int {
	if line := lineOfExpr(lc.Expression); line != 0 {
		return line
	}
	if line := lineOfExprSlice(lc.Variables); line != 0 {
		return line
	}
	if line := lineOfExpr(lc.Iterable); line != 0 {
		return line
	}
	return lineOfExpr(lc.Condition)
}

type DictComprehension struct {
	Key               Expression
	Value             Expression
	Variables         []Expression
	Iterable          Expression
	Condition         Expression            // optional
	AdditionalClauses []ComprehensionClause // additional for clauses
}

func (dc *DictComprehension) expressionNode()      {}
func (dc *DictComprehension) TokenLiteral() string { return "{" }
func (dc *DictComprehension) Line() int {
	if line := lineOfExpr(dc.Key); line != 0 {
		return line
	}
	if line := lineOfExpr(dc.Value); line != 0 {
		return line
	}
	if line := lineOfExprSlice(dc.Variables); line != 0 {
		return line
	}
	if line := lineOfExpr(dc.Iterable); line != 0 {
		return line
	}
	return lineOfExpr(dc.Condition)
}

type SetComprehension struct {
	Expression        Expression
	Variables         []Expression
	Iterable          Expression
	Condition         Expression            // optional
	AdditionalClauses []ComprehensionClause // additional for clauses
}

func (sc *SetComprehension) expressionNode()      {}
func (sc *SetComprehension) TokenLiteral() string { return "{" }
func (sc *SetComprehension) Line() int {
	if line := lineOfExpr(sc.Expression); line != 0 {
		return line
	}
	if line := lineOfExprSlice(sc.Variables); line != 0 {
		return line
	}
	if line := lineOfExpr(sc.Iterable); line != 0 {
		return line
	}
	return lineOfExpr(sc.Condition)
}

type Lambda struct {
	Parameters []*Identifier
	overflow   *FuncOverflow
	Body       Expression
	// HasNestedFunc marks a lambda whose parameters or body contain another
	// lambda: the inner one may outlive the call, so the call's environment
	// cannot be reused.
	HasNestedFunc bool

	LocalSlots       map[string]int
	LocalSlotNames   []string
	ParamSlotIndexes []int
}

func (l *Lambda) GetDefaultValues() map[string]Expression {
	if l.overflow == nil {
		return nil
	}
	return l.overflow.DefaultValues
}

func (l *Lambda) GetVariadic() *Identifier {
	if l.overflow == nil {
		return nil
	}
	return l.overflow.Variadic
}

func (l *Lambda) GetKwargs() *Identifier {
	if l.overflow == nil {
		return nil
	}
	return l.overflow.Kwargs
}

func (l *Lambda) GetKeywordOnlyStart() int {
	if l.overflow == nil {
		return -1
	}
	return l.overflow.KeywordOnlyStart
}

func (l *Lambda) SetFuncOverflow(dv map[string]Expression, variadic, kwargs *Identifier, keywordOnlyStart int) {
	if dv == nil && variadic == nil && kwargs == nil && keywordOnlyStart == -1 {
		return
	}
	l.overflow = &FuncOverflow{
		DefaultValues:    dv,
		Variadic:         variadic,
		Kwargs:           kwargs,
		KeywordOnlyStart: keywordOnlyStart,
	}
}

// GetPositionalOnly returns the number of leading positional-only parameters
// (0 when the parameter list has no '/' marker).
func (l *Lambda) GetPositionalOnly() int {
	if l.overflow == nil {
		return 0
	}
	return l.overflow.PositionalOnly
}

// SetPositionalOnly records the number of leading positional-only parameters.
func (l *Lambda) SetPositionalOnly(n int) {
	if n <= 0 {
		return
	}
	if l.overflow == nil {
		l.overflow = &FuncOverflow{KeywordOnlyStart: -1}
	}
	l.overflow.PositionalOnly = n
}

func (l *Lambda) expressionNode()      {}
func (l *Lambda) TokenLiteral() string { return "lambda" }
func (l *Lambda) Line() int {
	if line := lineOfIdentifierSlice(l.Parameters); line != 0 {
		return line
	}
	if line := lineOfIdentifier(l.GetVariadic()); line != 0 {
		return line
	}
	if line := lineOfIdentifier(l.GetKwargs()); line != 0 {
		return line
	}
	return lineOfExpr(l.Body)
}

type TupleLiteral struct {
	Elements []Expression
}

func (tl *TupleLiteral) expressionNode()      {}
func (tl *TupleLiteral) TokenLiteral() string { return "(" }
func (tl *TupleLiteral) Line() int            { return lineOfExprSlice(tl.Elements) }

type WithStatement struct {
	Token       LineInfo
	ContextExpr Expression
	Target      *Identifier // optional: 'as' binding
	Body        *BlockStatement
}

func (ws *WithStatement) statementNode()       {}
func (ws *WithStatement) TokenLiteral() string { return "with" }
func (ws *WithStatement) Line() int            { return int(ws.Token.Line) }

// MatchStatement represents a match statement with multiple case clauses
type MatchStatement struct {
	Token   LineInfo   // The 'match' token
	Subject Expression // The expression to match against
	Cases   []*CaseClause
}

func (ms *MatchStatement) statementNode()       {}
func (ms *MatchStatement) TokenLiteral() string { return "match" }
func (ms *MatchStatement) Line() int            { return int(ms.Token.Line) }

// CaseClause represents a single case in a match statement
type CaseClause struct {
	Token     LineInfo   // The 'case' token
	Pattern   Expression // The pattern to match (can be literal, identifier for type, dict, or wildcard)
	Guard     Expression // Optional guard condition (if clause)
	Body      *BlockStatement
	CaptureAs *Identifier // Optional capture variable for the matched value
}

// OrPattern represents a pattern like `case 1 | 2 | 3:`
type OrPattern struct {
	Patterns []Expression
}

func (op *OrPattern) expressionNode()      {}
func (op *OrPattern) TokenLiteral() string { return "|" }
func (op *OrPattern) Line() int            { return lineOfExprSlice(op.Patterns) }

// AsPattern is a sub-pattern whose match is also bound to a name, at any
// depth of a pattern: case {"status": (404 | 410) as code}:
type AsPattern struct {
	Pattern Expression
	Name    *Identifier
}

func (ap *AsPattern) expressionNode()      {}
func (ap *AsPattern) TokenLiteral() string { return "as" }
func (ap *AsPattern) Line() int {
	if line := lineOfExpr(ap.Pattern); line != 0 {
		return line
	}
	return ap.Name.Line()
}

// unpackOutOfOrder reports whether any *unpack is followed by a positional
// argument, i.e. needs interleaving rather than appending.
func unpackOutOfOrder(at []int, positional int) bool {
	for _, a := range at {
		if a != positional {
			return true
		}
	}
	return false
}
