package stdlib_test

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/stdlib"
)

const etPrelude = `import io
import xml.etree.ElementTree as ET
doc = '''<?xml version="1.0"?>
<data xmlns:h="http://example.com/h">
  <country name="Liechtenstein">
    <rank>1</rank>
    <year>2008</year>
    <neighbor name="Austria" direction="E"/>
    <neighbor name="Switzerland" direction="W"/>
  </country>
  <country name="Singapore">
    <rank>4</rank>
    <neighbor name="Malaysia" direction="N"/>
    <h:note>hi &amp; bye</h:note>
  </country>
  <country name="Panama">
    <rank>68</rank>
    <neighbor name="Costa Rica" direction="W"/>
    <neighbor name="Colombia" direction="E"/>
  </country>
</data>'''
root = ET.fromstring(doc)
def names(elems):
    return [e.get("name") for e in elems]`

// Expected values were produced with CPython 3.
func TestElementTreeParseAndNavigate(t *testing.T) {
	runPyCases(t, newStdlibOnly, etPrelude, []pyCase{
		{"root", `[root.tag, root.attrib, len(root), root.text]`, "['data', {}, 3, '\\n  ']"},
		{"children", `[(c.tag, c.get("name"), c.find("rank").text) for c in root]`,
			"[('country', 'Liechtenstein', '1'), ('country', 'Singapore', '4'), ('country', 'Panama', '68')]"},
		{"tail", `root[0].tail`, "\n  "},
		{"iter tag", `names(root.iter("neighbor"))`, "['Austria', 'Switzerland', 'Malaysia', 'Costa Rica', 'Colombia']"},
		{"iter all", `[e.tag for e in root[0].iter()]`, "['country', 'rank', 'year', 'neighbor', 'neighbor']"},
		{"iter star", `len(list(root.iter("*")))`, "14"},
		{"itertext", `"".join(root[1].itertext()).split()`, "['4', 'hi', '&', 'bye']"},
		{"indexing", `[root[0].get("name"), root[-1].get("name"), names(root[0:2])]`, "['Liechtenstein', 'Panama', ['Liechtenstein', 'Singapore']]"},
		{"get default", `[root[0].get("nope"), root[0].get("nope", "d")]`, "[None, 'd']"},
		{"keys items", `[root[0][2].keys(), root[0][2].items()]`, "[['name', 'direction'], [('name', 'Austria'), ('direction', 'E')]]"},
		{"namespaced tag", `root[1][2].tag`, "{http://example.com/h}note"},
		{"comments and PIs dropped", `ET.fromstring("<a>x<!--c-->y<?pi z?>z</a>").text`, "xyz"},
		{"default namespace", `ET.fromstring('<a xmlns="http://d"><b/></a>')[0].tag`, "{http://d}b"},
		{"xml prefix", `ET.fromstring('<a xml:lang="en"/>').attrib`, "{'{http://www.w3.org/XML/1998/namespace}lang': 'en'}"},
		{"xmlns not in attrib", `ET.fromstring('<p:a xmlns:p="u" p:x="1" y="2"/>').attrib`, "{'{u}x': '1', 'y': '2'}"},
		{"cdata and refs", `ET.fromstring("<a><![CDATA[<x>]]>&#65;&lt;</a>").text`, "<x>A<"},
		{"bytes latin-1", `ET.fromstring(b"<?xml version='1.0' encoding='iso-8859-1'?><a>\xe9</a>").text`, "é"},
		{"str with declared encoding", `ET.fromstring('<?xml version="1.0" encoding="ISO-8859-1"?><a>é</a>').text`, "é"},
		{"XML alias", `ET.XML("<a/>").tag`, "a"},
		{"fromstringlist", `ET.fromstringlist(["<a>", "<b/>", "</a>"])[0].tag`, "b"},
		{"parse StringIO", `ET.parse(io.StringIO("<a><b>1</b></a>")).getroot().findtext("b")`, "1"},
		{"ElementTree file", `ET.ElementTree(file=io.StringIO("<q/>")).getroot().tag`, "q"},
	})
}

