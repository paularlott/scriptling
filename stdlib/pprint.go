package stdlib

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	stderrors "errors"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// Python's pprint module, ported from CPython 3.15's pprint.py so the layout
// matches it character for character: the same width accounting (in code
// points), the same dispatch on the built-in container types, the same
// splitting of long strings and bytes into adjacent literals, and the same
// depth ("...") and recursion ("<Recursion on list with id=...>") markers.
// Leaf values are rendered by the interpreter's own repr(), so an instance's
// __repr__ is honoured.

// ppOptions are a PrettyPrinter's settings.
type ppOptions struct {
	indent     int
	width      int
	depth      int // 0 for None
	compact    bool
	expand     bool
	sortDicts  bool
	underscore bool
}

func defaultPPOptions() ppOptions {
	return ppOptions{indent: 1, width: 80, sortDicts: true}
}

// prettyPrinter is one formatting run: PrettyPrinter._format and friends,
// writing into out.
type prettyPrinter struct {
	ppOptions
	ctx           context.Context
	out           strings.Builder
	limit         int64
	meter         *libutil.WorkMeter
	err           object.Object
	readable      bool
	recursive     bool
	pendingPrefix int
}

// ppContext is the set of containers on the path being formatted, by identity.
type ppContext map[object.Object]struct{}

func newPrettyPrinter(ctx context.Context, opts ppOptions) *prettyPrinter {
	return &prettyPrinter{ppOptions: opts, ctx: ctx, limit: object.OutputLimit(), meter: libutil.NewWorkMeter(ctx), readable: true}
}

// fail records the first error; formatting stops once one is set.
func (p *prettyPrinter) fail(err object.Object) bool {
	if err != nil && p.err == nil {
		p.err = err
	}
	return p.err != nil
}

func (p *prettyPrinter) write(s string) {
	if p.err != nil {
		return
	}
	p.out.WriteString(s)
	if p.limit > 0 && int64(p.out.Len()) > p.limit {
		p.err = object.NewOutputTooLargeError("pprint", p.limit)
	}
}

// plen is Python's len() of a str: code points.
func plen(s string) int { return utf8.RuneCountInString(s) }

// ppID is id(obj) as the id() builtin computes it.
func ppID(obj object.Object) int64 {
	var h int64
	for _, c := range fmt.Sprintf("%p", obj) {
		h = h*31 + int64(c)
	}
	return h
}

func ppRecursion(obj object.Object) string {
	return fmt.Sprintf("<Recursion on %s with id=%d>", object.PythonTypeName(obj), ppID(obj))
}

// isPlainDict reports whether d is a dict whose repr is dict's own (not a
// module, OrderedDict or defaultdict).
func isPlainDict(d *object.Dict) bool {
	return d.Module == "" && d.Factory() == nil && !d.IsOrderedDict()
}

// leafRepr is repr(obj) as a script sees it.
func (p *prettyPrinter) leafRepr(obj object.Object) string {
	if s, ok := obj.(*object.String); ok {
		return object.ReprString(s.StringValue())
	}
	r, err := object.Repr(p.ctx, obj)
	p.fail(err)
	return r
}

// underscoreInt is format(n, '_d').
func underscoreInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if s[0] == '-' {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('_')
		}
		b.WriteRune(c)
	}
	return sign + b.String()
}

// isTypeError reports whether err is a TypeError (which _safe_key absorbs).
func isTypeError(err object.Object) bool {
	switch e := err.(type) {
	case *object.Error:
		return e.ExceptionType == object.ExceptionTypeTypeError
	case *object.Exception:
		return e.ExceptionType == object.ExceptionTypeTypeError || slices.Contains(e.TypeChain, object.ExceptionTypeTypeError)
	}
	return false
}

// safeKeyLess is pprint's _safe_key ordering: a < b, or, for values that
// cannot be ordered, by (str(type), id).
func (p *prettyPrinter) safeKeyLess(a, b object.Object) bool {
	if p.err != nil {
		return false
	}
	c, err := object.Compare(p.ctx, a, b)
	if err == nil {
		return c < 0
	}
	if !isTypeError(err) {
		p.fail(err)
		return false
	}
	ta, tb := "<class '"+object.PythonTypeName(a)+"'>", "<class '"+object.PythonTypeName(b)+"'>"
	if ta != tb {
		return ta < tb
	}
	return ppID(a) < ppID(b)
}

// sortedObjects is sorted(objs, key=_safe_key).
func (p *prettyPrinter) sortedObjects(objs []object.Object) []object.Object {
	out := slices.Clone(objs)
	slices.SortStableFunc(out, func(a, b object.Object) int {
		if p.safeKeyLess(a, b) {
			return -1
		}
		if p.safeKeyLess(b, a) {
			return 1
		}
		return 0
	})
	return out
}

// sortedPairs is sorted(items, key=_safe_tuple): Python compares the two
// _safe_key wrappers of a pair by identity first, so only the keys order.
func (p *prettyPrinter) sortedPairs(pairs []object.DictPair) []object.DictPair {
	out := slices.Clone(pairs)
	slices.SortStableFunc(out, func(a, b object.DictPair) int {
		if p.safeKeyLess(a.Key, b.Key) {
			return -1
		}
		if p.safeKeyLess(b.Key, a.Key) {
			return 1
		}
		return 0
	})
	return out
}

