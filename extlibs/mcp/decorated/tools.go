// Package decorated reads the tools a script registers with the
// scriptling.runtime.mcp decorators (@mcp.tool) and calls them, in an
// interpreter the host has already set up.
//
// The scriptling CLI's MCP server builds its own interpreter for each tool
// (scriptling-cli/mcp). A host that runs tools in its own sandbox, with its
// own libraries and limits, uses this package instead:
//
//	p := scriptling.New()
//	runtime.RegisterMCP(p)             // the @mcp.tool decorator
//	// ... register the host's own libraries ...
//	if _, err := p.EvalWithContext(ctx, src); err != nil { ... }
//	tools, err := decorated.ToolsFromInterpreter(p)
//	resp, err := decorated.CallTool(ctx, p, tools[0].FuncName, args, tools[0].Meta.Parameters)
package decorated

import (
	"fmt"

	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/mcp/toolspec"
	"github.com/paularlott/scriptling/object"
)

// Tool is a tool registered with @mcp.tool(): its name, the function that
// implements it and its metadata (description, parameters, title and hints).
type Tool struct {
	Name     string
	FuncName string
	Meta     *toolmetadata.ToolMetadata
}

// ToolsFromInterpreter returns the tools registered with @mcp.tool() in p,
// whose source the caller has already evaluated. Each tool's parameters come
// from its function's signature (required when it has no default), with the
// decorator's params metadata applied and the type inferred from a literal
// default when none is given. Resources, prompts and skills registered in the
// same source are left out. No registry (nothing decorated) is no tools and no
// error.
func ToolsFromInterpreter(p *scriptling.Scriptling) ([]Tool, error) {
	registryObj, getErr := p.GetVarAsObject(toolspec.RegistryVar)
	if getErr != nil {
		return nil, nil
	}
	registryList, ok := registryObj.(*object.List)
	if !ok {
		return nil, fmt.Errorf("%s is not a list", toolspec.RegistryVar)
	}

	var tools []Tool
	for i, elem := range registryList.Elements {
		entry, ok := elem.(*object.Dict)
		if !ok {
			return nil, fmt.Errorf("registry entry %d is not a dict", i)
		}
		if kind := toolspec.DictString(entry, "type"); kind != "" && kind != "tool" {
			continue
		}
		tool, err := DecodeTool(entry, p)
		if err != nil {
			return nil, fmt.Errorf("registry entry %d: %w", i, err)
		}
		tools = append(tools, *tool)
	}
	return tools, nil
}

// DecodeTool converts one @mcp.tool() entry of __mcp_registry into a Tool.
// p is the interpreter that evaluated the source: the tool's function is
// looked up in it to read its signature.
func DecodeTool(entry *object.Dict, p *scriptling.Scriptling) (*Tool, error) {
	name, meta, err := toolspec.Decode(entry, func(n string) (object.Object, bool) {
		obj, err := p.GetVarAsObject(n)
		return obj, err == nil
	})
	if err != nil {
		return nil, err
	}
	return &Tool{Name: name, Meta: meta, FuncName: name}, nil
}