func TestElementTreePaths(t *testing.T) {
	runPyCases(t, newStdlibOnly, etPrelude, []pyCase{
		{"child", `names(root.findall("country"))`, "['Liechtenstein', 'Singapore', 'Panama']"},
		{"star", `len(root.findall("*/*"))`, "10"},
		{"descendant attr value", `names(root.findall(".//neighbor[@direction='W']"))`, "['Switzerland', 'Costa Rica']"},
		{"attr not equal", `names(root.findall(".//neighbor[@direction!='W']"))`, "['Austria', 'Malaysia', 'Colombia']"},
		{"has attr", `len(root.findall(".//*[@direction]"))`, "5"},
		{"child text", `names(root.findall("country[rank='4']"))`, "['Singapore']"},
		{"has child", `names(root.findall("country[year]"))`, "['Liechtenstein']"},
		{"self text", `[e.tag for e in root.findall(".//*[.='68']")]`, "['rank']"},
		{"position", `[names(root.findall("country[2]")), names(root.findall("country[last()]")), names(root.findall("country[last()-1]"))]`,
			"[['Singapore'], ['Panama'], ['Singapore']]"},
		{"position per parent", `names(root.findall("*/neighbor[1]"))`, "['Austria', 'Malaysia', 'Costa Rica']"},
		{"parent", `[root.find("country/rank/..").get("name"), names(root.findall("country/neighbor/.."))]`, "['Liechtenstein', ['Liechtenstein', 'Singapore', 'Panama']]"},
		{"dot", `root.find(".").tag`, "data"},
		{"trailing slash", `len(root.findall("country/"))`, "10"},
		{"uri tag", `root.find(".//{http://example.com/h}note").text`, "hi & bye"},
		{"prefix map", `root.find(".//h:note", {"h": "http://example.com/h"}).text`, "hi & bye"},
		{"namespaces keyword", `root.findtext(".//h:note", namespaces={"h": "http://example.com/h"})`, "hi & bye"},
		{"wildcard namespace", `[e.tag for e in root.findall(".//{*}note")]`, "['{http://example.com/h}note']"},
		{"no namespace wildcard", `len(root.findall(".//{}*"))`, "12"},
		{"findtext", `[root.findtext("country/rank"), root.findtext("nope", "dflt"), root.findtext("nope"), root.findtext("country/neighbor")]`,
			"['1', 'dflt', None, '']"},
		{"find missing", `root.find("nope")`, "None"},
		{"iterfind", `names(root.iterfind("country"))`, "['Liechtenstein', 'Singapore', 'Panama']"},
		{"tree paths", `t = ET.ElementTree(root)
[t.find("country").get("name"), len(t.findall("//neighbor")), t.findtext("country/rank"), len(list(t.iter("rank")))]`, "['Liechtenstein', 5, '1', 3]"},
		{"absolute path", pyErr(`root.find("/data")`), "SyntaxError: cannot use absolute path on element"},
		{"unknown prefix", pyErr(`root.find("x:y")`), "SyntaxError: prefix 'x' not found in prefix map"},
		{"bad predicate", pyErr(`root.find("country[@]")`), "SyntaxError: invalid predicate"},
		{"position zero", pyErr(`root.find("country[0]")`), "SyntaxError: XPath position >= 1 expected"},
		{"bad descendant", pyErr(`root.find("a//[x]")`), "SyntaxError: invalid descendant"},
	})
}

