package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling/conversion"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/evaluator"
	"github.com/paularlott/scriptling/extlibs/mcp/toolspec"
	"github.com/paularlott/scriptling/object"
)

const addMCPToolsHelp = `add_mcp_tools() - Add the tools this script defines with @mcp.tool

Adds every function decorated with @mcp.tool (scriptling.runtime.mcp) in this
script, with the parameters, types and descriptions the decorator and the
function's signature give, so an agent can call them. Call it after the
decorated functions are defined. A tool already in the registry under the same
name is replaced.

The agent's JSON arguments reach the function as keyword arguments, each
converted to its declared type (an int parameter gets an int). The function
answers by returning a value, or with tool.return_string, return_object,
return_structured or return_error (scriptling.mcp.tool); return_error and an
exception are reported to the model as an error.

Returns:
  int: The number of tools added

Example:
  import scriptling.ai as ai
  import scriptling.runtime.mcp as mcp

  @mcp.tool("Add two numbers", params={"a": {"type": "int"}, "b": {"type": "int"}})
  def add(a, b):
      return a + b

  tools = ai.ToolRegistry()
  tools.add_mcp_tools()`

// registryAddMCPToolsMethod adds the script's @mcp.tool functions, read from
// the registry the decorator keeps in the script's globals.
func registryAddMCPToolsMethod(self *object.Instance, ctx context.Context) object.Object {
	data, errObj := getRegistryData(self)
	if errObj != nil {
		return errObj
	}
	env := evaluator.GetEnvFromContext(ctx)
	registryObj, ok := env.Get(toolspec.RegistryVar)
	if !ok {
		return object.NewInteger(0) // nothing decorated
	}
	entries, ok := registryObj.(*object.List)
	if !ok {
		return &object.Error{Message: fmt.Sprintf("Registry.add_mcp_tools: %s is not a list", toolspec.RegistryVar)}
	}

	added := 0
	for i, elem := range entries.Elements {
		entry, ok := elem.(*object.Dict)
		if !ok {
			return &object.Error{Message: fmt.Sprintf("Registry.add_mcp_tools: registry entry %d is not a dict", i)}
		}
		if kind := toolspec.DictString(entry, "type"); kind != "" && kind != "tool" {
			continue // a resource, prompt or skill
		}
		name, meta, err := toolspec.Decode(entry, env.Get)
		if err != nil {
			return &object.Error{Message: fmt.Sprintf("Registry.add_mcp_tools: registry entry %d: %v", i, err)}
		}
		fnObj, _ := env.Get(name)
		fn, ok := fnObj.(*object.Function)
		if !ok {
			return &object.Error{Message: fmt.Sprintf("Registry.add_mcp_tools: %q is not a function", name)}
		}
		schema, err := inputSchema(name, meta)
		if err != nil {
			return &object.Error{Message: fmt.Sprintf("Registry.add_mcp_tools: tool %q: %v", name, err)}
		}

		def := toolDef{name: name, description: meta.Description, schema: schema}
		replaced := false
		for j := range data.tools {
			if data.tools[j].name == name {
				data.tools[j] = def
				replaced = true
				break
			}
		}
		if !replaced {
			data.tools = append(data.tools, def)
		}
		data.handlers[name] = mcpToolHandler(fn, toolspec.ParamTypes(meta.Parameters))
		added++
	}
	return object.NewInteger(int64(added))
}

// inputSchema is the tool's parameters as the JSON Schema an MCP server would
// list for it, as plain Go values build() can embed.
func inputSchema(name string, meta *toolmetadata.ToolMetadata) (map[string]any, error) {
	builder, err := toolmetadata.BuildMCPTool(name, meta)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(builder.ToMCPTool().InputSchema)
	if err != nil {
		return nil, err
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return schema, nil
}

// mcpToolHandler adapts a decorated tool function to the registry's handler
// convention, handler(args): the arguments dict becomes keyword arguments of
// their declared types, and a response set with tool.return_* is the result.
func mcpToolHandler(fn *object.Function, types map[string]string) *object.Builtin {
	return &object.Builtin{
		Fn: func(ctx context.Context, _ object.Kwargs, args ...object.Object) object.Object {
			eval := evaliface.FromContext(ctx)
			if eval == nil {
				return &object.Error{Message: "add_mcp_tools: no evaluator in context"}
			}
			var callArgs map[string]any
			if len(args) > 0 {
				callArgs, _ = conversion.ToGo(args[0]).(map[string]any)
			}
			kwargs := make(map[string]object.Object, len(callArgs))
			for k, v := range toolspec.TypedToolArgs(callArgs, types) {
				kwargs[k] = conversion.FromGo(v)
			}

			// return_* records its response in the script's globals; one left
			// by an earlier call must not be taken for this call's.
			fn.Env.SetGlobal(toolspec.ResponseVar, object.NewString(""))
			fn.Env.SetGlobal(toolspec.ResponseStructuredVar, object.NewBoolean(false))

			result := eval.CallObjectFunction(ctx, fn, nil, kwargs, evaluator.GetEnvFromContext(ctx))

			exit, exited := result.(*object.Exception)
			exited = exited && exit.IsSystemExit()
			if respObj, ok := fn.Env.Get(toolspec.ResponseVar); ok {
				if s, ok := respObj.(*object.String); ok && s.StringValue() != "" {
					if exited && exit.Code != 0 {
						return &object.Error{Message: errorMessage(s.StringValue())}
					}
					return s
				}
			}
			if exited {
				if exit.Code != 0 {
					return &object.Error{Message: fmt.Sprintf("tool exited with code %d", exit.Code)}
				}
				return &object.Null{}
			}
			return result
		},
		HelpText: fmt.Sprintf("%s - an @mcp.tool function adapted for the agent loop", fn.Name),
	}
}

// errorMessage takes the message out of return_error's {"error": "..."} body,
// so the model reads the message itself.
func errorMessage(body string) string {
	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && parsed.Error != "" {
		return parsed.Error
	}
	return body
}
