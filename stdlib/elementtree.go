package stdlib

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// The xml.etree.ElementTree library: Python's element tree API.
//
// It has no file access: parse() and ElementTree.write() take file-like
// objects (io.StringIO, or any object with read() / write()), never paths.
// Parsing uses encoding/xml, which never fetches anything external; DTD
// declarations are skipped and never expanded, so a reference to an entity
// declared there is an error rather than an expansion (no "billion laughs").
// Nesting is capped at maxXMLDepth, as in the xml library, and the tree
// built is charged against the interpreter's memory limit as it grows.

// etField holds an Element's children; tag, attrib, text and tail are
// ordinary instance fields, so scripts read and assign them directly.
const etField = "_etnode"

type etNode struct {
	children []*object.Instance
}

// etParseErrorType is the exception type ParseError raises with.
const etParseErrorType = "ParseError"

var (
	elementClassRef     *object.Class
	elementTreeClassRef *object.Class
)

func init() {
	elementClassRef = ElementClass
	elementTreeClassRef = ElementTreeClass
}

func etParseError(format string, args ...any) object.Object {
	return &object.Exception{
		Message:       fmt.Sprintf(format, args...),
		ExceptionType: etParseErrorType,
		TypeChain:     []string{etParseErrorType, "SyntaxError"},
		Raised:        true,
	}
}

// etParseErrorClass is ParseError, a SyntaxError.
var etParseErrorClass = object.RegisterExceptionClass(&object.Builtin{
	Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if err := errors.NoKwargs(etParseErrorType, kwargs); err != nil {
			return err
		}
		msg := ""
		if len(args) > 0 {
			msg = args[0].Inspect()
			if s, ok := args[0].(*object.String); ok {
				msg = s.StringValue()
			}
		}
		return &object.Exception{Message: msg, ExceptionType: etParseErrorType, TypeChain: []string{etParseErrorType, "SyntaxError"}, Args: args}
	},
	HelpText: "ParseError([message]) - The XML could not be parsed (a SyntaxError)",
	Repr:     "<class 'xml.etree.ElementTree.ParseError'>",
}, etParseErrorType)

// ---------------------------------------------------------------------------
// Element access

func etNodeOf(o object.Object) (*etNode, *object.Instance) {
	inst, ok := o.(*object.Instance)
	if !ok {
		return nil, nil
	}
	w, ok := inst.Field(etField).(*object.ClientWrapper)
	if !ok {
		return nil, nil
	}
	n, _ := w.Client.(*etNode)
	if n == nil {
		return nil, nil
	}
	return n, inst
}

func isElement(o object.Object) bool {
	n, _ := etNodeOf(o)
	return n != nil
}

// initElement makes inst an element with no children, text or tail.
func initElement(inst *object.Instance, tag object.Object, attrib *object.Dict) {
	inst.SetField(etField, &object.ClientWrapper{TypeName: "Element", Client: &etNode{}})
	inst.SetField("tag", tag)
	inst.SetField("attrib", attrib)
	inst.SetField("text", &object.Null{})
	inst.SetField("tail", &object.Null{})
}

func newElement(tag object.Object, attrib *object.Dict) *object.Instance {
	inst := object.NewInstance(elementClassRef)
	initElement(inst, tag, attrib)
	return inst
}

// etTag returns an element's tag as a string; ok is false when it is not
// one (None, or something a script assigned).
func etTag(e *object.Instance) (string, bool) {
	s, ok := e.Field("tag").(*object.String)
	if !ok {
		return "", false
	}
	return s.StringValue(), true
}

// etStrField reads text or tail: the string and true, or "" and false for
// None (or anything that is not a string).
func etStrField(e *object.Instance, name string) (string, bool) {
	s, ok := e.Field(name).(*object.String)
	if !ok {
		return "", false
	}
	return s.StringValue(), true
}

func etAttrib(e *object.Instance) (*object.Dict, object.Object) {
	d, ok := e.Field("attrib").(*object.Dict)
	if !ok {
		return nil, errors.NewTypeErrorTagged("Element.attrib must be a dict, not %s", object.PythonTypeName(e.Field("attrib")))
	}
	return d, nil
}

// etAppend adds a child, checking the grown list against the limits.
func etAppend(n *etNode, child *object.Instance) object.Object {
	if len(n.children) == cap(n.children) {
		if errObj := object.CheckElements(int64(2*len(n.children) + 1)); errObj != nil {
			return errObj
		}
		grown := make([]*object.Instance, len(n.children), 2*len(n.children)+1)
		copy(grown, n.children)
		object.TrackSlice(grown)
		n.children = grown
	}
	n.children = append(n.children, child)
	return nil
}

func etElementArg(fn string, o object.Object) (*etNode, *object.Instance, object.Object) {
	n, inst := etNodeOf(o)
	if n == nil {
		return nil, nil, errors.NewTypeErrorTagged("%s() argument must be xml.etree.ElementTree.Element, not %s", fn, object.PythonTypeName(o))
	}
	return n, inst, nil
}

// etWalker visits elements in document order (an element, then each child's
// subtree), bounding depth so a tree containing itself stops with an error,
// and checking cancellation as it goes.
type etWalker struct {
	ctx    context.Context
	visits int
}

func (w *etWalker) walk(e *object.Instance, depth int, visit func(*object.Instance) object.Object) object.Object {
	if depth > maxXMLDepth {
		return errors.NewRuntimeError("element tree nests more than %d levels deep (does an element contain itself?)", maxXMLDepth)
	}
	if w.visits++; w.visits%1024 == 0 {
		if errObj := libutil.CancelledError(w.ctx); errObj != nil {
			return errObj
		}
	}
	if errObj := visit(e); errObj != nil {
		return errObj
	}
	n, _ := etNodeOf(e)
	if n == nil {
		return nil
	}
	for i := 0; i < len(n.children); i++ {
		if errObj := w.walk(n.children[i], depth+1, visit); errObj != nil {
			return errObj
		}
	}
	return nil
}

// etIter is Element.iter(tag): the element and its descendants whose tag
// matches, in document order.
func etIter(ctx context.Context, e *object.Instance, tag string) ([]*object.Instance, object.Object) {
	match := etTagMatcher(tag)
	var out []*object.Instance
	w := etWalker{ctx: ctx}
	errObj := w.walk(e, 0, func(x *object.Instance) object.Object {
		if match(x) {
			if len(out) == cap(out) {
				if errObj := object.CheckElements(int64(2*len(out) + 1)); errObj != nil {
					return errObj
				}
			}
			out = append(out, x)
		}
		return nil
	})
	return out, errObj
}

// etItertext is "".join-able text of an element: its text, then each child's
// text and tail, in document order.
func etItertext(ctx context.Context, e *object.Instance) ([]string, object.Object) {
	var out []string
	size := 0
	w := etWalker{ctx: ctx}
	var rec func(x *object.Instance, depth int) object.Object
	rec = func(x *object.Instance, depth int) object.Object {
		if depth > maxXMLDepth {
			return errors.NewRuntimeError("element tree nests more than %d levels deep (does an element contain itself?)", maxXMLDepth)
		}
		if w.visits++; w.visits%1024 == 0 {
			if errObj := libutil.CancelledError(ctx); errObj != nil {
				return errObj
			}
		}
		if _, isStr := x.Field("tag").(*object.String); !isStr && x.Field("tag").Type() != object.NULL_OBJ {
			return nil
		}
		add := func(s string) object.Object {
			size += len(s)
			if errObj := object.CheckAllocFor("element text", int64(size)); errObj != nil {
				return errObj
			}
			out = append(out, s)
			return nil
		}
		if t, ok := etStrField(x, "text"); ok && t != "" {
			if errObj := add(t); errObj != nil {
				return errObj
			}
		}
		n, _ := etNodeOf(x)
		if n == nil {
			return nil
		}
		for i := 0; i < len(n.children); i++ {
			c := n.children[i]
			if errObj := rec(c, depth+1); errObj != nil {
				return errObj
			}
			if t, ok := etStrField(c, "tail"); ok && t != "" {
				if errObj := add(t); errObj != nil {
					return errObj
				}
			}
		}
		return nil
	}
	return out, rec(e, 0)
}

func etInstancesList(elems []*object.Instance) *object.List {
	out := make([]object.Object, len(elems))
	object.TrackSlice(out)
	for i, e := range elems {
		out[i] = e
	}
	return &object.List{Elements: out}
}

// ---------------------------------------------------------------------------
// ElementPath

// etTagMatcher returns the test for a tag in iter() and paths: "*" or ""
// matches every element; {*}name, {}*, {uri}* and {*}* are the namespace
// wildcards; anything else must equal the tag ({}name is name).
func etTagMatcher(tag string) func(*object.Instance) bool {
	switch {
	case tag == "" || tag == "*":
		return func(*object.Instance) bool { return true }
	case tag == "{*}*":
		return func(e *object.Instance) bool { _, ok := etTag(e); return ok }
	case tag == "{}*":
		return func(e *object.Instance) bool {
			t, ok := etTag(e)
			return ok && !strings.HasPrefix(t, "{")
		}
	case strings.HasPrefix(tag, "{*}"):
		local := tag[3:]
		suffix := "}" + local
		return func(e *object.Instance) bool {
			t, ok := etTag(e)
			return ok && (t == local || strings.HasSuffix(t, suffix))
		}
	case strings.HasPrefix(tag, "{") && strings.HasSuffix(tag, "}*"):
		ns := tag[:len(tag)-1]
		return func(e *object.Instance) bool {
			t, ok := etTag(e)
			return ok && strings.HasPrefix(t, ns)
		}
	}
	tag = strings.TrimPrefix(tag, "{}")
	return func(e *object.Instance) bool {
		t, ok := etTag(e)
		return ok && t == tag
	}
}