func (p *prettyPrinter) dictItems(d *object.Dict) []object.DictPair {
	pairs := d.OrderedPairs()
	if p.sortDicts {
		return p.sortedPairs(pairs)
	}
	return pairs
}

func setElements(s *object.Set) []object.Object {
	out := make([]object.Object, 0, s.Len())
	for _, e := range s.All() {
		out = append(out, e)
	}
	return out
}

// viewEntries lists a dict view's entries; items become (key, value) tuples.
func viewEntries(obj object.Object) (entries []object.Object, isItems bool) {
	switch v := obj.(type) {
	case *object.DictKeys:
		for _, pr := range v.Dict.OrderedPairs() {
			entries = append(entries, pr.Key)
		}
	case *object.DictValues:
		for _, pr := range v.Dict.OrderedPairs() {
			entries = append(entries, pr.Value)
		}
	case *object.DictItems:
		isItems = true
		for _, pr := range v.Dict.OrderedPairs() {
			entries = append(entries, &object.Tuple{Elements: []object.Object{pr.Key, pr.Value}})
		}
	}
	return entries, isItems
}

// sortedView sorts a view's entries: items by key (_safe_tuple), others by
// value (_safe_key).
func (p *prettyPrinter) sortedView(entries []object.Object, isItems bool) []object.Object {
	if !isItems {
		return p.sortedObjects(entries)
	}
	out := slices.Clone(entries)
	key := func(o object.Object) object.Object { return o.(*object.Tuple).Elements[0] }
	slices.SortStableFunc(out, func(a, b object.Object) int {
		if p.safeKeyLess(key(a), key(b)) {
			return -1
		}
		if p.safeKeyLess(key(b), key(a)) {
			return 1
		}
		return 0
	})
	return out
}

// checkLen stops a one-line repr growing past the output limit.
func (p *prettyPrinter) checkLen(n int) bool {
	if p.limit > 0 && int64(n) > p.limit {
		p.fail(object.NewOutputTooLargeError("pprint", p.limit))
	}
	return p.err != nil
}

// safeRepr is PrettyPrinter._safe_repr: the one-line form of obj, whether
// it is readable by eval(), and whether it is recursive.
func (p *prettyPrinter) safeRepr(obj object.Object, context ppContext, maxlevels, level int) (string, bool, bool) {
	if p.err != nil || p.fail(p.meter.Tick()) {
		return "", false, false
	}
	switch o := obj.(type) {
	case *object.String:
		return object.ReprString(o.StringValue()), true, false
	case *object.Bytes, *object.Float, *object.Boolean, *object.Null:
		return p.leafRepr(obj), true, false
	case *object.Integer:
		if p.underscore {
			return underscoreInt(o.IntValue()), true, false
		}
		return o.Inspect(), true, false
	case *object.Dict:
		if !isPlainDict(o) {
			break
		}
		if o.Len() == 0 {
			return "{}", true, false
		}
		if maxlevels > 0 && level >= maxlevels {
			_, rec := context[obj]
			return "{...}", false, rec
		}
		if _, rec := context[obj]; rec {
			return ppRecursion(obj), false, true
		}
		context[obj] = struct{}{}
		defer delete(context, obj)
		readable, recursive := true, false
		var b strings.Builder
		b.WriteByte('{')
		for i, pr := range p.dictItems(o) {
			if i > 0 {
				b.WriteString(", ")
			}
			k, kr, krec := p.safeRepr(pr.Key, context, maxlevels, level+1)
			v, vr, vrec := p.safeRepr(pr.Value, context, maxlevels, level+1)
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
			readable = readable && kr && vr
			recursive = recursive || krec || vrec
			if p.checkLen(b.Len()) {
				return "", false, false
			}
		}
		b.WriteByte('}')
		return b.String(), readable, recursive
	case *object.List, *object.Tuple:
		var elems []object.Object
		open, close := "[", "]"
		if l, ok := o.(*object.List); ok {
			elems = l.Elements
			if len(elems) == 0 {
				return "[]", true, false
			}
		} else {
			elems = o.(*object.Tuple).Elements
			open, close = "(", ")"
			if len(elems) == 1 {
				close = ",)"
			} else if len(elems) == 0 {
				return "()", true, false
			}
		}
		if maxlevels > 0 && level >= maxlevels {
			_, rec := context[obj]
			return open + "..." + close, false, rec
		}
		if _, rec := context[obj]; rec {
			return ppRecursion(obj), false, true
		}
		context[obj] = struct{}{}
		defer delete(context, obj)
		readable, recursive := true, false
		var b strings.Builder
		b.WriteString(open)
		for i, e := range elems {
			if i > 0 {
				b.WriteString(", ")
			}
			r, rr, rrec := p.safeRepr(e, context, maxlevels, level+1)
			b.WriteString(r)
			readable = readable && rr
			recursive = recursive || rrec
			if p.checkLen(b.Len()) {
				return "", false, false
			}
		}
		b.WriteString(close)
		return b.String(), readable, recursive
	case *object.DictKeys, *object.DictValues, *object.DictItems:
		if maxlevels > 0 && level >= maxlevels {
			_, rec := context[obj]
			return "{...}", false, rec
		}
		if _, rec := context[obj]; rec {
			return ppRecursion(obj), false, true
		}
		entries, isItems := viewEntries(obj)
		if p.sortDicts {
			entries = p.sortedView(entries, isItems)
		}
		context[obj] = struct{}{}
		defer delete(context, obj)
		readable, recursive := true, false
		var b strings.Builder
		b.WriteString(object.PythonTypeName(obj))
		b.WriteString("([")
		for i, e := range entries {
			if i > 0 {
				b.WriteString(", ")
			}
			r, rr, rrec := p.safeRepr(e, context, maxlevels, level+1)
			b.WriteString(r)
			readable = readable && rr
			recursive = recursive || rrec
			if p.checkLen(b.Len()) {
				return "", false, false
			}
		}
		b.WriteString("])")
		return b.String(), readable, recursive
	}
	rep := p.leafRepr(obj)
	return rep, rep != "" && !strings.HasPrefix(rep, "<"), false
}