func TestElementTreeBuildAndSerialize(t *testing.T) {
	runPyCases(t, newStdlibOnly, `import io
import xml.etree.ElementTree as ET
r = ET.Element("root", {"a": "1"}, b="2")
s = ET.SubElement(r, "child", id="x")
s.text = "t<&>"
s.tail = "tail"
ET.SubElement(r, "empty")
s.set("q", 'a"b\nc')`, []pyCase{
		{"bytes", `ET.tostring(r)`, `b'<root a="1" b="2"><child id="x" q="a&quot;b&#10;c">t&lt;&amp;&gt;</child>tail<empty /></root>'`},
		{"unicode", `ET.tostring(r, encoding="unicode")`, `<root a="1" b="2"><child id="x" q="a&quot;b&#10;c">t&lt;&amp;&gt;</child>tail<empty /></root>`},
		{"text method", `ET.tostring(r, encoding="unicode", method="text")`, "t<&>tail"},
		{"long empty", `ET.tostring(r, encoding="unicode", short_empty_elements=False)`, `<root a="1" b="2"><child id="x" q="a&quot;b&#10;c">t&lt;&amp;&gt;</child>tail<empty></empty></root>`},
		{"declaration", `ET.tostring(ET.Element("a"), encoding="utf-8", xml_declaration=True).decode()`, "<?xml version='1.0' encoding='utf-8'?>\n<a />"},
		{"latin-1 declaration", `ET.tostring(ET.Element("a"), encoding="iso-8859-1").decode()`, "<?xml version='1.0' encoding='iso-8859-1'?>\n<a />"},
		{"non-ascii", `u = ET.Element("u")
u.text = "café ☃"
[ET.tostring(u), ET.tostring(u, encoding="unicode"), ET.tostring(u, encoding="utf-8")]`, `[b'<u>caf&#233; &#9731;</u>', '<u>café ☃</u>', b'<u>caf\xc3\xa9 \xe2\x98\x83</u>']`},
		{"namespaces", `e = ET.Element("{http://a}x")
ET.SubElement(e, "{http://b}y", {"{http://a}z": "1"})
ET.SubElement(e, "{http://www.w3.org/2001/XMLSchema}t")
ET.tostring(e, encoding="unicode")`, `<ns0:x xmlns:ns0="http://a" xmlns:ns1="http://b" xmlns:xs="http://www.w3.org/2001/XMLSchema"><ns1:y ns0:z="1" /><xs:t /></ns0:x>`},
		{"html", `h = ET.fromstring("<html><body><br/><p>a<b>c</b></p><script>1 &lt; 2</script></body></html>")
ET.tostring(h, encoding="unicode", method="html")`, `<html><body><br><p>a<b>c</b></p><script>1 < 2</script></body></html>`},
		{"tostringlist", `ET.tostringlist(ET.Element("a"), encoding="unicode")`, "['<a />']"},
		{"round trip", `ET.tostring(ET.fromstring(ET.tostring(r)), encoding="unicode") == ET.tostring(r, encoding="unicode")`, "True"},
		{"unknown encoding", pyErr(`ET.tostring(r, encoding="klingon")`) + ".startswith('LookupError')", "True"},
		{"unserializable", pyErr(`ET.tostring(ET.Element("a", x=1))`), "TypeError: cannot serialize 1 (type int)"},
		{"repr", `repr(ET.Element("x")).startswith("<Element 'x' at 0x")`, "True"},
		{"iselement", `[ET.iselement(r), ET.iselement("r")]`, "[True, False]"},
		{"makeelement", `r.makeelement("m", {"k": "v"}).attrib`, "{'k': 'v'}"},
	})
}

func TestElementTreeMutation(t *testing.T) {
	runPyCases(t, newStdlibOnly, `import xml.etree.ElementTree as ET
r = ET.fromstring("<a><b/><c/></a>")
def tags(e):
    return [x.tag for x in e]`, []pyCase{
		{"append insert extend", `r.append(ET.Element("z"))
r.insert(0, ET.Element("first"))
r.insert(-1, ET.Element("pen"))
r.insert(100, ET.Element("end"))
r.extend([ET.Element("m1"), ET.Element("m2")])
tags(r)`, "['first', 'b', 'c', 'pen', 'z', 'end', 'm1', 'm2']"},
		{"remove", `r.remove(r[0])
tags(r)`, "['c']"},
		{"remove missing", pyErr(`r.remove(ET.Element("b"))`), "ValueError: list.remove(x): x not in list"},
		{"setitem delitem", `r[0] = ET.Element("zero")
del r[1]
tags(r)`, "['zero']"},
		{"index error", pyErr(`r[5]`) + ".startswith('IndexError')", "True"},
		{"clear", `r.set("k", "v")
r.text = "t"
r.clear()
[len(r), r.attrib, r.text, r.tail]`, "[0, {}, None, None]"},
		{"assign fields", `r.tag = "renamed"
r.attrib = {"x": "1"}
ET.tostring(r, encoding="unicode")`, `<renamed x="1"><b /><c /></renamed>`},
		{"append non-element", pyErr(`r.append("x")`) + ".startswith('TypeError')", "True"},
		{"subclass", `class My(ET.Element):
    def hello(self):
        return "hi " + self.tag
m = My("m", {"k": "v"})
[m.hello(), m.get("k"), isinstance(m, ET.Element), ET.tostring(m)]`, `['hi m', 'v', True, b'<m k="v" />']`},
	})
}