type etToken struct{ op, tag string }

const etOpChars = "/.*:[]()@="

// etTokenize splits a path as ElementPath's tokenizer does, resolving
// prefix:name through namespaces (and unprefixed names through its ""
// entry, the default namespace, except attribute names).
func etTokenize(path string, namespaces map[string]string) ([]etToken, object.Object) {
	var toks []etToken
	parsingAttr := false
	for i := 0; i < len(path); {
		c := path[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
			continue
		case c == '\'' || c == '"':
			j := strings.IndexByte(path[i+1:], c)
			if j < 0 {
				return nil, errors.NewSyntaxError("invalid path: unterminated string")
			}
			toks = append(toks, etToken{op: path[i : i+j+2]})
			i += j + 2
			parsingAttr = false
			continue
		}
		op := ""
		for _, two := range []string{"::", "//", "..", "()", "!="} {
			if strings.HasPrefix(path[i:], two) {
				op = two
				break
			}
		}
		if op == "" && strings.IndexByte(etOpChars, c) >= 0 {
			op = path[i : i+1]
		}
		if op != "" {
			toks = append(toks, etToken{op: op})
			i += len(op)
			parsingAttr = op == "@"
			continue
		}
		// A tag: an optional {uri} then characters up to the next operator.
		j := i
		if c == '{' {
			k := strings.IndexByte(path[i:], '}')
			if k < 0 {
				return nil, errors.NewSyntaxError("invalid path: unterminated namespace")
			}
			j = i + k + 1
		}
		for j < len(path) && strings.IndexByte("/[]()@!= \t\n\r", path[j]) < 0 {
			j++
		}
		tag := path[i:j]
		i = j
		if tag != "" && tag[0] != '{' {
			if prefix, local, ok := strings.Cut(tag, ":"); ok {
				uri, found := namespaces[prefix]
				if !found {
					return nil, errors.NewSyntaxError("prefix %s not found in prefix map", object.ReprString(prefix))
				}
				tag = "{" + uri + "}" + local
			} else if def := namespaces[""]; def != "" && !parsingAttr {
				tag = "{" + def + "}" + tag
			}
		}
		toks = append(toks, etToken{tag: tag})
		parsingAttr = false
	}
	return toks, nil
}

// etPath is a compiled path: steps applied in turn to the element list.
type etPath struct {
	steps []etStep
}

type etPathCtx struct {
	ctx     context.Context
	root    *object.Instance
	parents map[*object.Instance]*object.Instance
}

// parentMap maps each element under the root to its parent, built once.
func (pc *etPathCtx) parentMap() (map[*object.Instance]*object.Instance, object.Object) {
	if pc.parents != nil {
		return pc.parents, nil
	}
	m := map[*object.Instance]*object.Instance{}
	w := etWalker{ctx: pc.ctx}
	errObj := w.walk(pc.root, 0, func(e *object.Instance) object.Object {
		n, _ := etNodeOf(e)
		if n == nil {
			return nil
		}
		for _, c := range n.children {
			m[c] = e
		}
		return nil
	})
	if errObj != nil {
		return nil, errObj
	}
	pc.parents = m
	return m, nil
}

type etStep func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object)

func etChildren(e *object.Instance) []*object.Instance {
	n, _ := etNodeOf(e)
	if n == nil {
		return nil
	}
	return n.children
}

func etGrow(out []*object.Instance) object.Object {
	if len(out) == cap(out) {
		return object.CheckElements(int64(2*len(out) + 1))
	}
	return nil
}

func etCompilePath(path string, namespaces map[string]string) (*etPath, object.Object) {
	if strings.HasPrefix(path, "/") {
		return nil, errors.NewSyntaxError("cannot use absolute path on element")
	}
	if strings.HasSuffix(path, "/") {
		path += "*"
	}
	toks, errObj := etTokenize(path, namespaces)
	if errObj != nil {
		return nil, errObj
	}
	if len(toks) == 0 {
		return nil, errors.NewSyntaxError("invalid path")
	}
	p := &etPath{}
	pos := 0
	next := func() (etToken, bool) {
		if pos >= len(toks) {
			return etToken{}, false
		}
		t := toks[pos]
		pos++
		return t, true
	}
	tok, _ := next()
	for {
		step, errObj := etCompileStep(tok, next)
		if errObj != nil {
			return nil, errObj
		}
		p.steps = append(p.steps, step)
		var ok bool
		if tok, ok = next(); !ok {
			break
		}
		if tok.op == "/" {
			if tok, ok = next(); !ok {
				break
			}
		}
	}
	return p, nil
}

func etCompileStep(tok etToken, next func() (etToken, bool)) (etStep, object.Object) {
	switch tok.op {
	case "":
		match := etTagMatcher(tok.tag)
		if tok.tag == "" || tok.tag == "*" {
			match = func(*object.Instance) bool { return false }
		}
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			var out []*object.Instance
			for _, e := range in {
				for _, c := range etChildren(e) {
					if match(c) {
						if errObj := etGrow(out); errObj != nil {
							return nil, errObj
						}
						out = append(out, c)
					}
				}
			}
			return out, nil
		}, nil
	case "*":
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			var out []*object.Instance
			for _, e := range in {
				for _, c := range etChildren(e) {
					if errObj := etGrow(out); errObj != nil {
						return nil, errObj
					}
					out = append(out, c)
				}
			}
			return out, nil
		}, nil
	case ".":
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			return in, nil
		}, nil
	case "..":
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			parents, errObj := pc.parentMap()
			if errObj != nil {
				return nil, errObj
			}
			seen := map[*object.Instance]bool{}
			var out []*object.Instance
			for _, e := range in {
				if p, ok := parents[e]; ok && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
			return out, nil
		}, nil
	case "//":
		t, ok := next()
		tag := ""
		switch {
		case ok && t.op == "*":
			tag = "*"
		case ok && t.op == "":
			tag = t.tag
		default:
			return nil, errors.NewSyntaxError("invalid descendant")
		}
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			var out []*object.Instance
			for _, e := range in {
				found, errObj := etIter(pc.ctx, e, tag)
				if errObj != nil {
					return nil, errObj
				}
				for _, d := range found {
					if d != e {
						if errObj := etGrow(out); errObj != nil {
							return nil, errObj
						}
						out = append(out, d)
					}
				}
			}
			return out, nil
		}, nil
	case "[":
		return etCompilePredicate(next)
	}
	return nil, errors.NewSyntaxError("invalid path")
}

func etIsIndex(s string) bool {
	s = strings.TrimPrefix(s, "-")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// etFilter keeps the elements keep accepts, checking cancellation as it goes.
func etFilter(keep func(pc *etPathCtx, e *object.Instance) (bool, object.Object)) etStep {
	return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
		var out []*object.Instance
		for i, e := range in {
			if (i+1)%1024 == 0 {
				if errObj := libutil.CancelledError(pc.ctx); errObj != nil {
					return nil, errObj
				}
			}
			ok, errObj := keep(pc, e)
			if errObj != nil {
				return nil, errObj
			}
			if ok {
				out = append(out, e)
			}
		}
		return out, nil
	}
}

func etGetAttr(e *object.Instance, key string) (string, bool) {
	d, ok := e.Field("attrib").(*object.Dict)
	if !ok {
		return "", false
	}
	pair, ok := d.Lookup(object.DictKey(object.NewString(key)))
	if !ok {
		return "", false
	}
	s, ok := pair.Value.(*object.String)
	if !ok {
		return pair.Value.Inspect(), true
	}
	return s.StringValue(), true
}

func etJoinedText(pc *etPathCtx, e *object.Instance) (string, object.Object) {
	parts, errObj := etItertext(pc.ctx, e)
	if errObj != nil {
		return "", errObj
	}
	return strings.Join(parts, ""), nil
}