// repr is PrettyPrinter._repr.
func (p *prettyPrinter) repr(obj object.Object, context ppContext, level int) string {
	rep, readable, recursive := p.safeRepr(obj, context, p.depth, level)
	if !readable {
		p.readable = false
	}
	if recursive {
		p.recursive = true
	}
	return rep
}

func (p *prettyPrinter) blockStart(s string, indent int) string {
	if p.expand {
		return s + "\n" + strings.Repeat(" ", indent)
	}
	return s
}

func (p *prettyPrinter) blockEnd(s string, indent int) string {
	if p.expand {
		return "\n" + strings.Repeat(" ", max(indent, 0)) + s
	}
	return s
}

func (p *prettyPrinter) childIndent(indent, prefixLen int) int {
	if p.expand {
		return indent
	}
	return indent + prefixLen
}

func (p *prettyPrinter) formatChild(obj object.Object, indent, allowance int, context ppContext, level, prefixLen int) {
	if p.expand {
		p.pendingPrefix = prefixLen
	}
	p.format(obj, indent, allowance, context, level)
	p.pendingPrefix = 0
}

func (p *prettyPrinter) writeIndentPadding() {
	if p.expand {
		if p.indent > 0 {
			p.write(strings.Repeat(" ", p.indent))
		}
	} else if p.indent > 1 {
		p.write(strings.Repeat(" ", p.indent-1))
	}
}

// format is PrettyPrinter._format.
func (p *prettyPrinter) format(obj object.Object, indent, allowance int, context ppContext, level int) {
	prefixLen := p.pendingPrefix
	p.pendingPrefix = 0
	if p.err != nil || p.fail(p.meter.Tick()) {
		return
	}
	if _, rec := context[obj]; rec {
		p.write(ppRecursion(obj))
		p.recursive = true
		p.readable = false
		return
	}
	rep := p.repr(obj, context, level)
	if p.err != nil {
		return
	}
	maxWidth := p.width - indent - prefixLen - allowance
	if plen(rep) > maxWidth {
		if fn := p.dispatch(obj); fn != nil {
			context[obj] = struct{}{}
			fn(indent, allowance, context, level+1)
			delete(context, obj)
			return
		}
	}
	p.write(rep)
}

// dispatch is PrettyPrinter._dispatch (and its dataclass case): the
// multi-line layout for obj's type, nil when there is none.
func (p *prettyPrinter) dispatch(obj object.Object) func(indent, allowance int, context ppContext, level int) {
	switch o := obj.(type) {
	case *object.Dict:
		switch {
		case o.Module != "":
			return nil
		case o.Factory() != nil:
			return func(indent, allowance int, context ppContext, level int) {
				p.pprintDefaultDict(o, indent, allowance, context, level)
			}
		case o.IsOrderedDict():
			return func(indent, allowance int, context ppContext, level int) {
				p.pprintOrderedDict(o, indent, allowance, context, level)
			}
		}
		return func(indent, allowance int, context ppContext, level int) {
			p.pprintDict(o, indent, allowance, context, level)
		}
	case *object.List:
		return func(indent, allowance int, context ppContext, level int) {
			p.write(p.blockStart("[", indent))
			p.formatItems(o.Elements, indent, allowance+1, context, level)
			p.write(p.blockEnd("]", indent))
		}
	case *object.Tuple:
		return func(indent, allowance int, context ppContext, level int) {
			p.write(p.blockStart("(", indent))
			end := ")"
			if len(o.Elements) == 1 && !p.expand {
				end = ",)"
			}
			p.formatItems(o.Elements, indent, allowance+len(end), context, level)
			p.write(p.blockEnd(end, indent))
		}
	case *object.Set:
		return func(indent, allowance int, context ppContext, level int) {
			p.pprintSet(o, indent, allowance, context, level)
		}
	case *object.String:
		return func(indent, allowance int, context ppContext, level int) {
			p.pprintStr(o.StringValue(), indent, allowance, level)
		}
	case *object.Bytes:
		return func(indent, allowance int, context ppContext, level int) {
			p.pprintBytes(o.BytesValue(), indent, allowance, level)
		}
	case *object.DictKeys, *object.DictValues, *object.DictItems:
		return func(indent, allowance int, context ppContext, level int) {
			entries, isItems := viewEntries(obj)
			p.write(p.blockStart(object.PythonTypeName(obj)+"([", indent))
			if len(entries) > 0 {
				if p.sortDicts {
					entries = p.sortedView(entries, isItems)
				}
				p.formatItems(entries, indent, allowance+2, context, level)
			}
			p.write(p.blockEnd("])", indent))
		}
	case *object.Instance:
		if o.Class == CounterClass {
			return func(indent, allowance int, context ppContext, level int) {
				p.pprintCounter(o, indent, allowance, context, level)
			}
		}
		if d := dequeOf(o); d != nil {
			return func(indent, allowance int, context ppContext, level int) {
				p.pprintDeque(o, d, indent, allowance, context, level)
			}
		}
		if names, ok := dataclassReprNames(o); ok {
			return func(indent, allowance int, context ppContext, level int) {
				p.pprintDataclass(o, names, indent, allowance, context, level)
			}
		}
	}
	return nil
}