func TestElementTreeIndentAndWrite(t *testing.T) {
	runPyCases(t, newStdlibOnly, `import io
import xml.etree.ElementTree as ET
tree = ET.parse(io.StringIO("<a><b><c/></b><d>x</d></a>"))`, []pyCase{
		{"indent", `ET.indent(tree)
ET.tostring(tree.getroot(), encoding="unicode")`, "<a>\n  <b>\n    <c />\n  </b>\n  <d>x</d>\n</a>"},
		{"indent space level", `ET.indent(tree.getroot(), space="\t", level=1)
ET.tostring(tree.getroot(), encoding="unicode")`, "<a>\n\t\t<b>\n\t\t\t<c />\n\t\t</b>\n\t\t<d>x</d>\n\t</a>"},
		{"negative level", pyErr(`ET.indent(tree, level=-1)`), "ValueError: Initial indentation level must be >= 0, got -1"},
		{"write unicode", `buf = io.StringIO()
tree.write(buf, encoding="unicode")
buf.getvalue()`, "<a><b><c /></b><d>x</d></a>"},
		{"write declaration", `buf = io.StringIO()
tree.write(buf, encoding="unicode", xml_declaration=True)
buf.getvalue()`, "<?xml version='1.0' encoding='utf-8'?>\n<a><b><c /></b><d>x</d></a>"},
		{"empty tree", `ET.ElementTree().getroot()`, "None"},
	})
}

// ElementTree has no file access: paths are refused with a TypeError that
// says what to do instead.
func TestElementTreeNoFileAccess(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import xml.etree.ElementTree as ET", []pyCase{
		{"parse path", pyErr(`ET.parse("/etc/passwd")`) + ".startswith('TypeError: parse() needs a file-like object with read(), not a path')", "True"},
		{"parse explains", pyErr(`ET.parse("data.xml")`) + ".find('os.read_file()') > 0", "True"},
		{"parse bytes path", pyErr(`ET.parse(b"/etc/passwd")`) + ".startswith('TypeError')", "True"},
		{"ElementTree file path", pyErr(`ET.ElementTree(file="/etc/passwd")`) + ".startswith('TypeError')", "True"},
		{"write path", pyErr(`ET.ElementTree(ET.Element("a")).write("/tmp/out.xml")`) + ".startswith('TypeError: write() needs a file-like object with write(), not a path')", "True"},
		{"no read method", pyErr(`ET.parse(5)`) + ".startswith('TypeError')", "True"},
		// An external entity is never fetched: the reference is an error.
		{"external entity", pyErr(`ET.fromstring('<!DOCTYPE a [<!ENTITY x SYSTEM "file:///etc/passwd">]><a>&x;</a>')`),
			"ParseError: invalid character entity &x;: line 1"},
		{"external DTD ignored", `ET.fromstring('<!DOCTYPE a SYSTEM "http://example.com/a.dtd"><a>ok</a>').text`, "ok"},
	})
}