// etCompilePredicate ports ElementPath's prepare_predicate.
func etCompilePredicate(next func() (etToken, bool)) (etStep, object.Object) {
	var sig strings.Builder
	var pred []string
	for {
		t, ok := next()
		if !ok {
			return nil, errors.NewSyntaxError("invalid predicate")
		}
		if t.op == "]" {
			break
		}
		if t.op != "" && (t.op[0] == '\'' || t.op[0] == '"') {
			t = etToken{op: "'", tag: t.op[1 : len(t.op)-1]}
		}
		if t.op == "" {
			sig.WriteByte('-')
		} else {
			sig.WriteString(t.op)
		}
		pred = append(pred, t.tag)
	}
	s := sig.String()
	switch {
	case s == "@-":
		key := pred[1]
		return etFilter(func(pc *etPathCtx, e *object.Instance) (bool, object.Object) {
			_, ok := etGetAttr(e, key)
			return ok, nil
		}), nil
	case s == "@-='" || s == "@-!='":
		key, value, eq := pred[1], pred[len(pred)-1], s == "@-='"
		return etFilter(func(pc *etPathCtx, e *object.Instance) (bool, object.Object) {
			v, ok := etGetAttr(e, key)
			if eq {
				return ok && v == value, nil
			}
			return !ok || v != value, nil
		}), nil
	case s == "-" && !etIsIndex(pred[0]):
		match := etTagMatcher(pred[0])
		return etFilter(func(pc *etPathCtx, e *object.Instance) (bool, object.Object) {
			for _, c := range etChildren(e) {
				if match(c) {
					return true, nil
				}
			}
			return false, nil
		}), nil
	case s == ".='" || s == ".!='" || (s == "-='" || s == "-!='") && !etIsIndex(pred[0]):
		tag, value, eq := pred[0], pred[len(pred)-1], !strings.Contains(s, "!")
		var match func(*object.Instance) bool
		if tag != "" {
			match = etTagMatcher(tag)
		}
		return etFilter(func(pc *etPathCtx, e *object.Instance) (bool, object.Object) {
			if match == nil {
				t, errObj := etJoinedText(pc, e)
				return (t == value) == eq, errObj
			}
			for _, c := range etChildren(e) {
				if !match(c) {
					continue
				}
				t, errObj := etJoinedText(pc, c)
				if errObj != nil {
					return false, errObj
				}
				if (t == value) == eq {
					return true, nil
				}
			}
			return false, nil
		}), nil
	case s == "-" || s == "-()" || s == "-()-":
		var index int
		if s == "-" {
			if _, err := fmt.Sscanf(pred[0], "%d", &index); err != nil {
				return nil, errors.NewSyntaxError("invalid predicate")
			}
			index--
			if index < 0 {
				return nil, errors.NewSyntaxError("XPath position >= 1 expected")
			}
		} else {
			if pred[0] != "last" {
				return nil, errors.NewSyntaxError("unsupported function")
			}
			index = -1
			if s == "-()-" {
				if !etIsIndex(pred[2]) {
					return nil, errors.NewSyntaxError("unsupported expression")
				}
				fmt.Sscanf(pred[2], "%d", &index)
				index--
				if index > -2 {
					return nil, errors.NewSyntaxError("XPath offset from last() must be negative")
				}
			}
		}
		type siblings struct {
			parent *object.Instance
			tag    string
		}
		return func(pc *etPathCtx, in []*object.Instance) ([]*object.Instance, object.Object) {
			parents, errObj := pc.parentMap()
			if errObj != nil {
				return nil, errObj
			}
			// As in CPython, each parent's children with a tag are listed
			// once per pass, not once per element tested.
			same := map[siblings][]*object.Instance{}
			return etFilter(func(pc *etPathCtx, e *object.Instance) (bool, object.Object) {
				parent, ok := parents[e]
				if !ok {
					return false, nil
				}
				tag, _ := etTag(e)
				k := siblings{parent, tag}
				elems, ok := same[k]
				if !ok {
					for _, c := range etChildren(parent) {
						if t, ok := etTag(c); ok && t == tag {
							elems = append(elems, c)
						}
					}
					same[k] = elems
				}
				i := index
				if i < 0 {
					i += len(elems)
				}
				return i >= 0 && i < len(elems) && elems[i] == e, nil
			})(pc, in)
		}, nil
	}
	return nil, errors.NewSyntaxError("invalid predicate")
}

// etFindAll runs path from elem.
func etFindAll(ctx context.Context, elem *object.Instance, path string, nsObj object.Object) ([]*object.Instance, object.Object) {
	ns, errObj := etNamespacesArg(nsObj)
	if errObj != nil {
		return nil, errObj
	}
	p, errObj := etCompilePath(path, ns)
	if errObj != nil {
		return nil, errObj
	}
	pc := &etPathCtx{ctx: ctx, root: elem}
	cur := []*object.Instance{elem}
	for _, step := range p.steps {
		if cur, errObj = step(pc, cur); errObj != nil {
			return nil, errObj
		}
		if errObj := libutil.CancelledError(ctx); errObj != nil {
			return nil, errObj
		}
	}
	return cur, nil
}

func etNamespacesArg(o object.Object) (map[string]string, object.Object) {
	if o == nil || o.Type() == object.NULL_OBJ {
		return nil, nil
	}
	d, ok := o.(*object.Dict)
	if !ok {
		return nil, errors.NewTypeErrorTagged("namespaces must be a dict, not %s", object.PythonTypeName(o))
	}
	m := map[string]string{}
	for _, pair := range d.OrderedPairs() {
		k, ok1 := pair.Key.(*object.String)
		v, ok2 := pair.Value.(*object.String)
		if !ok1 || !ok2 {
			return nil, errors.NewTypeErrorTagged("namespaces must map str prefixes to str URIs")
		}
		m[k.StringValue()] = v.StringValue()
	}
	return m, nil
}

// ---------------------------------------------------------------------------
// Parsing

// etCharsetReader lets a document declare its encoding. Text from a str is
// already decoded, so any declaration is accepted as is; bytes may be
// UTF-8, ASCII or Latin-1.
func etCharsetReader(fromStr bool) func(string, io.Reader) (io.Reader, error) {
	return func(label string, input io.Reader) (io.Reader, error) {
		if fromStr {
			return input, nil
		}
		switch strings.ToLower(label) {
		case "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		case "iso-8859-1", "latin-1", "latin1", "iso8859-1", "l1":
			data, err := io.ReadAll(input)
			if err != nil {
				return nil, err
			}
			var b strings.Builder
			for _, c := range data {
				b.WriteRune(rune(c))
			}
			return strings.NewReader(b.String()), nil
		}
		return nil, fmt.Errorf("unsupported encoding %q (decode the bytes to str first)", label)
	}
}

const xmlNamespaceURI = "http://www.w3.org/XML/1998/namespace"

type etOpen struct {
	elem  *object.Instance
	raw   xml.Name
	scope map[string]string // prefixes this element declared
}

// etParse builds an element tree from a document.
func etParse(ctx context.Context, data string, fromStr bool) (*object.Instance, object.Object) {
	if fromStr {
		data = strings.TrimPrefix(data, "\xef\xbb\xbf")
	}
	dec := xml.NewDecoder(strings.NewReader(data))
	dec.Strict = true
	dec.CharsetReader = etCharsetReader(fromStr)
	budget := libutil.NewNativeBudget(ctx, "XML tree")

	var (
		root    *object.Instance
		stack   []etOpen
		pending strings.Builder
		last    *object.Instance
		tail    bool
	)
	syntaxErr := func(msg string) object.Object {
		line, col := dec.InputPos()
		return etParseError("%s: line %d, column %d", msg, line, col)
	}
	lookup := func(prefix string) (string, bool) {
		if prefix == "xml" {
			return xmlNamespaceURI, true
		}
		for i := len(stack) - 1; i >= 0; i-- {
			if uri, ok := stack[i].scope[prefix]; ok {
				return uri, true
			}
		}
		return "", prefix == ""
	}
	flush := func() {
		if last == nil || pending.Len() == 0 {
			pending.Reset()
			return
		}
		field := "text"
		if tail {
			field = "tail"
		}
		last.SetField(field, object.NewString(pending.String()))
		pending.Reset()
	}

	for {
		tok, err := dec.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			if se, ok := err.(*xml.SyntaxError); ok {
				return nil, etParseError("%s: line %d", se.Msg, se.Line)
			}
			return nil, syntaxErr(err.Error())
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(stack) >= maxXMLDepth {
				return nil, etParseError("%s", errXMLTooDeep.Error())
			}
			if len(stack) == 0 && root != nil {
				return nil, syntaxErr("junk after document element")
			}
			var scope map[string]string
			for _, a := range t.Attr {
				switch {
				case a.Name.Space == "xmlns":
					if scope == nil {
						scope = map[string]string{}
					}
					scope[a.Name.Local] = a.Value
				case a.Name.Space == "" && a.Name.Local == "xmlns":
					if scope == nil {
						scope = map[string]string{}
					}
					scope[""] = a.Value
				}
			}
			stack = append(stack, etOpen{raw: t.Name, scope: scope})
			uri, ok := lookup(t.Name.Space)
			if !ok {
				return nil, syntaxErr("unbound prefix " + object.ReprString(t.Name.Space))
			}
			tag := t.Name.Local
			if uri != "" {
				tag = "{" + uri + "}" + tag
			}
			attrib := object.NewDictSized(len(t.Attr))
			size := 256 + len(tag)
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || a.Name.Space == "" && a.Name.Local == "xmlns" {
					continue
				}
				name := a.Name.Local
				if a.Name.Space != "" {
					auri, ok := lookup(a.Name.Space)
					if !ok || auri == "" {
						return nil, syntaxErr("unbound prefix " + object.ReprString(a.Name.Space))
					}
					name = "{" + auri + "}" + name
				}
				key := object.NewString(name)
				canon := object.DictKey(key)
				if attrib.Has(canon) {
					return nil, syntaxErr("duplicate attribute " + object.ReprString(name))
				}
				attrib.Store(canon, key, object.NewString(a.Value))
				size += 64 + len(name) + len(a.Value)
			}
			if errObj := budget.Add(size); errObj != nil {
				return nil, errObj
			}
			flush()
			elem := newElement(object.NewString(tag), attrib)
			if len(stack) == 1 {
				root = elem
			} else {
				parent, _ := etNodeOf(stack[len(stack)-2].elem)
				if errObj := etAppend(parent, elem); errObj != nil {
					return nil, errObj
				}
			}
			stack[len(stack)-1].elem = elem
			last, tail = elem, false
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, syntaxErr("unexpected end tag")
			}
			top := stack[len(stack)-1]
			if top.raw != t.Name {
				return nil, syntaxErr("mismatched tag")
			}
			flush()
			stack = stack[:len(stack)-1]
			last, tail = top.elem, true
		case xml.CharData:
			if len(stack) == 0 {
				if len(strings.TrimSpace(string(t))) > 0 {
					if root == nil {
						return nil, syntaxErr("syntax error: text before the document element")
					}
					return nil, syntaxErr("junk after document element")
				}
				continue
			}
			if errObj := budget.Add(len(t)); errObj != nil {
				return nil, errObj
			}
			pending.Write(t)
		}
	}
	if len(stack) > 0 {
		return nil, syntaxErr("no element found: unclosed element " + object.ReprString(stack[len(stack)-1].raw.Local))
	}
	if root == nil {
		return nil, syntaxErr("no element found")
	}
	return root, nil
}