func (p *prettyPrinter) pprintDict(d *object.Dict, indent, allowance int, context ppContext, level int) {
	p.write(p.blockStart("{", indent))
	p.writeIndentPadding()
	if d.Len() > 0 {
		p.formatDictItems(p.dictItems(d), indent, allowance+1, context, level)
	}
	p.write(p.blockEnd("}", indent))
}

func (p *prettyPrinter) pprintOrderedDict(d *object.Dict, indent, allowance int, context ppContext, level int) {
	if d.Len() == 0 {
		p.write(p.leafRepr(d))
		return
	}
	const name = "OrderedDict"
	pairs := d.OrderedPairs()
	items := make([]object.Object, len(pairs))
	for i, pr := range pairs {
		items[i] = &object.Tuple{Elements: []object.Object{pr.Key, pr.Value}}
	}
	p.write(name + "(")
	p.formatChild(&object.List{Elements: items}, p.childIndent(indent, len(name)+1), allowance+1, context, level, len(name)+1)
	p.write(")")
}

func (p *prettyPrinter) pprintDefaultDict(d *object.Dict, indent, allowance int, context ppContext, level int) {
	if d.Len() == 0 {
		p.write(p.leafRepr(d))
		return
	}
	const name = "defaultdict"
	rdf := p.repr(d.Factory(), context, level)
	if p.expand {
		p.write(name + "(" + rdf + ", ")
	} else {
		indent += len(name) + 1
		p.write(name + "(" + rdf + ",\n" + strings.Repeat(" ", indent))
	}
	p.pprintDict(d, indent, allowance+1, context, level)
	p.write(")")
}

func (p *prettyPrinter) pprintCounter(inst *object.Instance, indent, allowance int, context ppContext, level int) {
	data := counterData(inst)
	if data.Len() == 0 {
		p.write(p.leafRepr(inst))
		return
	}
	const name = "Counter"
	p.write(p.blockStart(name+"({", indent))
	p.writeIndentPadding()
	entries := counterSorted(data)
	items := make([]object.DictPair, len(entries))
	for i, e := range entries {
		items[i] = object.DictPair{Key: e.key, Value: e.count}
	}
	p.formatDictItems(items, p.childIndent(indent, len(name)+1), allowance+2, context, level)
	p.write(p.blockEnd("})", indent))
}

func (p *prettyPrinter) pprintDeque(inst *object.Instance, d *dequeBuf, indent, allowance int, context ppContext, level int) {
	if d.n == 0 {
		p.write(p.leafRepr(inst))
		return
	}
	const name = "deque"
	elems := d.elements()
	p.write(p.blockStart(name+"([", indent))
	if !p.expand {
		indent += len(name) + 1
	}
	if d.maxlen < 0 {
		p.formatItems(elems, indent, allowance+2, context, level)
		p.write(p.blockEnd("])", indent))
		return
	}
	p.formatItems(elems, indent, 2, context, level)
	rml := p.repr(object.NewInteger(d.maxlen), context, level)
	if p.expand {
		p.write("\n" + strings.Repeat(" ", indent) + "], maxlen=" + rml + ")")
	} else {
		p.write("],\n" + strings.Repeat(" ", indent) + "maxlen=" + rml + ")")
	}
}

func (p *prettyPrinter) pprintDataclass(inst *object.Instance, names []string, indent, allowance int, context ppContext, level int) {
	name := inst.Class.Name
	if p.expand {
		indent += p.indent
	} else {
		indent += plen(name) + 1
	}
	items := make([]object.DictPair, 0, len(names))
	for _, n := range names {
		v, _ := inst.GetField(n)
		if v == nil {
			v = &object.Null{}
		}
		items = append(items, object.DictPair{Key: object.NewString(n), Value: v})
	}
	p.write(p.blockStart(name+"(", indent))
	p.formatNamespaceItems(items, indent, allowance, context, level)
	p.write(p.blockEnd(")", indent-p.indent))
}