func TestElementTreeParseErrors(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import xml.etree.ElementTree as ET", []pyCase{
		{"unclosed", pyErr(`ET.fromstring("<a>")`) + ".startswith('ParseError: no element found')", "True"},
		{"mismatched", pyErr(`ET.fromstring("<a></b>")`) + ".startswith('ParseError: mismatched tag')", "True"},
		{"two roots", pyErr(`ET.fromstring("<a/><b/>")`) + ".startswith('ParseError: junk after document element')", "True"},
		{"trailing text", pyErr(`ET.fromstring("<a/>x")`) + ".startswith('ParseError: junk after document element')", "True"},
		{"text only", pyErr(`ET.fromstring("text")`) + ".startswith('ParseError')", "True"},
		{"empty", pyErr(`ET.fromstring("")`) + ".startswith('ParseError: no element found')", "True"},
		{"unbound prefix", pyErr(`ET.fromstring("<p:a/>")`) + ".startswith('ParseError: unbound prefix')", "True"},
		{"duplicate attribute", pyErr(`ET.fromstring("<a x='1' x='2'/>")`) + ".startswith('ParseError: duplicate attribute')", "True"},
		{"bad bytes encoding", pyErr(`ET.fromstring(b"<?xml version='1.0' encoding='ebcdic'?><a/>")`) + ".startswith('ParseError')", "True"},
		{"is SyntaxError", "try:\n    ET.fromstring('<a')\nexcept SyntaxError:\n    r = 'SyntaxError'\nr", "SyntaxError"},
		{"catch by name", "try:\n    ET.fromstring('<a')\nexcept ET.ParseError:\n    r = 'ParseError'\nr", "ParseError"},
		{"not a string", pyErr(`ET.fromstring(5)`) + ".startswith('TypeError')", "True"},
		{"custom parser", pyErr(`ET.fromstring("<a/>", parser=1)`) + ".startswith('ValueError')", "True"},
	})
}

// Entity declarations are never expanded, so the "billion laughs" attack
// and its relatives are parse errors.
func TestElementTreeEntityExpansion(t *testing.T) {
	laughs := `<?xml version="1.0"?>
<!DOCTYPE lolz [
 <!ENTITY lol "lol">
 <!ENTITY lol1 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;">
 <!ENTITY lol2 "&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;">
 <!ENTITY lol3 "&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;">
 <!ENTITY lol9 "&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;">
]>
<lolz>&lol9;</lolz>`
	p := newStdlibOnly()
	p.SetVar("doc", laughs)
	result, err := p.Eval("import xml.etree.ElementTree as ET\n" + pyErr("ET.fromstring(doc)"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := result.AsString(); !strings.HasPrefix(got, "ParseError: invalid character entity &lol9;") {
		t.Fatalf("got %s", got)
	}
}

// Nesting is capped as in the xml library, both when parsing and when a
// script builds a tree that contains itself.
func TestElementTreeDepthLimits(t *testing.T) {
	p := newStdlibOnly()
	p.SetVar("ok", nestedXML(stdlib.MaxXMLDepth))
	p.SetVar("deep", nestedXML(200000))
	runCase := func(name, script, wantPrefix string) {
		t.Helper()
		result, err := p.Eval("import xml.etree.ElementTree as ET\n" + script)
		if err != nil {
			t.Fatalf("%s: eval: %v", name, err)
		}
		if got, _ := result.AsString(); !strings.HasPrefix(got, wantPrefix) {
			t.Errorf("%s: got %q, want prefix %q", name, got, wantPrefix)
		}
	}
	runCase("at the cap", pyErr("ET.fromstring(ok)"), "no error")
	runCase("too deep", pyErr("ET.fromstring(deep)"), "ParseError: document nests more than 1000 levels deep")
	cycle := "e = ET.Element('a')\ne.append(e)\n"
	runCase("cycle tostring", cycle+pyErr("ET.tostring(e)"), "RuntimeError: element tree nests more than")
	runCase("cycle iter", cycle+pyErr("list(e.iter())"), "RuntimeError: element tree nests more than")
	runCase("cycle itertext", cycle+pyErr("list(e.itertext())"), "RuntimeError: element tree nests more than")
	runCase("cycle findall", cycle+pyErr("e.findall('.//a')"), "RuntimeError: element tree nests more than")
	runCase("cycle indent", cycle+pyErr("ET.indent(e)"), "RuntimeError: element tree nests more than")
	runCase("fan-out cycle", "e = ET.Element('a')\ne.append(e)\ne.append(e)\n"+pyErr("ET.tostring(e)"), "RuntimeError: element tree nests more than")
	// A deep tree built by hand serializes up to the cap.
	runCase("built deep", "r = ET.Element('r')\nc = r\nfor i in range(2000):\n    c = ET.SubElement(c, 'c')\n"+pyErr("ET.tostring(r)"), "RuntimeError: element tree nests more than")
}

// Positional predicates list each parent's same-tag children once per
// step, not once per element tested: 40,000 siblings take milliseconds.
func TestElementTreePositionManySiblings(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import xml.etree.ElementTree as ET", []pyCase{
		{"many", `root = ET.fromstring("<r>" + "<a/><b/>" * 20000 + "</r>")
[e.tag for e in root.findall("*[1]")] + [len(root.findall("a[last()]")), root.findall("b[last()-1]")[0] is root[-3]]`, "['a', 'b', 1, True]"},
	})
}