// etSourceText reads the document from a str or bytes value.
func etSourceText(fn string, o object.Object) (string, bool, object.Object) {
	switch v := o.(type) {
	case *object.String:
		return v.StringValue(), true, nil
	case *object.Bytes:
		return string(v.BytesValue()), false, nil
	}
	return "", false, errors.NewTypeErrorTagged("%s() argument must be str or bytes, not %s", fn, object.PythonTypeName(o))
}

// etNoPathError explains that a path cannot be used.
func etNoPathError(fn string) object.Object {
	return errors.NewTypeErrorTagged("%s() needs a file-like object with %s, not a path: xml.etree.ElementTree has no file access. "+
		"Read the file yourself (for example with os.read_file(), where the host allows it) and use fromstring(), or wrap the text in io.StringIO",
		fn, map[string]string{"parse": "read()", "write": "write()"}[fn])
}

// etReadSource calls source.read() and returns the text.
func etReadSource(ctx context.Context, source object.Object) (string, bool, object.Object) {
	switch source.(type) {
	case *object.String, *object.Bytes:
		return "", false, etNoPathError("parse")
	}
	ops := evaliface.OperatorsFromContext(ctx)
	if ops == nil {
		return "", false, errors.NewError("evaluator not available in context")
	}
	read := ops.GetAttr(ctx, source, "read")
	if isLiteralError(read) {
		return "", false, errors.NewTypeErrorTagged("parse() needs a file-like object with read(), not %s", object.PythonTypeName(source))
	}
	res := callCallable(ctx, read)
	if isLiteralError(res) {
		return "", false, res
	}
	return etSourceText("read", res)
}

// ---------------------------------------------------------------------------
// Serialization

var etWellKnownNamespaces = map[string]string{
	xmlNamespaceURI:                               "xml",
	"http://www.w3.org/1999/xhtml":                "html",
	"http://www.w3.org/1999/02/22-rdf-syntax-ns#": "rdf",
	"http://schemas.xmlsoap.org/wsdl/":            "wsdl",
	"http://www.w3.org/2001/XMLSchema":            "xs",
	"http://www.w3.org/2001/XMLSchema-instance":   "xsi",
	"http://purl.org/dc/elements/1.1/":            "dc",
}