func (p *prettyPrinter) pprintSet(s *object.Set, indent, allowance int, context ppContext, level int) {
	if s.Len() == 0 {
		p.write(p.leafRepr(s))
		return
	}
	end := "}"
	if !s.Frozen {
		p.write(p.blockStart("{", indent))
	} else {
		p.write(p.blockStart("frozenset({", indent))
		end = "})"
		if !p.expand {
			indent += len("frozenset") + 1
		}
	}
	elems := p.sortedObjects(setElements(s))
	p.formatItems(elems, indent, allowance+len(end), context, level)
	p.write(p.blockEnd(end, indent))
}

// pySpace is Python's str.isspace (and re's \s for str patterns).
func pySpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// splitLinesKeepEnds is str.splitlines(True).
func splitLinesKeepEnds(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		end := -1
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			end = i + size
		case '\r':
			end = i + size
			if end < len(s) && s[end] == '\n' {
				end++
			}
		}
		if end < 0 {
			i += size
			continue
		}
		lines = append(lines, s[start:end])
		start, i = end, end
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// wordParts is re.findall(r'\S*\s*', line) without its final empty match.
func wordParts(line string) []string {
	var parts []string
	for i := 0; i < len(line); {
		start := i
		for i < len(line) {
			r, size := utf8.DecodeRuneInString(line[i:])
			if pySpace(r) {
				break
			}
			i += size
		}
		for i < len(line) {
			r, size := utf8.DecodeRuneInString(line[i:])
			if !pySpace(r) {
				break
			}
			i += size
		}
		parts = append(parts, line[start:i])
	}
	return parts
}

func (p *prettyPrinter) pprintStr(s string, indent, allowance, level int) {
	if s == "" {
		p.write("''")
		return
	}
	var chunks []string
	lines := splitLinesKeepEnds(s)
	if level == 1 {
		if p.expand {
			indent += p.indent
		} else {
			indent++
		}
		allowance++
	}
	maxWidth := p.width - indent
	maxWidth1 := maxWidth
	for i, line := range lines {
		if p.fail(p.meter.Tick()) {
			return
		}
		rep := object.ReprString(line)
		if i == len(lines)-1 {
			maxWidth1 -= allowance
		}
		if plen(rep) <= maxWidth1 {
			chunks = append(chunks, rep)
			continue
		}
		parts := wordParts(line)
		maxWidth2 := maxWidth
		current := ""
		for j, part := range parts {
			if p.fail(p.meter.Tick()) {
				return
			}
			candidate := current + part
			if j == len(parts)-1 && i == len(lines)-1 {
				maxWidth2 -= allowance
			}
			if plen(object.ReprString(candidate)) > maxWidth2 {
				if current != "" {
					chunks = append(chunks, object.ReprString(current))
				}
				current = part
			} else {
				current = candidate
			}
		}
		if current != "" {
			chunks = append(chunks, object.ReprString(current))
		}
	}
	if len(chunks) == 1 {
		p.write(chunks[0])
		return
	}
	if level == 1 {
		p.write(p.blockStart("(", indent))
	}
	for i, rep := range chunks {
		if i > 0 {
			p.write("\n" + strings.Repeat(" ", max(indent, 0)))
		}
		p.write(rep)
	}
	if level == 1 {
		p.write(p.blockEnd(")", indent-p.indent))
	}
}

func bytesRepr(b []byte) string { return object.NewBytes(b).Inspect() }

func (p *prettyPrinter) pprintBytes(b []byte, indent, allowance, level int) {
	if len(b) <= 4 {
		p.write(bytesRepr(b))
		return
	}
	parens := level == 1
	if parens {
		if p.expand {
			indent += p.indent
		} else {
			indent++
		}
		allowance++
		p.write(p.blockStart("(", indent))
	}
	// _wrap_bytes_repr
	width := p.width - indent
	var reps []string
	var current []byte
	last := len(b) / 4 * 4
	for i := 0; i < len(b); i += 4 {
		if p.fail(p.meter.Tick()) {
			return
		}
		part := b[i:min(i+4, len(b))]
		candidate := append(slices.Clip(current), part...)
		if i == last {
			width -= allowance
		}
		if len(bytesRepr(candidate)) > width {
			if len(current) > 0 {
				reps = append(reps, bytesRepr(current))
			}
			current = slices.Clone(part)
		} else {
			current = candidate
		}
	}
	if len(current) > 0 {
		reps = append(reps, bytesRepr(current))
	}
	for i, rep := range reps {
		if i > 0 {
			p.write("\n" + strings.Repeat(" ", max(indent, 0)))
		}
		p.write(rep)
	}
	if parens {
		p.write(p.blockEnd(")", indent-p.indent))
	}
}

func (p *prettyPrinter) formatDictItems(items []object.DictPair, indent, allowance int, context ppContext, level int) {
	indent += p.indent
	delimnl := ",\n" + strings.Repeat(" ", max(indent, 0))
	lastIndex := len(items) - 1
	for i, pr := range items {
		if p.err != nil {
			return
		}
		last := i == lastIndex
		rep := p.repr(pr.Key, context, level)
		p.write(rep)
		p.write(": ")
		a := 1
		if last {
			a = allowance
		}
		p.formatChild(pr.Value, p.childIndent(indent, plen(rep)+2), a, context, level, plen(rep)+2)
		if !last {
			p.write(delimnl)
		} else if p.expand {
			p.write(",")
		}
	}
}

