package stdlib

import "github.com/paularlott/scriptling/object"

// Library names as constants for easy reference
const (
	ContextlibLibraryName  = "contextlib"
	DifflibLibraryName     = "difflib"
	IOLibraryName          = "io"
	JSONLibraryName        = "json"
	ReLibraryName          = "re"
	TimeLibraryName        = "time"
	DatetimeLibraryName    = "datetime"
	MathLibraryName        = "math"
	Base64LibraryName      = "base64"
	HashlibLibraryName     = "hashlib"
	HmacLibraryName        = "hmac"
	RandomLibraryName      = "random"
	URLLibLibraryName      = "urllib"
	URLParseLibraryName    = "urllib.parse"
	StringLibraryName      = "string"
	UUIDLibraryName        = "uuid"
	HTMLLibraryName        = "html"
	StatisticsLibraryName  = "statistics"
	FunctoolsLibraryName   = "functools"
	TextwrapLibraryName    = "textwrap"
	ItertoolsLibraryName   = "itertools"
	CollectionsLibraryName = "collections"
	EnumLibraryName        = "enum"
	DataclassesLibraryName = "dataclasses"
	TypingLibraryName      = "typing"
	CSVLibraryName         = "scriptling.csv"
	CSVAliasLibraryName    = "csv"
	XMLLibraryName         = "scriptling.xml"
	XMLAliasLibraryName    = "xml"
	HTMLParserLibraryName  = "html.parser"
	ShlexLibraryName       = "shlex"
	SecretsLibraryName     = "secrets"
	OperatorLibraryName    = "operator"
	ABCLibraryName         = "abc"
	BisectLibraryName      = "bisect"
	HeapqLibraryName       = "heapq"
	DecimalLibraryName     = "decimal"
	ASTLibraryName         = "ast"
	StructLibraryName      = "struct"
	ZoneinfoLibraryName    = "zoneinfo"
	XMLEtreeLibraryName    = "xml.etree"
	ElementTreeLibraryName = "xml.etree.ElementTree"
	PprintLibraryName      = "pprint"
	TracebackLibraryName   = "traceback"
)

// RegisterAll registers all standard libraries
func RegisterAll(p interface{ RegisterLibrary(*object.Library) }) {
	p.RegisterLibrary(JSONLibrary)
	p.RegisterLibrary(ReLibrary)
	p.RegisterLibrary(TimeLibrary)
	p.RegisterLibrary(DatetimeLibrary)
	p.RegisterLibrary(MathLibrary)
	p.RegisterLibrary(Base64Library)
	p.RegisterLibrary(HashlibLibrary)
	p.RegisterLibrary(HmacLibrary)
	p.RegisterLibrary(RandomLibrary)
	p.RegisterLibrary(URLLibLibrary)
	p.RegisterLibrary(URLParseLibrary)
	p.RegisterLibrary(StringLibrary)
	p.RegisterLibrary(UUIDLibrary)
	p.RegisterLibrary(HTMLLibrary)
	p.RegisterLibrary(StatisticsLibrary)
	p.RegisterLibrary(FunctoolsLibrary)
	p.RegisterLibrary(TextwrapLibrary)
	p.RegisterLibrary(ItertoolsLibrary)
	p.RegisterLibrary(CollectionsLibrary)
	p.RegisterLibrary(EnumLibrary)
	p.RegisterLibrary(DataclassesLibrary)
	p.RegisterLibrary(TypingLibrary)
	p.RegisterLibrary(IOLibrary)
	p.RegisterLibrary(ContextlibLibrary)
	p.RegisterLibrary(DifflibLibrary)
	p.RegisterLibrary(MsgpackLibrary)
	p.RegisterLibrary(CopyLibrary)
	p.RegisterLibrary(CSVLibrary)
	p.RegisterLibrary(CSVAliasLibrary)
	p.RegisterLibrary(XMLLibrary)
	p.RegisterLibrary(XMLAliasLibrary)
	p.RegisterLibrary(HTMLParserLibrary)
	p.RegisterLibrary(ShlexLibrary)
	p.RegisterLibrary(SecretsLibrary)
	p.RegisterLibrary(OperatorLibrary)
	p.RegisterLibrary(ABCLibrary)
	p.RegisterLibrary(BisectLibrary)
	p.RegisterLibrary(HeapqLibrary)
	p.RegisterLibrary(DecimalLibrary)
	p.RegisterLibrary(ASTLibrary)
	p.RegisterLibrary(StructLibrary)
	p.RegisterLibrary(ZoneinfoLibrary)
	p.RegisterLibrary(XMLEtreeLibrary)
	p.RegisterLibrary(ElementTreeLibrary)
	p.RegisterLibrary(PprintLibrary)
	p.RegisterLibrary(TracebackLibrary)
}

// LibraryNames returns the names of every library RegisterAll registers, in
// registration order. It is derived from RegisterAll itself, so a library
// added there is listed here without a second list to maintain.
func LibraryNames() []string {
	var c libraryNameCollector
	RegisterAll(&c)
	return c.names
}

type libraryNameCollector struct{ names []string }

func (c *libraryNameCollector) RegisterLibrary(lib *object.Library) {
	c.names = append(c.names, lib.Name())
}
