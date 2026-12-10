package decorated

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	mcplib "github.com/paularlott/mcp"
	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/conversion"
	"github.com/paularlott/scriptling/extlibs/mcp/toolspec"
	"github.com/paularlott/scriptling/object"
)

// CallTool calls the decorated tool function funcName in p, whose source the
// caller has already evaluated, and returns its MCP tool response. args are
// the tool call's JSON arguments; each is converted to the type declared for
// it in declared (see toolspec.TypedToolArgs) and passed as a keyword argument.
//
// The response is what the function returned (see ResultToResponse), or what
// it set with tool.return_string, return_object, return_structured or
// return_error. An exception raised by the function is an error response, not
// an error: err is only for a response that could not be built. p may serve
// many calls; each call starts with no response set by an earlier one.
func CallTool(ctx context.Context, p *scriptling.Scriptling, funcName string, args map[string]any,
	declared []toolmetadata.ToolParameter) (*mcplib.ToolResponse, error) {
	// A response an earlier call set must not be taken for this call's.
	if err := p.SetObjectVar(toolspec.ResponseVar, object.NewString("")); err != nil {
		return nil, fmt.Errorf("failed to reset the tool response: %w", err)
	}
	if err := p.SetObjectVar(toolspec.ResponseStructuredVar, object.NewBoolean(false)); err != nil {
		return nil, fmt.Errorf("failed to reset the tool response: %w", err)
	}

	kwargs := scriptling.Kwargs(toolspec.TypedToolArgs(args, toolspec.ParamTypes(declared)))
	result, callErr := p.CallFunctionWithContext(ctx, funcName, kwargs)

	// tool.return_error / return_string / return_object / return_structured
	// set __mcp_response and raise SystemExit: the stored response is the
	// answer. return_error exits non-zero, so callErr says it is an error.
	if respObj, getErr := p.GetVarAsObject(toolspec.ResponseVar); getErr == nil {
		if s, ok := respObj.(*object.String); ok && s.StringValue() != "" {
			if callErr != nil {
				return mcplib.NewToolResponseError(s.StringValue()), nil
			}
			if IsStructuredResponse(p) {
				return StructuredResponseFromJSON(s.StringValue())
			}
			return mcplib.NewToolResponseText(s.StringValue()), nil
		}
	}

	if callErr != nil {
		return mcplib.NewToolResponseError(callErr.Error()), nil
	}
	return ResultToResponse(result)
}

// IsStructuredResponse reports whether the script marked its response for
// tool.return_structured() (rather than return_string/return_object), by
// setting toolspec.ResponseStructuredVar.
func IsStructuredResponse(p *scriptling.Scriptling) bool {
	v, err := p.GetVarAsObject(toolspec.ResponseStructuredVar)
	if err != nil {
		return false
	}
	b, ok := v.(*object.Boolean)
	return ok && b.BoolValue()
}

// StructuredResponseFromJSON builds a structured MCP tool response (both
// StructuredContent and, per the MCP spec's backwards-compatibility
// guidance, a text fallback) from the JSON tool.return_structured() already
// serialized and validated as a JSON object.
func StructuredResponseFromJSON(jsonText string) (*mcplib.ToolResponse, error) {
	// json.Decoder.UseNumber(), not json.Unmarshal: plain json.Unmarshal into
	// map[string]any decodes every JSON number as float64, which loses
	// precision for integers beyond 2^53 — and this text already went
	// through one JSON round trip to get here (the script's return value ->
	// this JSON string), with NewToolResponseStructured about to re-marshal
	// the decoded map for the wire, so a value that could've stayed exact
	// end-to-end would otherwise get silently rounded on the way through.
	// json.Number preserves the original digits and re-marshals identically.
	dec := json.NewDecoder(strings.NewReader(jsonText))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return nil, fmt.Errorf("failed to decode structured response: %w", err)
	}
	return mcplib.NewToolResponseStructured(data), nil
}

// ResultToResponse converts a decorated tool function's return value into an
// MCP tool response: a string, number or bool as text, a dict or list as JSON
// text, None as empty text, and an error or exception as an error response.
func ResultToResponse(result object.Object) (*mcplib.ToolResponse, error) {
	if result == nil {
		return mcplib.NewToolResponseText(""), nil
	}

	switch v := result.(type) {
	case *object.Null:
		return mcplib.NewToolResponseText(""), nil

	case *object.String:
		return mcplib.NewToolResponseText(v.StringValue()), nil

	case *object.Integer:
		s, _ := v.CoerceString()
		return mcplib.NewToolResponseText(s), nil

	case *object.Float:
		s, _ := v.CoerceString()
		return mcplib.NewToolResponseText(s), nil

	case *object.Boolean:
		s, _ := v.CoerceString()
		return mcplib.NewToolResponseText(s), nil

	case *object.Dict, *object.List:
		goVal := conversion.ToGo(result)
		jsonBytes, err := json.Marshal(goVal)
		if err != nil {
			return nil, mcplib.NewToolErrorInternal(fmt.Sprintf("failed to encode response as JSON: %v", err))
		}
		return mcplib.NewToolResponseText(string(jsonBytes)), nil

	case *object.Error:
		return mcplib.NewToolResponseError(v.Message), nil

	case *object.Exception:
		msg := v.Message
		if msg == "" {
			msg = "tool raised an exception"
		}
		return mcplib.NewToolResponseError(msg), nil

	default:
		// Fallback: coerce to string.
		if s, err := result.CoerceString(); err == nil {
			return mcplib.NewToolResponseText(s), nil
		}
		return mcplib.NewToolResponseText(""), nil
	}
}