func (p *prettyPrinter) formatNamespaceItems(items []object.DictPair, indent, allowance int, context ppContext, level int) {
	delimnl := ",\n" + strings.Repeat(" ", max(indent, 0))
	lastIndex := len(items) - 1
	for i, pr := range items {
		if p.err != nil {
			return
		}
		last := i == lastIndex
		key := pr.Key.(*object.String).StringValue()
		p.write(key)
		p.write("=")
		if _, rec := context[pr.Value]; rec {
			p.write("...")
		} else {
			a := 1
			if last {
				a = allowance
			}
			p.formatChild(pr.Value, p.childIndent(indent, plen(key)+1), a, context, level, plen(key)+1)
		}
		if !last {
			p.write(delimnl)
		} else if p.expand {
			p.write(",")
		}
	}
}

func (p *prettyPrinter) formatItems(items []object.Object, indent, allowance int, context ppContext, level int) {
	indent += p.indent
	p.writeIndentPadding()
	delimnl := ",\n" + strings.Repeat(" ", max(indent, 0))
	delim := ""
	width := p.width - indent + 1
	maxWidth := width
	for i, ent := range items {
		if p.err != nil {
			return
		}
		last := i == len(items)-1
		if last {
			maxWidth -= allowance
			width -= allowance
		}
		if p.compact {
			rep := p.repr(ent, context, level)
			w := plen(rep) + 2
			if width < w {
				width = maxWidth
				if delim != "" {
					delim = delimnl
				}
			}
			if width >= w {
				width -= w
				p.write(delim)
				delim = ", "
				p.write(rep)
				continue
			}
		}
		p.write(delim)
		delim = delimnl
		a := 1
		if last {
			a = allowance
		}
		p.format(ent, indent, a, context, level)
		if last && p.expand {
			p.write(",")
		}
	}
}

// pformat is PrettyPrinter.pformat.
func (p *prettyPrinter) pformat(obj object.Object) (string, object.Object) {
	p.format(obj, 0, 0, ppContext{}, 0)
	if p.err != nil {
		return "", p.err
	}
	return p.out.String(), nil
}

// safeReprFlags is _safe_repr(obj, {}, None, 0) with default settings, for
// saferepr, isreadable and isrecursive.
func safeReprFlags(ctx context.Context, obj object.Object, opts ppOptions, maxlevels int) (string, bool, bool, object.Object) {
	p := newPrettyPrinter(ctx, opts)
	rep, readable, recursive := p.safeRepr(obj, ppContext{}, maxlevels, 0)
	return rep, readable, recursive, p.err
}

// ppWrite writes text to stream: the script's standard output for None,
// otherwise through the stream's write() method.
func ppWrite(ctx context.Context, stream object.Object, text string, toStderr bool) object.Object {
	if stream == nil || stream.Type() == object.NULL_OBJ {
		env := libutil.EnvFromContext(ctx)
		w := env.GetWriter()
		if toStderr {
			w = env.GetErrorWriter()
		}
		_, err := io.WriteString(w, text)
		if stderrors.Is(err, object.ErrOutputNoRoom) {
			return object.NewMemoryError("%s: no room for more captured output", object.ErrMemoryLimitExceeded)
		}
		if stderrors.Is(err, object.ErrOutputLimitExceeded) {
			return object.NewMemoryError("captured output too large: the limit is %d bytes", object.MaxValueBytes())
		}
		return nil
	}
	ops := evaliface.OperatorsFromContext(ctx)
	if ops == nil {
		return errors.NewError("evaluator not available in context")
	}
	write := ops.GetAttr(ctx, stream, "write")
	if isLiteralError(write) {
		return errors.NewAttributeErrorTagged("'%s' object has no attribute 'write'", object.PythonTypeName(stream))
	}
	if res := callCallable(ctx, write, object.NewString(text)); isLiteralError(res) {
		return res
	}
	return nil
}

// ppIntArg reads an int option (int() of a bool or int).
func ppIntArg(name string, v object.Object) (int, object.Object) {
	switch x := v.(type) {
	case *object.Integer:
		return int(x.IntValue()), nil
	case *object.Boolean:
		if x.BoolValue() {
			return 1, nil
		}
		return 0, nil
	}
	return 0, errors.NewTypeErrorTagged("%s must be an integer, not %s", name, object.PythonTypeName(v))
}

// ppParseOptions binds a PrettyPrinter's options from the values bound by
// name (nil when not given), validating them as PrettyPrinter.__init__ does.
func ppParseOptions(opts ppOptions, vals map[string]object.Object) (ppOptions, object.Object) {
	var err object.Object
	if v := vals["indent"]; v != nil {
		if opts.indent, err = ppIntArg("indent", v); err != nil {
			return opts, err
		}
	}
	if v := vals["width"]; v != nil {
		if opts.width, err = ppIntArg("width", v); err != nil {
			return opts, err
		}
	}
	if v := vals["depth"]; v != nil && v.Type() != object.NULL_OBJ {
		d, err := ppIntArg("depth", v)
		if err != nil {
			return opts, err
		}
		if d <= 0 {
			return opts, errors.NewValueError("depth must be > 0")
		}
		opts.depth = d
	}
	truthy := func(name string, def bool) bool {
		if v := vals[name]; v != nil {
			b, _ := v.AsBool()
			return b
		}
		return def
	}
	opts.compact = truthy("compact", opts.compact)
	opts.expand = truthy("expand", opts.expand)
	opts.sortDicts = truthy("sort_dicts", opts.sortDicts)
	opts.underscore = truthy("underscore_numbers", opts.underscore)
	if opts.indent < 0 {
		return opts, errors.NewValueError("indent must be >= 0")
	}
	if opts.width == 0 {
		return opts, errors.NewValueError("width must be != 0")
	}
	if opts.compact && opts.expand {
		return opts, errors.NewValueError("compact and expand are incompatible")
	}
	return opts, nil
}

