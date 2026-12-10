package agent

import (
	"testing"

	scriptlib "github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/ai"
	extlibsmcp "github.com/paularlott/scriptling/extlibs/mcp"
	"github.com/paularlott/scriptling/extlibs/runtime"
	"github.com/paularlott/scriptling/stdlib"
)

func runMCPToolsScript(t *testing.T, script string) {
	t.Helper()
	p := scriptlib.New()
	stdlib.RegisterAll(p)
	ai.Register(p)
	Register(p)
	runtime.RegisterMCP(p)
	extlibsmcp.RegisterToolHelpers(p)

	result, err := p.Eval(script)
	if err != nil {
		t.Fatalf("script failed: %v", err)
	}
	if str, err := result.AsString(); err != nil || str != "OK" {
		t.Fatalf("expected 'OK', got: %v (err: %v)", result, err)
	}
}

const mcpToolkit = `
import json
import scriptling.ai as ai
import scriptling.ai.agent as agent
import scriptling.runtime.mcp as mcp
import scriptling.mcp.tool as tool

TAGS = {"RELEASE NOTE": 887, "SKIPPED PLANNER": 663}

def tag_id(name):
    return TAGS[name]

@mcp.tool("Add tags to a work request", params={
    "request": {"type": "int", "description": "Work request number"},
    "tags": {"type": "array:string", "description": "Tag names"},
})
def add_tags(request, tags, dry_run=False):
    return {"request": request, "is_int": isinstance(request, int), "ids": [tag_id(n) for n in tags], "dry_run": dry_run}

@mcp.tool("Halve a number", params={"x": {"type": "float", "description": "Number to halve"}})
def halve(x):
    return {"half": x / 2, "is_float": isinstance(x, float)}

@mcp.tool("Fails on purpose")
def refuse(reason):
    tool.return_error("refused: " + reason)

@mcp.tool("Says hello")
def hello(name):
    tool.return_string("hello " + name)

@mcp.tool("Raises")
def boom():
    raise ValueError("it broke")

@mcp.resource("res://x", name="x", description="A resource")
def res():
    return "x"
`

// The decorated tools are added with the schema the decorator and the
// signature give; resources and plain helpers are not tools.
func TestAddMCPToolsSchemas(t *testing.T) {
	runMCPToolsScript(t, mcpToolkit+`
tools = ai.ToolRegistry()
tools.add("plain", "A plain tool", {"msg": "string"}, lambda args: args["msg"])
assert tools.add_mcp_tools() == 5

schemas = tools.build()
names = [s["function"]["name"] for s in schemas]
assert names == ["plain", "add_tags", "halve", "refuse", "hello", "boom"], str(names)

add = schemas[1]["function"]
assert add["description"] == "Add tags to a work request"
params = add["parameters"]
assert params["properties"]["request"]["type"] == "integer", str(params)
assert params["properties"]["request"]["description"] == "Work request number"
assert params["properties"]["tags"]["type"] == "array", str(params)
assert params["properties"]["dry_run"]["type"] == "boolean", str(params)
assert sorted(params["required"]) == ["request", "tags"], str(params)

# Adding again replaces the tools rather than listing them twice.
assert tools.add_mcp_tools() == 5
assert len(tools.build()) == 6

"OK"
`)
}

// The agent loop calls decorated tools: arguments arrive as keyword arguments
// of their declared types, return_* answers are the results, and return_error
// and exceptions reach the model as errors.
func TestAgentCallsMCPTools(t *testing.T) {
	runMCPToolsScript(t, mcpToolkit+`
def call(i, name, args):
    return {"id": "c" + str(i), "type": "function", "function": {"name": name, "arguments": json.dumps(args)}}

class MockClient:
    def __init__(self):
        self.calls = 0
        self.results = {}
    def completion(self, model, messages, **kwargs):
        self.calls += 1
        if self.calls == 1:
            return {"choices": [{"message": {"role": "assistant", "content": "", "tool_calls": [
                call(1, "add_tags", {"request": 94872, "tags": ["RELEASE NOTE", "SKIPPED PLANNER"]}),
                call(2, "halve", {"x": 3}),
                call(3, "refuse", {"reason": "no"}),
                call(4, "hello", {"name": "Pat"}),
                call(5, "boom", {}),
                call(6, "add_tags", {"request": 1, "tags": []}),
            ]}}]}
        for m in messages:
            if m["role"] == "tool":
                self.results[m["tool_call_id"]] = m["content"]
        return {"choices": [{"message": {"role": "assistant", "content": "done"}}]}

tools = ai.ToolRegistry()
tools.add_mcp_tools()
client = MockClient()
bot = agent.Agent(client, tools=tools, model="m")
assert bot.trigger("tag it")["content"] == "done"

r = client.results
added = json.loads(r["c1"])
assert added == {"request": 94872, "is_int": True, "ids": [887, 663], "dry_run": False}, r["c1"]
halved = json.loads(r["c2"])
assert halved == {"half": 1.5, "is_float": True}, r["c2"]
assert r["c3"] == "Error: refused: no", r["c3"]
assert r["c4"] == "hello Pat", r["c4"]
assert r["c5"].startswith("Error:") and "it broke" in r["c5"], r["c5"]
# A response set by an earlier call (return_string above) is not taken for this one.
assert json.loads(r["c6"])["request"] == 1, r["c6"]
"OK"
`)
}

// A script with no decorated tools adds none, and the registry still works.
func TestAddMCPToolsWithoutDecorators(t *testing.T) {
	runMCPToolsScript(t, `
import scriptling.ai as ai
tools = ai.ToolRegistry()
assert tools.add_mcp_tools() == 0
assert tools.build() == []
"OK"
`)
}
