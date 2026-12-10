package decorated

import (
	"context"
	"strings"
	"testing"

	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling"
	extlibsmcp "github.com/paularlott/scriptling/extlibs/mcp"
	"github.com/paularlott/scriptling/extlibs/mcp/toolspec"
	"github.com/paularlott/scriptling/extlibs/runtime"
)

// newInterpreter is how a host sets one up: its own interpreter with the
// decorator and the tool helpers registered, the source already evaluated.
func newInterpreter(t *testing.T, src string) *scriptling.Scriptling {
	t.Helper()
	p := scriptling.New()
	runtime.RegisterMCP(p)
	extlibsmcp.RegisterToolHelpers(p)
	if _, err := p.EvalWithContext(context.Background(), src); err != nil {
		t.Fatalf("eval: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

const toolkit = `
import scriptling.runtime.mcp as mcp
import scriptling.mcp.tool as tool

TAGS = {"RELEASE NOTE": 887, "SKIPPED PLANNER": 663}

def tag_id(name):
    """A helper, not a tool."""
    return TAGS[name]

@mcp.tool("Add tags to a work request", params={
    "request": {"type": "int", "description": "Work request number"},
    "tags": {"type": "array:string", "description": "Tag names"},
}, destructive=False)
def add_tags(request, tags, dry_run=False):
    return {"request": request, "ids": [tag_id(n) for n in tags], "dry_run": dry_run}

@mcp.tool("How many tags there are", read_only=True, title="Tag count")
def count_tags(limit=10):
    return min(len(TAGS), limit)

@mcp.tool("Fails on purpose")
def fail(reason):
    tool.return_error("refused: " + reason)

@mcp.tool("Raises on purpose")
def boom():
    raise ValueError("it broke")

@mcp.tool("Says hello")
def hello(name):
    tool.return_string("hello " + name)

@mcp.resource("res://x", name="x", description="A resource")
def res():
    return "x"
`

func findTool(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found in %d tools", name, len(tools))
	return Tool{}
}

func param(t *testing.T, params []toolmetadata.ToolParameter, name string) toolmetadata.ToolParameter {
	t.Helper()
	for _, p := range params {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("parameter %q not found", name)
	return toolmetadata.ToolParameter{}
}

func TestToolsFromInterpreter(t *testing.T) {
	p := newInterpreter(t, toolkit)
	tools, err := ToolsFromInterpreter(p)
	if err != nil {
		t.Fatalf("ToolsFromInterpreter: %v", err)
	}
	// Decorated functions are tools; the helper and the resource are not.
	if len(tools) != 5 {
		t.Fatalf("got %d tools, want 5: %+v", len(tools), tools)
	}

	add := findTool(t, tools, "add_tags")
	if add.FuncName != "add_tags" || add.Meta.Description != "Add tags to a work request" {
		t.Errorf("add_tags = %+v", add)
	}
	if got := param(t, add.Meta.Parameters, "request"); got.Type != "integer" || !got.Required || got.Description != "Work request number" {
		t.Errorf("request = %+v", got)
	}
	if got := param(t, add.Meta.Parameters, "tags"); got.Type != "array:string" || !got.Required {
		t.Errorf("tags = %+v", got)
	}
	// A default makes it optional, and its literal gives the type.
	if got := param(t, add.Meta.Parameters, "dry_run"); got.Type != "boolean" || got.Required {
		t.Errorf("dry_run = %+v", got)
	}
	if add.Meta.Destructive == nil || *add.Meta.Destructive {
		t.Errorf("destructive = %v", add.Meta.Destructive)
	}

	count := findTool(t, tools, "count_tags")
	if count.Meta.ReadOnly == nil || !*count.Meta.ReadOnly || count.Meta.Title != "Tag count" {
		t.Errorf("count_tags meta = %+v", count.Meta)
	}
	if got := param(t, count.Meta.Parameters, "limit"); got.Type != "integer" || got.Required {
		t.Errorf("limit = %+v", got)
	}
}

func TestToolsFromInterpreterWithoutDecorators(t *testing.T) {
	p := newInterpreter(t, "x = 1\n")
	tools, err := ToolsFromInterpreter(p)
	if err != nil || tools != nil {
		t.Fatalf("got %v, %v; want no tools and no error", tools, err)
	}
}

func TestToolsFromInterpreterRejectsUnknownParam(t *testing.T) {
	p := newInterpreter(t, `
import scriptling.runtime.mcp as mcp

@mcp.tool("Bad", params={"missing": "not a parameter"})
def bad(present):
    return present
`)
	if _, err := ToolsFromInterpreter(p); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected an error naming the unknown parameter, got %v", err)
	}
}

func TestCallToolTypesItsArguments(t *testing.T) {
	p := newInterpreter(t, toolkit)
	tools, _ := ToolsFromInterpreter(p)
	add := findTool(t, tools, "add_tags")

	// JSON decodes 94872 as a float64; the declared integer type makes it an int.
	resp, err := CallTool(context.Background(), p, add.FuncName,
		map[string]any{"request": float64(94872), "tags": []any{"RELEASE NOTE", "SKIPPED PLANNER"}}, add.Meta.Parameters)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if resp.IsError {
		t.Fatalf("error response: %+v", resp)
	}
	want := `{"dry_run":false,"ids":[887,663],"request":94872}`
	if got := resp.Content[0].Text; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestCallToolResults(t *testing.T) {
	p := newInterpreter(t, toolkit)
	tools, _ := ToolsFromInterpreter(p)
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		tl := findTool(t, tools, name)
		resp, err := CallTool(context.Background(), p, tl.FuncName, args, tl.Meta.Parameters)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return resp.Content[0].Text, resp.IsError
	}

	if text, isErr := call("count_tags", map[string]any{"limit": float64(1)}); text != "1" || isErr {
		t.Errorf("count_tags = %q, %v", text, isErr)
	}
	// return_error sends its message as a JSON error body (libutil.ErrorJSONBody).
	if text, isErr := call("fail", map[string]any{"reason": "no"}); text != `{"error":"refused: no"}` || !isErr {
		t.Errorf("fail = %q, %v", text, isErr)
	}
	if text, isErr := call("boom", nil); !isErr || !strings.Contains(text, "it broke") {
		t.Errorf("boom = %q, %v", text, isErr)
	}
	// A response set by one call (return_error above) is not taken for the next.
	if text, isErr := call("count_tags", nil); text != "2" || isErr {
		t.Errorf("count_tags after an error = %q, %v", text, isErr)
	}
	if text, isErr := call("hello", map[string]any{"name": "Pat"}); text != "hello Pat" || isErr {
		t.Errorf("hello = %q, %v", text, isErr)
	}
	if text, isErr := call("count_tags", nil); text != "2" || isErr {
		t.Errorf("count_tags after return_string = %q, %v", text, isErr)
	}
}

// toolspec keeps its own copies of these names so any library can use it;
// they must stay the ones the decorator and the tool helpers set.
func TestToolspecNamesMatch(t *testing.T) {
	if toolspec.RegistryVar != runtime.MCPRegistryVar {
		t.Errorf("toolspec.RegistryVar = %q, runtime.MCPRegistryVar = %q", toolspec.RegistryVar, runtime.MCPRegistryVar)
	}
	if toolspec.ResponseVar != extlibsmcp.MCPResponseVarName {
		t.Errorf("toolspec.ResponseVar = %q, mcp.MCPResponseVarName = %q", toolspec.ResponseVar, extlibsmcp.MCPResponseVarName)
	}
	if toolspec.ResponseStructuredVar != extlibsmcp.MCPResponseStructuredVarName {
		t.Errorf("toolspec.ResponseStructuredVar = %q, mcp.MCPResponseStructuredVarName = %q",
			toolspec.ResponseStructuredVar, extlibsmcp.MCPResponseStructuredVarName)
	}
}