var ppKeywordOnly = []string{"compact", "expand", "sort_dicts", "underscore_numbers"}

// ppBind binds positional arguments to positional (in order) and keywords
// to positional or ppKeywordOnly, as a Python signature with a bare * does.
func ppBind(fn string, positional []string, required int, args []object.Object, kwargs object.Kwargs) (map[string]object.Object, object.Object) {
	if len(args) > len(positional) {
		return nil, errors.NewTypeErrorTagged("%s() takes from %d to %d positional arguments but %d were given", fn, required, len(positional), len(args))
	}
	vals := make(map[string]object.Object, len(positional)+len(ppKeywordOnly))
	for i, a := range args {
		vals[positional[i]] = a
	}
	for key, val := range kwargs.All() {
		if !slices.Contains(positional, key) && !slices.Contains(ppKeywordOnly, key) {
			return nil, errors.NewTypeErrorTagged("%s() got an unexpected keyword argument '%s'", fn, key)
		}
		if _, dup := vals[key]; dup {
			return nil, errors.NewTypeErrorTagged("%s() got multiple values for argument '%s'", fn, key)
		}
		vals[key] = val
	}
	for _, name := range positional[:required] {
		if vals[name] == nil {
			return nil, errors.NewTypeErrorTagged("%s() missing 1 required positional argument: '%s'", fn, name)
		}
	}
	return vals, nil
}

// ppPrint formats obj and writes it with a newline to stream.
func ppPrint(ctx context.Context, obj, stream object.Object, opts ppOptions) object.Object {
	text, err := newPrettyPrinter(ctx, opts).pformat(obj)
	if err != nil {
		return err
	}
	if err := ppWrite(ctx, stream, text+"\n", false); err != nil {
		return err
	}
	return &object.Null{}
}

func ppPrintFn(fn string, sortDicts bool) func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
	return func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		vals, err := ppBind(fn, []string{"object", "stream", "indent", "width", "depth"}, 1, args, kwargs)
		if err != nil {
			return err
		}
		def := defaultPPOptions()
		def.sortDicts = sortDicts
		opts, err := ppParseOptions(def, vals)
		if err != nil {
			return err
		}
		return ppPrint(ctx, vals["object"], vals["stream"], opts)
	}
}

const ppSignature = "(object, stream=None, indent=1, width=80, depth=None, *, compact=False, expand=False, sort_dicts=True, underscore_numbers=False)"

var PprintLibrary = object.NewLibrary(PprintLibraryName, map[string]*object.Builtin{
	"pprint": {
		Fn: ppPrintFn("pprint", true),
		HelpText: "pprint" + ppSignature + ` - Pretty-print a value

Writes the formatted value and a newline to stream (standard output when
None); stream may be any object with a write() method, such as io.StringIO
or sys.stderr. Layout matches Python's pprint: containers wider than width
are split one item per line, dicts are sorted by key unless sort_dicts=False,
long strings and bytes are split into adjacent literals, nesting deeper than
depth shows as ..., and a container inside itself as <Recursion on ...>.

  indent             - Spaces added per nesting level
  width              - Target line width
  depth              - Levels to show (None for all)
  compact            - Pack several short items on each line
  expand             - Lay out like json.dumps(indent=...)
  sort_dicts         - Sort dict keys
  underscore_numbers - Group int digits with _

Example:
  import pprint
  pprint.pprint({"b": [1, 2], "a": "x" * 100}, width=40)`,
	},
	"pp": {
		Fn:       ppPrintFn("pp", false),
		HelpText: "pp(object, *args, sort_dicts=False, **kwargs) - pprint() with dicts kept in insertion order",
	},
	"pformat": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := ppBind("pformat", []string{"object", "indent", "width", "depth"}, 1, args, kwargs)
			if err != nil {
				return err
			}
			opts, err := ppParseOptions(defaultPPOptions(), vals)
			if err != nil {
				return err
			}
			text, err := newPrettyPrinter(ctx, opts).pformat(vals["object"])
			if err != nil {
				return err
			}
			return object.NewString(text)
		},
		HelpText: "pformat(object, indent=1, width=80, depth=None, *, compact=False, expand=False, sort_dicts=True, underscore_numbers=False) - Return the pprint() text of a value (without a trailing newline)",
	},
	"saferepr": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			obj, err := ppOneArg("saferepr", args, kwargs)
			if err != nil {
				return err
			}
			rep, _, _, err := safeReprFlags(ctx, obj, defaultPPOptions(), 0)
			if err != nil {
				return err
			}
			return object.NewString(rep)
		},
		HelpText: "saferepr(object) - repr() on one line with dicts sorted and recursion shown as <Recursion on ...>",
	},
	"isreadable": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			obj, err := ppOneArg("isreadable", args, kwargs)
			if err != nil {
				return err
			}
			_, readable, _, err := safeReprFlags(ctx, obj, defaultPPOptions(), 0)
			if err != nil {
				return err
			}
			return object.NewBoolean(readable)
		},
		HelpText: "isreadable(object) - Whether saferepr(object) could be read back by eval() (False for recursive values)",
	},
	"isrecursive": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			obj, err := ppOneArg("isrecursive", args, kwargs)
			if err != nil {
				return err
			}
			_, _, recursive, err := safeReprFlags(ctx, obj, defaultPPOptions(), 0)
			if err != nil {
				return err
			}
			return object.NewBoolean(recursive)
		},
		HelpText: "isrecursive(object) - Whether object contains itself",
	},
}, map[string]object.Object{
	"PrettyPrinter": prettyPrinterClass,
}, "Pretty-print data structures (Python's pprint)")