var etHTMLEmpty = map[string]bool{
	"area": true, "base": true, "basefont": true, "br": true, "col": true, "embed": true,
	"frame": true, "hr": true, "img": true, "input": true, "isindex": true, "link": true,
	"meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

var (
	etEscapeCData    = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	etEscapeAttrib   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\r", "&#13;", "\n", "&#10;", "\t", "&#09;")
	etEscapeAttrHTML = strings.NewReplacer("&", "&amp;", ">", "&gt;", `"`, "&quot;")
)

type etWriter struct {
	ctx    context.Context
	b      strings.Builder
	qnames map[string]string
	ns     map[string]string // uri -> prefix
	html   bool
	short  bool
	count  int
}

func etSerializationError(v object.Object) object.Object {
	return errors.NewTypeErrorTagged("cannot serialize %s (type %s)", v.Inspect(), object.PythonTypeName(v))
}

func (w *etWriter) check() object.Object {
	if w.count++; w.count%256 == 0 {
		if errObj := libutil.CancelledError(w.ctx); errObj != nil {
			return errObj
		}
	}
	return object.CheckAllocFor("serialized XML", int64(w.b.Len()))
}

func (w *etWriter) addQName(q string) object.Object {
	if _, ok := w.qnames[q]; ok {
		return nil
	}
	if !strings.HasPrefix(q, "{") {
		w.qnames[q] = q
		return nil
	}
	i := strings.LastIndexByte(q, '}')
	if i < 0 {
		return errors.NewValueError("invalid qualified name %s", object.ReprString(q))
	}
	uri, local := q[1:i], q[i+1:]
	prefix, ok := w.ns[uri]
	if !ok {
		prefix, ok = etWellKnownNamespaces[uri]
		if !ok {
			prefix = fmt.Sprintf("ns%d", len(w.ns))
		}
		if prefix != "xml" {
			w.ns[uri] = prefix
		}
	}
	if prefix != "" {
		w.qnames[q] = prefix + ":" + local
	} else {
		w.qnames[q] = local
	}
	return nil
}

// collectNamespaces is ElementTree's _namespaces: a qualified name for
// every tag and attribute, and the prefixes to declare.
func (w *etWriter) collectNamespaces(root *object.Instance) object.Object {
	walker := etWalker{ctx: w.ctx}
	return walker.walk(root, 0, func(e *object.Instance) object.Object {
		switch tag := e.Field("tag").(type) {
		case *object.String:
			if errObj := w.addQName(tag.StringValue()); errObj != nil {
				return errObj
			}
		case *object.Null:
		default:
			return etSerializationError(tag)
		}
		attrib, errObj := etAttrib(e)
		if errObj != nil {
			return errObj
		}
		for _, pair := range attrib.OrderedPairs() {
			k, ok := pair.Key.(*object.String)
			if !ok {
				return etSerializationError(pair.Key)
			}
			if errObj := w.addQName(k.StringValue()); errObj != nil {
				return errObj
			}
		}
		return nil
	})
}

func (w *etWriter) writeElem(e *object.Instance, depth int, top bool) object.Object {
	if depth > maxXMLDepth {
		return errors.NewRuntimeError("element tree nests more than %d levels deep (does an element contain itself?)", maxXMLDepth)
	}
	if errObj := w.check(); errObj != nil {
		return errObj
	}
	tagObj := e.Field("tag")
	text, hasText := "", false
	switch t := e.Field("text").(type) {
	case *object.String:
		text, hasText = t.StringValue(), true
	case *object.Null:
	default:
		return etSerializationError(t)
	}
	children := etChildren(e)
	if tagObj.Type() == object.NULL_OBJ {
		if hasText {
			w.writeText(text, "")
		}
		for _, c := range children {
			if errObj := w.writeElem(c, depth+1, false); errObj != nil {
				return errObj
			}
		}
	} else {
		tag := w.qnames[tagObj.(*object.String).StringValue()]
		w.b.WriteByte('<')
		w.b.WriteString(tag)
		if top && len(w.ns) > 0 {
			type decl struct{ uri, prefix string }
			decls := make([]decl, 0, len(w.ns))
			for uri, prefix := range w.ns {
				decls = append(decls, decl{uri, prefix})
			}
			for i := 1; i < len(decls); i++ {
				for j := i; j > 0 && decls[j].prefix < decls[j-1].prefix; j-- {
					decls[j], decls[j-1] = decls[j-1], decls[j]
				}
			}
			for _, d := range decls {
				w.b.WriteString(" xmlns")
				if d.prefix != "" {
					w.b.WriteString(":" + d.prefix)
				}
				w.b.WriteString(`="` + etEscapeAttrib.Replace(d.uri) + `"`)
			}
		}
		attrib, errObj := etAttrib(e)
		if errObj != nil {
			return errObj
		}
		for _, pair := range attrib.OrderedPairs() {
			k := pair.Key.(*object.String).StringValue()
			v, ok := pair.Value.(*object.String)
			if !ok {
				return etSerializationError(pair.Value)
			}
			w.b.WriteString(" " + w.qnames[k] + `="`)
			if w.html {
				w.b.WriteString(etEscapeAttrHTML.Replace(v.StringValue()))
			} else {
				w.b.WriteString(etEscapeAttrib.Replace(v.StringValue()))
			}
			w.b.WriteByte('"')
		}
		ltag := strings.ToLower(tag)
		switch {
		case w.html:
			w.b.WriteByte('>')
			if hasText {
				w.writeText(text, ltag)
			}
			for _, c := range children {
				if errObj := w.writeElem(c, depth+1, false); errObj != nil {
					return errObj
				}
			}
			if !etHTMLEmpty[ltag] {
				w.b.WriteString("</" + tag + ">")
			}
		case hasText && text != "" || len(children) > 0 || !w.short:
			w.b.WriteByte('>')
			if hasText {
				w.writeText(text, "")
			}
			for _, c := range children {
				if errObj := w.writeElem(c, depth+1, false); errObj != nil {
					return errObj
				}
			}
			w.b.WriteString("</" + tag + ">")
		default:
			w.b.WriteString(" />")
		}
	}
	switch t := e.Field("tail").(type) {
	case *object.String:
		w.writeText(t.StringValue(), "")
	case *object.Null:
	default:
		return etSerializationError(t)
	}
	return nil
}

func (w *etWriter) writeText(s, ltag string) {
	if w.html && (ltag == "script" || ltag == "style") {
		w.b.WriteString(s)
		return
	}
	w.b.WriteString(etEscapeCData.Replace(s))
}

// etToString serializes elem as tostring() does with encoding "unicode".
func etToString(ctx context.Context, elem *object.Instance, method string, short bool) (string, object.Object) {
	switch method {
	case "text":
		parts, errObj := etItertext(ctx, elem)
		if errObj != nil {
			return "", errObj
		}
		return strings.Join(parts, ""), nil
	case "xml", "html":
	default:
		return "", errors.NewValueError("unknown method %s", object.ReprString(method))
	}
	w := &etWriter{ctx: ctx, qnames: map[string]string{}, ns: map[string]string{}, html: method == "html", short: short}
	if errObj := w.collectNamespaces(elem); errObj != nil {
		return "", errObj
	}
	if errObj := w.writeElem(elem, 0, true); errObj != nil {
		return "", errObj
	}
	return w.b.String(), nil
}

// etEncode turns serialized text into tostring()'s result for encoding:
// str for "unicode", else bytes, with characters the encoding lacks written
// as character references, and the XML declaration when asked for (or, by
// default, for encodings other than UTF-8 and ASCII).
func etEncode(text, encoding string, decl object.Object, method string) object.Object {
	enc := strings.ToLower(encoding)
	limit := rune(-1)
	switch enc {
	case "unicode":
	case "utf-8", "utf8":
	case "us-ascii", "ascii":
		limit = 0x7f
	case "iso-8859-1", "latin-1", "latin1":
		limit = 0xff
	default:
		return errors.NewLookupError("unknown encoding: %s", encoding)
	}
	writeDecl := false
	if method == "xml" {
		if decl != nil && decl.Type() != object.NULL_OBJ {
			writeDecl = isTruthy(decl)
		} else {
			writeDecl = enc != "utf-8" && enc != "utf8" && enc != "us-ascii" && enc != "unicode"
		}
	}
	if writeDecl {
		declared := encoding
		if enc == "unicode" {
			declared = "utf-8"
		}
		text = "<?xml version='1.0' encoding='" + declared + "'?>\n" + text
	}
	if enc == "unicode" {
		return object.NewString(text)
	}
	if limit < 0 {
		return object.NewBytes([]byte(text))
	}
	var out []byte
	for _, r := range text {
		if r <= limit {
			out = append(out, byte(r))
		} else {
			out = fmt.Appendf(out, "&#%d;", r)
		}
	}
	if errObj := object.CheckAllocFor("serialized XML", int64(len(out))); errObj != nil {
		return errObj
	}
	return object.NewBytes(out)
}

// etSerialize implements tostring() and ElementTree.write().
func etSerialize(ctx context.Context, elem *object.Instance, encoding string, method string, decl object.Object, short bool) object.Object {
	text, errObj := etToString(ctx, elem, method, short)
	if errObj != nil {
		return errObj
	}
	return etEncode(text, encoding, decl, method)
}

// ---------------------------------------------------------------------------
// indent

func etIndent(ctx context.Context, root *object.Instance, space string, level int) object.Object {
	if len(etChildren(root)) == 0 {
		return nil
	}
	indentations := []string{"\n" + strings.Repeat(space, level)}
	w := etWalker{ctx: ctx}
	var rec func(e *object.Instance, lvl int) object.Object
	rec = func(e *object.Instance, lvl int) object.Object {
		if lvl > maxXMLDepth {
			return errors.NewRuntimeError("element tree nests more than %d levels deep (does an element contain itself?)", maxXMLDepth)
		}
		if w.visits++; w.visits%1024 == 0 {
			if errObj := libutil.CancelledError(ctx); errObj != nil {
				return errObj
			}
		}
		child := lvl + 1
		if child >= len(indentations) {
			next := indentations[lvl] + space
			if errObj := object.CheckAllocFor("indentation", int64(len(next))); errObj != nil {
				return errObj
			}
			indentations = append(indentations, next)
		}
		childIndent := object.NewString(indentations[child])
		if t, _ := etStrField(e, "text"); strings.TrimSpace(t) == "" {
			e.SetField("text", childIndent)
		}
		children := etChildren(e)
		for _, c := range children {
			if len(etChildren(c)) > 0 {
				if errObj := rec(c, child); errObj != nil {
					return errObj
				}
			}
			if t, _ := etStrField(c, "tail"); strings.TrimSpace(t) == "" {
				c.SetField("tail", childIndent)
			}
		}
		last := children[len(children)-1]
		if t, _ := etStrField(last, "tail"); strings.TrimSpace(t) == "" {
			last.SetField("tail", object.NewString(indentations[lvl]))
		}
		return nil
	}
	return rec(root, 0)
}

// ---------------------------------------------------------------------------
// Element class

// etMethod adapts an Element method; nargs < 0 skips the count check, and
// kw lists the keywords it takes (nil: none).
func etMethod(name string, minArgs, maxArgs int, kw []string, fn func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object) *object.Builtin {
	return &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if kw == nil {
			if err := errors.NoKwargs(name, kwargs); err != nil {
				return err
			}
		} else if kwargs.Len() > 0 {
			if err := errors.CheckKwargs(name, kwargs, kw...); err != nil {
				return err
			}
		}
		if len(args) < 1 {
			return errors.NewTypeErrorTagged("%s() needs an Element", name)
		}
		n, self := etNodeOf(args[0])
		if n == nil {
			return errors.NewTypeErrorTagged("descriptor '%s' requires a 'xml.etree.ElementTree.Element' object", name)
		}
		args = args[1:]
		if len(args) < minArgs || maxArgs >= 0 && len(args) > maxArgs {
			if minArgs == maxArgs {
				return errors.NewTypeErrorTagged("%s() takes exactly %d argument(s) (%d given)", name, minArgs, len(args))
			}
			return errors.NewTypeErrorTagged("%s() takes from %d to %d arguments (%d given)", name, minArgs, maxArgs, len(args))
		}
		return fn(ctx, n, self, args, kwargs)
	}}
}

// etPathArgs binds (path, namespaces=None) or (path, default=None,
// namespaces=None) for findtext.
func etPathArgs(fn string, names []string, args []object.Object, kwargs object.Kwargs) (string, []object.Object, object.Object) {
	vals, errObj := bindDatetimeArgs(fn, names, 1, args, kwargs)
	if errObj != nil {
		return "", nil, errObj
	}
	ps, ok := vals[0].(*object.String)
	if !ok {
		return "", nil, errors.NewTypeErrorTagged("%s() path must be str, not %s", fn, object.PythonTypeName(vals[0]))
	}
	return ps.StringValue(), vals, nil
}

func etFindFirst(ctx context.Context, self *object.Instance, path string, ns object.Object) (*object.Instance, object.Object) {
	found, errObj := etFindAll(ctx, self, path, ns)
	if errObj != nil || len(found) == 0 {
		return nil, errObj
	}
	return found[0], nil
}

func etFindText(ctx context.Context, self *object.Instance, path string, def, ns object.Object) object.Object {
	e, errObj := etFindFirst(ctx, self, path, ns)
	if errObj != nil {
		return errObj
	}
	if e == nil {
		if def == nil {
			return &object.Null{}
		}
		return def
	}
	if t, ok := etStrField(e, "text"); ok {
		return object.NewString(t)
	}
	return object.NewString("")
}

func etIndexArg(n *etNode, o object.Object) (int, object.Object) {
	i, ok := o.(*object.Integer)
	if !ok {
		return 0, errors.NewTypeErrorTagged("element indices must be integers, not %s", object.PythonTypeName(o))
	}
	idx := i.IntValue()
	if idx < 0 {
		idx += int64(len(n.children))
	}
	if idx < 0 || idx >= int64(len(n.children)) {
		return 0, errors.NewIndexError("child index out of range")
	}
	return int(idx), nil
}

// etMakeAttrib builds an element's attrib from attrib={} and **extra.
func etMakeAttrib(ctx context.Context, fn string, attribObj object.Object, extra object.Kwargs, skip string) (*object.Dict, object.Object) {
	d := object.NewDict()
	if attribObj != nil {
		src, ok := attribObj.(*object.Dict)
		if !ok {
			return nil, errors.NewTypeErrorTagged("%s() attrib must be dict, not %s", fn, object.PythonTypeName(attribObj))
		}
		for _, pair := range src.OrderedPairs() {
			canon, errObj := object.HashKey(ctx, pair.Key)
			if errObj != nil {
				return nil, errObj
			}
			d.Store(canon, pair.Key, pair.Value)
		}
	}
	for k, v := range extra.All() {
		if k == skip {
			continue
		}
		key := object.NewString(k)
		d.Store(object.DictKey(key), key, v)
	}
	return d, nil
}