// Output and trees are held to the value limit.
func TestElementTreeValueLimit(t *testing.T) {
	p := scriptling.New(scriptling.WithMaxValueBytes(64 << 10))
	stdlib.RegisterAll(p)
	result, err := p.Eval(`import xml.etree.ElementTree as ET
r = ET.Element("r")
for i in range(3000):
    c = ET.SubElement(r, "child", name="n" * 20)
    c.text = "t" * 20
try:
    ET.tostring(r, encoding="unicode")
    out = "no error"
except MemoryError as e:
    out = "MemoryError"
out`)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := result.AsString(); got != "MemoryError" {
		t.Fatalf("got %s", got)
	}
	result, err = p.Eval(`try:
    ET.indent(ET.Element("a"), space="x" * 60000, level=100)
    out = "no error"
except MemoryError:
    out = "MemoryError"
out`)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := result.AsString(); got != "MemoryError" {
		t.Fatalf("indent: got %s", got)
	}
}

// The xml library keeps working beside the xml.etree packages.
func TestElementTreeCoexistsWithXML(t *testing.T) {
	runPyCases(t, newStdlibOnly, "", []pyCase{
		{"xml then etree", `import xml
import xml.etree.ElementTree as ET
[xml.loads("<a>1</a>"), ET.fromstring("<b/>").tag]`, "[{'a': '1'}, 'b']"},
		{"etree then xml", `import xml.etree.ElementTree
import xml
[xml.loads("<a>2</a>"), xml.etree.ElementTree.fromstring("<c/>").tag]`, "[{'a': '2'}, 'c']"},
		{"from package", `from xml.etree import ElementTree
ElementTree.tostring(ElementTree.Element("d"))`, "b'<d />'"},
		{"from module", `from xml.etree.ElementTree import Element, SubElement, tostring
e = Element("e")
SubElement(e, "f")
tostring(e, encoding="unicode")`, "<e><f /></e>"},
	})
}

// A document whose tree would not fit in the memory limit stops parsing
// with a MemoryError rather than finishing first.
func TestElementTreeParseBoundedByMemoryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("parses 4 MB of XML")
	}
	// Tiny elements: each costs far more as a tree than as text.
	text := "<r>" + strings.Repeat("<a/>", 1_000_000) + "</r>"
	const limit = 8 << 20
	p := scriptling.New(scriptling.WithMemoryLimit(limit))
	stdlib.RegisterAll(p)
	p.SetVar("text", text)
	sampler := startPeakHeapSampler()
	result, err := p.Eval(`
import xml.etree.ElementTree as ET
try:
    r = len(ET.fromstring(text))
except MemoryError as e:
    r = "caught: " + str(e)
r
`)
	grown := sampler.grown()
	overLimit(t, result, err)
	if grown > 4*limit {
		t.Fatalf("heap grew %d MiB while fromstring stopped at an 8 MiB limit", grown>>20)
	}
}