func ppOneArg(fn string, args []object.Object, kwargs object.Kwargs) (object.Object, object.Object) {
	if err := errors.NoKwargs(fn, kwargs); err != nil {
		return nil, err
	}
	if len(args) != 1 {
		return nil, errors.NewTypeErrorTagged("%s() takes exactly one argument (%d given)", fn, len(args))
	}
	return args[0], nil
}

// ppState is what a PrettyPrinter instance holds.
type ppState struct {
	opts   ppOptions
	stream object.Object // nil for standard output
}

const ppStateField = "_pprint_state"

func ppStateOf(args []object.Object, method string) (*ppState, object.Object) {
	if len(args) > 0 {
		if inst, ok := args[0].(*object.Instance); ok {
			if w, ok := inst.Field(ppStateField).(*object.ClientWrapper); ok {
				if st, ok := w.Client.(*ppState); ok {
					return st, nil
				}
			}
		}
	}
	return nil, errors.NewTypeErrorTagged("PrettyPrinter.%s() needs a PrettyPrinter instance", method)
}

func ppMethod(name, help string, fn func(ctx context.Context, st *ppState, obj object.Object) object.Object) *object.Builtin {
	return &object.Builtin{
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs(name, kwargs); err != nil {
				return err
			}
			st, err := ppStateOf(args, name)
			if err != nil {
				return err
			}
			if len(args) != 2 {
				return errors.NewTypeErrorTagged("PrettyPrinter.%s() takes exactly one argument (%d given)", name, len(args)-1)
			}
			return fn(ctx, st, args[1])
		},
		HelpText: help,
	}
}

var prettyPrinterClass = &object.Class{
	Name: "PrettyPrinter",
	Methods: map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				var inst *object.Instance
				if len(args) > 0 {
					inst, _ = args[0].(*object.Instance)
					args = args[1:]
				}
				vals, err := ppBind("PrettyPrinter", []string{"indent", "width", "depth", "stream"}, 0, args, kwargs)
				if err != nil {
					return err
				}
				if inst == nil {
					return errors.NewTypeErrorTagged("PrettyPrinter.__init__() needs a PrettyPrinter instance")
				}
				opts, err := ppParseOptions(defaultPPOptions(), vals)
				if err != nil {
					return err
				}
				st := &ppState{opts: opts}
				if s := vals["stream"]; s != nil && s.Type() != object.NULL_OBJ {
					st.stream = s
				}
				inst.SetField(ppStateField, &object.ClientWrapper{TypeName: "PrettyPrinter", Client: st})
				return &object.Null{}
			},
			HelpText: "PrettyPrinter(indent=1, width=80, depth=None, stream=None, *, compact=False, expand=False, sort_dicts=True, underscore_numbers=False)",
		},
		"pprint": ppMethod("pprint", "pprint(object) - Write the formatted object and a newline to the printer's stream", func(ctx context.Context, st *ppState, obj object.Object) object.Object {
			return ppPrint(ctx, obj, st.stream, st.opts)
		}),
		"pformat": ppMethod("pformat", "pformat(object) - Return the formatted object", func(ctx context.Context, st *ppState, obj object.Object) object.Object {
			text, err := newPrettyPrinter(ctx, st.opts).pformat(obj)
			if err != nil {
				return err
			}
			return object.NewString(text)
		}),
		"isreadable": ppMethod("isreadable", "isreadable(object) - Whether the formatted object is readable by eval() and not recursive", func(ctx context.Context, st *ppState, obj object.Object) object.Object {
			_, readable, recursive, err := safeReprFlags(ctx, obj, st.opts, 0)
			if err != nil {
				return err
			}
			return object.NewBoolean(readable && !recursive)
		}),
		"isrecursive": ppMethod("isrecursive", "isrecursive(object) - Whether object contains itself", func(ctx context.Context, st *ppState, obj object.Object) object.Object {
			_, _, recursive, err := safeReprFlags(ctx, obj, st.opts, 0)
			if err != nil {
				return err
			}
			return object.NewBoolean(recursive)
		}),
	},
}