// ElementClass is xml.etree.ElementTree.Element.
var ElementClass = &object.Class{
	Name: "Element",
	Methods: map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) < 1 {
					return errors.NewTypeErrorTagged("Element.__init__ needs an Element")
				}
				self, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("Element.__init__ needs an Element")
				}
				args = args[1:]
				if len(args) < 1 || len(args) > 2 {
					return errors.NewTypeErrorTagged("Element() takes from 1 to 2 positional arguments (%d given)", len(args))
				}
				var attribObj object.Object
				if len(args) == 2 {
					attribObj = args[1]
				}
				attrib, errObj := etMakeAttrib(ctx, "Element", attribObj, kwargs, "")
				if errObj != nil {
					return errObj
				}
				initElement(self, args[0], attrib)
				return &object.Null{}
			},
			HelpText: `Element(tag, attrib={}, **extra) - An XML element

tag is the element name ("{uri}name" for a namespaced one); attrib and the
keyword arguments become its attributes. An Element has the attributes tag,
attrib, text and tail, holds its children in order (len(), indexing and
iteration work over them), and has the methods get, set, keys, items,
append, extend, insert, remove, clear, find, findall, findtext, iterfind,
iter, itertext and makeelement.`,
		},
		"get": etMethod("get", 1, 2, []string{"key", "default"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			vals, errObj := bindDatetimeArgs("get", []string{"key", "default"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			attrib, errObj := etAttrib(self)
			if errObj != nil {
				return errObj
			}
			canon, errObj := object.HashKey(ctx, vals[0])
			if errObj != nil {
				return errObj
			}
			if pair, ok := attrib.Lookup(canon); ok {
				return pair.Value
			}
			if vals[1] != nil {
				return vals[1]
			}
			return &object.Null{}
		}),
		"set": etMethod("set", 2, 2, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			attrib, errObj := etAttrib(self)
			if errObj != nil {
				return errObj
			}
			canon, errObj := object.HashKey(ctx, args[0])
			if errObj != nil {
				return errObj
			}
			attrib.Store(canon, args[0], args[1])
			return &object.Null{}
		}),
		"keys": etMethod("keys", 0, 0, nil, func(ctx context.Context, n *etNode, self *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			attrib, errObj := etAttrib(self)
			if errObj != nil {
				return errObj
			}
			pairs := attrib.OrderedPairs()
			out := make([]object.Object, len(pairs))
			for i, p := range pairs {
				out[i] = p.Key
			}
			return &object.List{Elements: out}
		}),
		"items": etMethod("items", 0, 0, nil, func(ctx context.Context, n *etNode, self *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			attrib, errObj := etAttrib(self)
			if errObj != nil {
				return errObj
			}
			pairs := attrib.OrderedPairs()
			out := make([]object.Object, len(pairs))
			for i, p := range pairs {
				out[i] = &object.Tuple{Elements: []object.Object{p.Key, p.Value}}
			}
			return &object.List{Elements: out}
		}),
		"append": etMethod("append", 1, 1, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			_, child, errObj := etElementArg("append", args[0])
			if errObj != nil {
				return errObj
			}
			if errObj := etAppend(n, child); errObj != nil {
				return errObj
			}
			return &object.Null{}
		}),
		"extend": etMethod("extend", 1, 1, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			vals, errObj := collectIterable(ctx, args[0])
			if errObj != nil {
				return errObj
			}
			for _, v := range vals {
				if _, _, errObj := etElementArg("extend", v); errObj != nil {
					return errObj
				}
			}
			for _, v := range vals {
				_, child := etNodeOf(v)
				if errObj := etAppend(n, child); errObj != nil {
					return errObj
				}
			}
			return &object.Null{}
		}),
		"insert": etMethod("insert", 2, 2, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			idxObj, ok := args[0].(*object.Integer)
			if !ok {
				return errors.NewTypeErrorTagged("'%s' object cannot be interpreted as an integer", object.PythonTypeName(args[0]))
			}
			_, child, errObj := etElementArg("insert", args[1])
			if errObj != nil {
				return errObj
			}
			i := idxObj.IntValue()
			l := int64(len(n.children))
			if i < 0 {
				i = max(i+l, 0)
			}
			i = min(i, l)
			if errObj := etAppend(n, child); errObj != nil {
				return errObj
			}
			copy(n.children[i+1:], n.children[i:l])
			n.children[i] = child
			return &object.Null{}
		}),
		"remove": etMethod("remove", 1, 1, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			_, child, errObj := etElementArg("remove", args[0])
			if errObj != nil {
				return errObj
			}
			for i, c := range n.children {
				if c == child {
					n.children = append(n.children[:i], n.children[i+1:]...)
					return &object.Null{}
				}
			}
			return errors.NewValueError("list.remove(x): x not in list")
		}),
		"clear": etMethod("clear", 0, 0, nil, func(ctx context.Context, n *etNode, self *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			n.children = nil
			self.SetField("attrib", object.NewDict())
			self.SetField("text", &object.Null{})
			self.SetField("tail", &object.Null{})
			return &object.Null{}
		}),
		"makeelement": etMethod("makeelement", 2, 2, nil, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			attrib, errObj := etMakeAttrib(ctx, "makeelement", args[1], object.Kwargs{}, "")
			if errObj != nil {
				return errObj
			}
			return newElement(args[0], attrib)
		}),
		"find": etMethod("find", 1, 2, []string{"path", "namespaces"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("find", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			e, errObj := etFindFirst(ctx, self, path, vals[1])
			if errObj != nil {
				return errObj
			}
			if e == nil {
				return &object.Null{}
			}
			return e
		}),
		"findall": etMethod("findall", 1, 2, []string{"path", "namespaces"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("findall", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etFindAll(ctx, self, path, vals[1])
			if errObj != nil {
				return errObj
			}
			return etInstancesList(found)
		}),
		"iterfind": etMethod("iterfind", 1, 2, []string{"path", "namespaces"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("iterfind", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etFindAll(ctx, self, path, vals[1])
			if errObj != nil {
				return errObj
			}
			return etListIterator(found)
		}),
		"findtext": etMethod("findtext", 1, 3, []string{"path", "default", "namespaces"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("findtext", []string{"path", "default", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			return etFindText(ctx, self, path, vals[1], vals[2])
		}),
		"iter": etMethod("iter", 0, 1, []string{"tag"}, func(ctx context.Context, n *etNode, self *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			tag, errObj := etTagArg("iter", args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etIter(ctx, self, tag)
			if errObj != nil {
				return errObj
			}
			return etListIterator(found)
		}),
		"itertext": etMethod("itertext", 0, 0, nil, func(ctx context.Context, n *etNode, self *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			parts, errObj := etItertext(ctx, self)
			if errObj != nil {
				return errObj
			}
			i := 0
			return object.NewIterator(func() (object.Object, bool) {
				if i >= len(parts) {
					return nil, false
				}
				i++
				return object.NewString(parts[i-1]), true
			})
		}),
		"__len__": etMethod("__len__", 0, 0, nil, func(ctx context.Context, n *etNode, _ *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			return object.NewInteger(int64(len(n.children)))
		}),
		"__iter__": etMethod("__iter__", 0, 0, nil, func(ctx context.Context, n *etNode, _ *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			i := 0
			return object.NewIterator(func() (object.Object, bool) {
				if i >= len(n.children) {
					return nil, false
				}
				i++
				return n.children[i-1], true
			})
		}),
		"__getitem__": etMethod("__getitem__", 1, 1, nil, func(ctx context.Context, n *etNode, _ *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			if sl, ok := args[0].(*object.Slice); ok {
				ops := evaliface.OperatorsFromContext(ctx)
				if ops == nil {
					return errors.NewError("evaluator not available in context")
				}
				return ops.GetItem(ctx, etInstancesList(n.children), sl)
			}
			i, errObj := etIndexArg(n, args[0])
			if errObj != nil {
				return errObj
			}
			return n.children[i]
		}),
		"__setitem__": etMethod("__setitem__", 2, 2, nil, func(ctx context.Context, n *etNode, _ *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			i, errObj := etIndexArg(n, args[0])
			if errObj != nil {
				return errObj
			}
			_, child, errObj := etElementArg("__setitem__", args[1])
			if errObj != nil {
				return errObj
			}
			n.children[i] = child
			return &object.Null{}
		}),
		"__delitem__": etMethod("__delitem__", 1, 1, nil, func(ctx context.Context, n *etNode, _ *object.Instance, args []object.Object, _ object.Kwargs) object.Object {
			i, errObj := etIndexArg(n, args[0])
			if errObj != nil {
				return errObj
			}
			n.children = append(n.children[:i], n.children[i+1:]...)
			return &object.Null{}
		}),
		"__repr__": etMethod("__repr__", 0, 0, nil, func(ctx context.Context, n *etNode, self *object.Instance, _ []object.Object, _ object.Kwargs) object.Object {
			tag := self.Field("tag").Inspect()
			if s, ok := self.Field("tag").(*object.String); ok {
				tag = object.ReprString(s.StringValue())
			}
			return object.NewString(fmt.Sprintf("<Element %s at %p>", tag, n))
		}),
	},
}

func etTagArg(fn string, args []object.Object, kwargs object.Kwargs) (string, object.Object) {
	vals, errObj := bindDatetimeArgs(fn, []string{"tag"}, 0, args, kwargs)
	if errObj != nil {
		return "", errObj
	}
	if vals[0] == nil || vals[0].Type() == object.NULL_OBJ {
		return "", nil
	}
	s, ok := vals[0].(*object.String)
	if !ok {
		return "", errors.NewTypeErrorTagged("%s() tag must be str or None, not %s", fn, object.PythonTypeName(vals[0]))
	}
	return s.StringValue(), nil
}

func etListIterator(elems []*object.Instance) object.Object {
	i := 0
	return object.NewIterator(func() (object.Object, bool) {
		if i >= len(elems) {
			return nil, false
		}
		i++
		return elems[i-1], true
	})
}

// ---------------------------------------------------------------------------
// ElementTree class

const etRootField = "_root"

func etTreeRoot(o object.Object) (*object.Instance, bool, object.Object) {
	inst, ok := o.(*object.Instance)
	if !ok || !classIs(inst.Class, elementTreeClassRef) {
		return nil, false, errors.NewTypeErrorTagged("descriptor requires a 'xml.etree.ElementTree.ElementTree' object")
	}
	_, root := etNodeOf(inst.Field(etRootField))
	return root, root != nil, nil
}

// etTreeMethod adapts an ElementTree method that needs a root element.
func etTreeMethod(name string, kw []string, fn func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object) *object.Builtin {
	return &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if kwargs.Len() > 0 {
			if err := errors.CheckKwargs(name, kwargs, kw...); err != nil {
				return err
			}
		}
		if len(args) < 1 {
			return errors.NewTypeErrorTagged("%s() needs an ElementTree", name)
		}
		root, ok, errObj := etTreeRoot(args[0])
		if errObj != nil {
			return errObj
		}
		if !ok {
			return errors.NewAttributeErrorTagged("'NoneType' object has no attribute '%s' (the ElementTree has no root element)", name)
		}
		return fn(ctx, root, args[1:], kwargs)
	}}
}

// etTreePath makes an ElementTree path relative to the root: a leading "/"
// becomes ".", as Python does (with a warning).
func etTreePath(path string) string {
	if strings.HasPrefix(path, "/") {
		return "." + path
	}
	return path
}

// ElementTreeClass is xml.etree.ElementTree.ElementTree.
var ElementTreeClass = &object.Class{
	Name: "ElementTree",
	Methods: map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if kwargs.Len() > 0 {
					if err := errors.CheckKwargs("ElementTree", kwargs, "element", "file"); err != nil {
						return err
					}
				}
				if len(args) < 1 {
					return errors.NewTypeErrorTagged("ElementTree.__init__ needs an ElementTree")
				}
				self, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("ElementTree.__init__ needs an ElementTree")
				}
				vals, errObj := bindDatetimeArgs("ElementTree", []string{"element", "file"}, 0, args[1:], kwargs)
				if errObj != nil {
					return errObj
				}
				var root object.Object = &object.Null{}
				if v := vals[0]; v != nil && v.Type() != object.NULL_OBJ {
					if !isElement(v) {
						return errors.NewTypeErrorTagged("expected an Element, not %s", object.PythonTypeName(v))
					}
					root = v
				}
				if f := vals[1]; f != nil && f.Type() != object.NULL_OBJ {
					text, fromStr, errObj := etReadSource(ctx, f)
					if errObj != nil {
						return errObj
					}
					r, errObj := etParse(ctx, text, fromStr)
					if errObj != nil {
						return errObj
					}
					root = r
				}
				self.SetField(etRootField, root)
				return &object.Null{}
			},
			HelpText: `ElementTree(element=None, file=None) - A whole document

Wraps a root element (or parses file, a file-like object with read()).
Methods: getroot, find, findall, findtext, iterfind, iter and write.`,
		},
		"getroot": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.NoKwargs("getroot", kwargs); err != nil {
					return err
				}
				if len(args) != 1 {
					return errors.NewTypeErrorTagged("getroot() takes no arguments (%d given)", len(args)-1)
				}
				root, ok, errObj := etTreeRoot(args[0])
				if errObj != nil {
					return errObj
				}
				if !ok {
					return &object.Null{}
				}
				return root
			},
			HelpText: "getroot() - The root element (None if the tree has none)",
		},
		"find": etTreeMethod("find", []string{"path", "namespaces"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("find", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			e, errObj := etFindFirst(ctx, root, etTreePath(path), vals[1])
			if errObj != nil {
				return errObj
			}
			if e == nil {
				return &object.Null{}
			}
			return e
		}),
		"findall": etTreeMethod("findall", []string{"path", "namespaces"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("findall", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etFindAll(ctx, root, etTreePath(path), vals[1])
			if errObj != nil {
				return errObj
			}
			return etInstancesList(found)
		}),
		"iterfind": etTreeMethod("iterfind", []string{"path", "namespaces"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("iterfind", []string{"path", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etFindAll(ctx, root, etTreePath(path), vals[1])
			if errObj != nil {
				return errObj
			}
			return etListIterator(found)
		}),
		"findtext": etTreeMethod("findtext", []string{"path", "default", "namespaces"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			path, vals, errObj := etPathArgs("findtext", []string{"path", "default", "namespaces"}, args, kwargs)
			if errObj != nil {
				return errObj
			}
			return etFindText(ctx, root, etTreePath(path), vals[1], vals[2])
		}),
		"iter": etTreeMethod("iter", []string{"tag"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			tag, errObj := etTagArg("iter", args, kwargs)
			if errObj != nil {
				return errObj
			}
			found, errObj := etIter(ctx, root, tag)
			if errObj != nil {
				return errObj
			}
			return etListIterator(found)
		}),
		"write": etTreeMethod("write", []string{"file_or_filename", "encoding", "xml_declaration", "default_namespace", "method", "short_empty_elements"}, func(ctx context.Context, root *object.Instance, args []object.Object, kwargs object.Kwargs) object.Object {
			vals, errObj := bindDatetimeArgs("write", []string{"file_or_filename", "encoding", "xml_declaration", "default_namespace", "method", "short_empty_elements"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			target := vals[0]
			switch target.(type) {
			case *object.String, *object.Bytes:
				return etNoPathError("write")
			}
			encoding, method, short, errObj := etSerializeOptions("write", vals[1], vals[4], vals[5], vals[3], "us-ascii")
			if errObj != nil {
				return errObj
			}
			out := etSerialize(ctx, root, encoding, method, vals[2], short)
			if isLiteralError(out) {
				return out
			}
			ops := evaliface.OperatorsFromContext(ctx)
			if ops == nil {
				return errors.NewError("evaluator not available in context")
			}
			write := ops.GetAttr(ctx, target, "write")
			if isLiteralError(write) {
				return errors.NewTypeErrorTagged("write() needs a file-like object with write(), not %s", object.PythonTypeName(target))
			}
			if res := callCallable(ctx, write, out); isLiteralError(res) {
				return res
			}
			return &object.Null{}
		}),
	},
}

// etSerializeOptions checks tostring() / write() options.
func etSerializeOptions(fn string, encObj, methodObj, shortObj, defNS object.Object, defEnc string) (string, string, bool, object.Object) {
	encoding, method, short := defEnc, "xml", true
	if encObj != nil && encObj.Type() != object.NULL_OBJ {
		s, ok := encObj.(*object.String)
		if !ok {
			return "", "", false, errors.NewTypeErrorTagged("%s() encoding must be str or None, not %s", fn, object.PythonTypeName(encObj))
		}
		encoding = s.StringValue()
	}
	if methodObj != nil && methodObj.Type() != object.NULL_OBJ {
		s, ok := methodObj.(*object.String)
		if !ok {
			return "", "", false, errors.NewTypeErrorTagged("%s() method must be str or None, not %s", fn, object.PythonTypeName(methodObj))
		}
		method = s.StringValue()
	}
	if shortObj != nil {
		short = isTruthy(shortObj)
	}
	if defNS != nil && defNS.Type() != object.NULL_OBJ {
		return "", "", false, errors.NewValueError("%s(): default_namespace is not supported", fn)
	}
	return encoding, method, short, nil
}

// ---------------------------------------------------------------------------
// Library

func etFromString(ctx context.Context, fn string, kwargs object.Kwargs, args []object.Object) object.Object {
	if kwargs.Len() > 0 {
		if err := errors.CheckKwargs(fn, kwargs, "text", "parser"); err != nil {
			return err
		}
	}
	vals, errObj := bindDatetimeArgs(fn, []string{"text", "parser"}, 1, args, kwargs)
	if errObj != nil {
		return errObj
	}
	if p := vals[1]; p != nil && p.Type() != object.NULL_OBJ {
		return errors.NewValueError("%s(): custom parsers are not supported", fn)
	}
	text, fromStr, errObj := etSourceText(fn, vals[0])
	if errObj != nil {
		return errObj
	}
	if !fromStr && !utf8.ValidString(text) && !strings.Contains(strings.ToLower(text[:min(len(text), 100)]), "encoding") {
		return etParseError("not well-formed (invalid token): the bytes are not valid UTF-8")
	}
	root, errObj := etParse(ctx, text, fromStr)
	if errObj != nil {
		return errObj
	}
	return root
}

func etNewTree(root object.Object) *object.Instance {
	inst := object.NewInstance(elementTreeClassRef)
	inst.SetField(etRootField, root)
	return inst
}

// ElementTreeLibrary is xml.etree.ElementTree.
var ElementTreeLibrary = object.NewLibrary(ElementTreeLibraryName, map[string]*object.Builtin{
	"SubElement": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if len(args) < 2 || len(args) > 3 {
				return errors.NewTypeErrorTagged("SubElement() takes from 2 to 3 positional arguments (%d given)", len(args))
			}
			parent, _, errObj := etElementArg("SubElement", args[0])
			if errObj != nil {
				return errObj
			}
			var attribObj object.Object
			if len(args) == 3 {
				attribObj = args[2]
			}
			attrib, errObj := etMakeAttrib(ctx, "SubElement", attribObj, kwargs, "")
			if errObj != nil {
				return errObj
			}
			child := newElement(args[1], attrib)
			if errObj := etAppend(parent, child); errObj != nil {
				return errObj
			}
			return child
		},
		HelpText: `SubElement(parent, tag, attrib={}, **extra) - Create an element and append it to parent

Parameters:
  parent  The Element to add the new element to
  tag     The new element's tag
  attrib  Its attributes (keyword arguments add more)

Returns:
  Element - the new child

Example:
  import xml.etree.ElementTree as ET
  root = ET.Element("list")
  item = ET.SubElement(root, "item", id="1")
  item.text = "first"`,
	},
	"fromstring": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			return etFromString(ctx, "fromstring", kwargs, args)
		},
		HelpText: `fromstring(text, parser=None) - Parse an XML document and return its root element

Parameters:
  text  The document, as str or bytes (bytes are UTF-8 unless the XML
        declaration says ISO-8859-1 or US-ASCII)

Returns:
  Element - the root element

Raises:
  ParseError  The text is not well-formed XML (also for references to
              entities declared in a DTD, which are never expanded)

Example:
  import xml.etree.ElementTree as ET
  root = ET.fromstring('<a x="1"><b>hi</b></a>')
  root.find("b").text   # 'hi'`,
	},
	"XML": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			return etFromString(ctx, "XML", kwargs, args)
		},
		HelpText: `XML(text, parser=None) - Parse an XML document and return its root element (same as fromstring)`,
	},
	"fromstringlist": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if kwargs.Len() > 0 {
				if err := errors.CheckKwargs("fromstringlist", kwargs, "sequence", "parser"); err != nil {
					return err
				}
			}
			vals, errObj := bindDatetimeArgs("fromstringlist", []string{"sequence", "parser"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			parts, errObj := collectIterable(ctx, vals[0])
			if errObj != nil {
				return errObj
			}
			var b strings.Builder
			fromStr := true
			for _, p := range parts {
				s, isStr, errObj := etSourceText("fromstringlist", p)
				if errObj != nil {
					return errObj
				}
				if !isStr {
					fromStr = false
				}
				if errObj := object.CheckAllocFor("XML text", int64(b.Len()+len(s))); errObj != nil {
					return errObj
				}
				b.WriteString(s)
			}
			root, errObj := etParse(ctx, b.String(), fromStr)
			if errObj != nil {
				return errObj
			}
			return root
		},
		HelpText: `fromstringlist(sequence, parser=None) - Parse a document given in pieces (str or bytes)`,
	},
	"tostring": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, errObj := bindDatetimeArgs("tostring", []string{"element", "encoding", "method", "xml_declaration", "default_namespace", "short_empty_elements"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			_, elem, errObj := etElementArg("tostring", vals[0])
			if errObj != nil {
				return errObj
			}
			encoding, method, short, errObj := etSerializeOptions("tostring", vals[1], vals[2], vals[5], vals[4], "us-ascii")
			if errObj != nil {
				return errObj
			}
			return etSerialize(ctx, elem, encoding, method, vals[3], short)
		},
		HelpText: `tostring(element, encoding="us-ascii", method="xml", *, xml_declaration=None, short_empty_elements=True) - Serialize an element

With encoding="unicode" the result is a str; otherwise it is bytes in that
encoding ("us-ascii" by default, also "utf-8" and "iso-8859-1"), with
characters it lacks written as character references. method is "xml",
"html" or "text" (the text content only). Namespaced tags are written with
ns0:, ns1:, ... prefixes (or the usual ones for well-known namespaces)
declared on the element.

Parameters:
  element               The Element to serialize
  encoding              "unicode" for str, else the bytes encoding
  method                "xml" (default), "html" or "text"
  xml_declaration       True to start with <?xml ...?>; None writes one
                        only for encodings other than UTF-8 and ASCII
  short_empty_elements  Write empty elements as <tag /> (default True)

Returns:
  str or bytes

Example:
  import xml.etree.ElementTree as ET
  ET.tostring(ET.fromstring("<a><b/></a>"), encoding="unicode")   # '<a><b /></a>'`,
	},
	"tostringlist": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, errObj := bindDatetimeArgs("tostringlist", []string{"element", "encoding", "method", "xml_declaration", "default_namespace", "short_empty_elements"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			_, elem, errObj := etElementArg("tostringlist", vals[0])
			if errObj != nil {
				return errObj
			}
			encoding, method, short, errObj := etSerializeOptions("tostringlist", vals[1], vals[2], vals[5], vals[4], "us-ascii")
			if errObj != nil {
				return errObj
			}
			out := etSerialize(ctx, elem, encoding, method, vals[3], short)
			if isLiteralError(out) {
				return out
			}
			return &object.List{Elements: []object.Object{out}}
		},
		HelpText: `tostringlist(element, ...) - tostring() as a list (of one piece)`,
	},
	"parse": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, errObj := bindDatetimeArgs("parse", []string{"source", "parser"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			if p := vals[1]; p != nil && p.Type() != object.NULL_OBJ {
				return errors.NewValueError("parse(): custom parsers are not supported")
			}
			text, fromStr, errObj := etReadSource(ctx, vals[0])
			if errObj != nil {
				return errObj
			}
			root, errObj := etParse(ctx, text, fromStr)
			if errObj != nil {
				return errObj
			}
			return etNewTree(root)
		},
		HelpText: `parse(source, parser=None) - Parse a document from a file-like object into an ElementTree

source must have a read() method returning str or bytes (io.StringIO, for
example). xml.etree.ElementTree has no file access, so a path is a
TypeError: read the file yourself (os.read_file(), where the host allows
it) and use fromstring(), or wrap the text in io.StringIO.

Returns:
  ElementTree

Example:
  import io
  import xml.etree.ElementTree as ET
  tree = ET.parse(io.StringIO("<a><b>1</b></a>"))
  tree.getroot().findtext("b")   # '1'`,
	},
	"indent": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, errObj := bindDatetimeArgs("indent", []string{"tree", "space", "level"}, 1, args, kwargs)
			if errObj != nil {
				return errObj
			}
			target := vals[0]
			if inst, ok := target.(*object.Instance); ok && classIs(inst.Class, elementTreeClassRef) {
				target = inst.Field(etRootField)
			}
			_, root, errObj := etElementArg("indent", target)
			if errObj != nil {
				return errObj
			}
			space, level := "  ", int64(0)
			if v := vals[1]; v != nil {
				s, ok := v.(*object.String)
				if !ok {
					return errors.NewTypeErrorTagged("indent() space must be str, not %s", object.PythonTypeName(v))
				}
				space = s.StringValue()
			}
			if v := vals[2]; v != nil {
				i, ok := v.(*object.Integer)
				if !ok {
					return errors.NewTypeErrorTagged("indent() level must be int, not %s", object.PythonTypeName(v))
				}
				level = i.IntValue()
			}
			if level < 0 {
				return errors.NewValueError("Initial indentation level must be >= 0, got %d", level)
			}
			if level > maxXMLDepth {
				return errors.NewValueError("Initial indentation level must be at most %d, got %d", maxXMLDepth, level)
			}
			if errObj := object.CheckAllocFor("indentation", int64(len(space))*(level+1)); errObj != nil {
				return errObj
			}
			if errObj := etIndent(ctx, root, space, int(level)); errObj != nil {
				return errObj
			}
			return &object.Null{}
		},
		HelpText: `indent(tree, space="  ", level=0) - Indent a tree in place for pretty output

Sets whitespace text and tails so tostring() puts each element on its own
line, indented by space per level. tree is an Element or ElementTree.

Example:
  import xml.etree.ElementTree as ET
  root = ET.fromstring("<a><b><c/></b></a>")
  ET.indent(root)
  print(ET.tostring(root, encoding="unicode"))`,
	},
	"iselement": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs("iselement", kwargs); err != nil {
				return err
			}
			if err := errors.ExactArgs(args, 1); err != nil {
				return err
			}
			return object.NewBoolean(isElement(args[0]))
		},
		HelpText: `iselement(element) - Whether the value is an Element`,
	},
}, map[string]object.Object{
	"Element":     ElementClass,
	"ElementTree": ElementTreeClass,
	"ParseError":  etParseErrorClass,
}, "XML element trees (Python's xml.etree.ElementTree, without file access)")

// XMLEtreeLibrary is the xml.etree package, so
// `from xml.etree import ElementTree` works.
var XMLEtreeLibrary = object.NewLibrary(XMLEtreeLibraryName, nil, map[string]object.Object{
	"ElementTree": ElementTreeLibrary.GetDict(),
}, "The xml.etree package (see xml.etree.ElementTree)")
