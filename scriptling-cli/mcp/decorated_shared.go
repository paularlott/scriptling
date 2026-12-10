package mcp

import (
	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling/extlibs/mcp/decorated"
	"github.com/paularlott/scriptling/extlibs/mcp/toolspec"
)

// The decorator decoding lives in extlibs/mcp/toolspec and the tool calling in
// extlibs/mcp/decorated, so a host can use them in its own interpreter; the
// CLI's handlers share them.
var (
	dictGetString              = toolspec.DictString
	dictGetBool                = toolspec.DictBool
	dictGetStringList          = toolspec.DictStringList
	dictGetUIToolMeta          = toolspec.DictUIToolMeta
	dictGetIcons               = toolspec.DictIcons
	applyToolTitleAndHints     = toolspec.ApplyToolTitleAndHints
	normalizeParamType         = toolspec.NormalizeParamType
	pythonStyleJSONNumbers     = toolspec.PythonStyleJSONNumbers
	isStructuredResponse       = decorated.IsStructuredResponse
	structuredResponseFromJSON = decorated.StructuredResponseFromJSON
	toolResultToResponse       = decorated.ResultToResponse
)

// ParamTypes maps each declared parameter's name to its type string, for
// TypedToolArgs. A nil or empty list gives a nil map. See toolspec.ParamTypes.
func ParamTypes(declared []toolmetadata.ToolParameter) map[string]string {
	return toolspec.ParamTypes(declared)
}

// TypedToolArgs returns a copy of a tool call's JSON arguments with each one
// converted to its declared type. See toolspec.TypedToolArgs.
func TypedToolArgs(args map[string]any, types map[string]string) map[string]any {
	return toolspec.TypedToolArgs(args, types)
}
