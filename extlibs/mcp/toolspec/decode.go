// Package toolspec decodes the tools a script registers with @mcp.tool()
// (scriptling.runtime.mcp) and converts a tool call's JSON arguments to the
// types the tool declares. It is support code with no interpreter or library
// of its own: extlibs/mcp/decorated uses it to run tools for a Go host, and
// scriptling.ai.tools uses it to hand them to the agent loop.
package toolspec

import (
	"fmt"
	"strings"

	mcplib "github.com/paularlott/mcp"
	"github.com/paularlott/mcp/toolmetadata"
	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/object"
)

// The globals the decorator and the tool helpers use. They match
// runtime.MCPRegistryVar, mcp.MCPResponseVarName and
// mcp.MCPResponseStructuredVarName, which this package does not import so
// that any library can use it without linking those (a test pins them).
const (
	RegistryVar           = "__mcp_registry"
	ResponseVar           = "__mcp_response"
	ResponseStructuredVar = "__mcp_response_structured"
)

// Lookup finds a global of the evaluated source by name, such as a tool's
// function.
type Lookup func(name string) (object.Object, bool)

// Decode converts one @mcp.tool() entry of __mcp_registry into the tool's
// name and metadata. lookup finds the tool's function, whose signature gives
// the parameters: required when they have no default, with the decorator's
// params metadata applied and the type inferred from a literal default when
// none is given.
func Decode(entry *object.Dict, lookup Lookup) (string, *toolmetadata.ToolMetadata, error) {
	name := DictString(entry, "name")
	if name == "" {
		return "", nil, fmt.Errorf("missing or empty 'name'")
	}

	description := DictString(entry, "description")
	discoverable := DictBool(entry, "discoverable")
	keywords := DictStringList(entry, "keywords")

	// Build parameters from the decorator's params dict + function signature.
	params, err := buildParamsFromRegistry(entry, name, lookup)
	if err != nil {
		return "", nil, err
	}

	ui, err := DictUIToolMeta(entry, "ui")
	if err != nil {
		return "", nil, fmt.Errorf("tool %q: %w", name, err)
	}

	icons, err := DictIcons(entry, "icons")
	if err != nil {
		return "", nil, fmt.Errorf("tool %q: %w", name, err)
	}

	meta := &toolmetadata.ToolMetadata{
		Description:  description,
		Keywords:     keywords,
		Discoverable: discoverable,
		Parameters:   params,
		UI:           ui,
		Icons:        icons,
	}
	if err := ApplyToolTitleAndHints(meta, entry); err != nil {
		return "", nil, fmt.Errorf("tool %q: %w", name, err)
	}

	return name, meta, nil
}

// buildParamsFromRegistry resolves the parameter list for a decorated tool by
// combining the decorator's params dict with the function signature. The
// function object is looked up by name.
func buildParamsFromRegistry(entry *object.Dict, funcName string, lookup Lookup) ([]toolmetadata.ToolParameter, error) {
	// Look up the function to inspect its signature.
	fnObj, ok := lookup(funcName)
	if !ok {
		return nil, fmt.Errorf("function %q not found in environment", funcName)
	}

	fn, ok := fnObj.(*object.Function)
	if !ok {
		return nil, fmt.Errorf("%q is not a function (got %s)", funcName, fnObj.Type())
	}

	// Extract param names and which have defaults.
	type sigParam struct {
		name       string
		hasDefault bool
	}
	var sigParams []sigParam
	for _, param := range fn.Parameters {
		paramName := param.Value()
		_, hasDefault := fn.DefaultValues[paramName]
		sigParams = append(sigParams, sigParam{name: paramName, hasDefault: hasDefault})
	}

	// Get the decorator's params dict (may be nil/absent).
	var paramsDict *object.Dict
	if pair, ok := entry.GetByString("params"); ok {
		if d, ok := pair.Value.(*object.Dict); ok {
			paramsDict = d
		}
	}

	// Cross-check: params dict keys must match signature params.
	if paramsDict != nil {
		for _, pair := range paramsDict.All() {
			keyStr, _ := pair.Key.AsString()
			if keyStr == "" {
				continue
			}
			found := false
			for _, sp := range sigParams {
				if sp.name == keyStr {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("params key %q does not match any parameter of function %q", keyStr, funcName)
			}
		}
	}

	// Build the parameter list from the function signature.
	var result []toolmetadata.ToolParameter
	for _, sp := range sigParams {
		tp := toolmetadata.ToolParameter{
			Name:     sp.name,
			Type:     "string", // default
			Required: !sp.hasDefault,
		}

		// If the params dict has metadata for this param, apply it.
		if paramsDict != nil {
			if pair, ok := paramsDict.GetByString(sp.name); ok {
				applyParamMetadata(&tp, pair.Value, sp, fn)
			}
		}

		// Infer type from default value if not explicitly set via params dict.
		if tp.Type == "string" && sp.hasDefault {
			if inferred := inferTypeFromDefault(fn, sp.name); inferred != "" {
				tp.Type = inferred
			}
		}

		result = append(result, tp)
	}

	return result, nil
}

// applyParamMetadata applies decorator params dict metadata to a ToolParameter.
// The value can be a string (description only) or a dict (type, description,
// optional required override).
func applyParamMetadata(tp *toolmetadata.ToolParameter, value object.Object, sp struct {
	name       string
	hasDefault bool
}, fn *object.Function) {
	switch v := value.(type) {
	case *object.String:
		tp.Description = v.StringValue()
	case *object.Dict:
		if descPair, ok := v.GetByString("description"); ok {
			if s, e := descPair.Value.AsString(); e == nil {
				tp.Description = s
			}
		}
		if typePair, ok := v.GetByString("type"); ok {
			if s, e := typePair.Value.AsString(); e == nil {
				tp.Type = NormalizeParamType(s)
			}
		}
		if reqPair, ok := v.GetByString("required"); ok {
			if b, e := reqPair.Value.AsBool(); e == nil {
				tp.Required = b
			}
		}
	}
}

// inferTypeFromDefault looks at a parameter's default value expression to
// infer the MCP type. This is a best-effort heuristic based on the AST
// literal type.
func inferTypeFromDefault(fn *object.Function, paramName string) string {
	expr, ok := fn.DefaultValues[paramName]
	if !ok || expr == nil {
		return ""
	}

	switch expr.(type) {
	case *ast.Boolean:
		return "boolean"
	case *ast.IntegerLiteral:
		return "integer"
	case *ast.FloatLiteral:
		return "number"
	default:
		return ""
	}
}

// NormalizeParamType normalizes type aliases to the canonical form expected by
// toolmetadata.BuildMCPTool.
func NormalizeParamType(t string) string {
	switch strings.ToLower(t) {
	case "int", "integer":
		return "integer"
	case "float", "number":
		return "number"
	case "bool", "boolean":
		return "boolean"
	case "string", "str":
		return "string"
	default:
		return t // pass through (e.g. "array:string")
	}
}

// --- dict helpers ---

// DictString returns d[key] as a string, or "" when it is missing or not a string.
func DictString(d *object.Dict, key string) string {
	pair, ok := d.GetByString(key)
	if !ok {
		return ""
	}
	s, _ := pair.Value.AsString()
	return s
}

// DictBool returns d[key] as a bool, or false when it is missing.
func DictBool(d *object.Dict, key string) bool {
	pair, ok := d.GetByString(key)
	if !ok {
		return false
	}
	b, _ := pair.Value.AsBool()
	return b
}

// DictStringList returns the strings in the list d[key], or nil when it is missing or not a list.
func DictStringList(d *object.Dict, key string) []string {
	pair, ok := d.GetByString(key)
	if !ok {
		return nil
	}
	list, ok := pair.Value.(*object.List)
	if !ok {
		return nil
	}
	var result []string
	for _, elem := range list.Elements {
		if s, e := elem.AsString(); e == nil {
			result = append(result, s)
		}
	}
	return result
}

// DictUIToolMeta reads the optional "ui" entry of d — a dict shaped like
// {"resourceUri": "ui://...", "visibility": ["model", "app"]} — into an
// mcp.UIToolMeta, per the MCP Apps extension (SEP-1865). Returns (nil, nil)
// when d has no "ui" key. Used by both the decorated (@mcp.tool) and
// register_request_tool registration paths; the legacy .toml format has its
// own equivalent in metadata.go (parseToolMetadata), since it decodes TOML
// rather than a scriptling dict.
//
// resourceUri is optional per spec: an "app"-only action tool — one only
// ever called by a view that's already open, such as a form submission —
// has no rendering purpose of its own and should omit it, declaring only
// visibility. At least one of the two must be present, or "ui" shouldn't
// have been set at all.
func DictUIToolMeta(d *object.Dict, key string) (*mcplib.UIToolMeta, error) {
	pair, ok := d.GetByString(key)
	if !ok {
		return nil, nil
	}
	uiDict, ok := pair.Value.(*object.Dict)
	if !ok {
		return nil, fmt.Errorf("%q must be a dict, got %s", key, pair.Value.Type())
	}
	resourceURI := DictString(uiDict, "resourceUri")
	visibility := DictStringList(uiDict, "visibility")
	if resourceURI == "" && len(visibility) == 0 {
		return nil, fmt.Errorf("%q requires at least one of \"resourceUri\" or \"visibility\"", key)
	}
	return &mcplib.UIToolMeta{
		ResourceURI: resourceURI,
		Visibility:  visibility,
	}, nil
}

// DictIcons reads the optional "icons" entry of d — a list of dicts shaped
// like {"src": "https://...", "mimeType": "image/png", "sizes": ["48x48"],
// "theme": "light"} — into a slice of mcp.Icon, per the MCP icons
// convention. Returns (nil, nil) when d has no "icons" key. Used by both the
// decorated (@mcp.tool) and register_request_tool registration paths; the
// legacy .toml format has its own equivalent in metadata.go
// (parseToolMetadata), since it decodes TOML rather than a scriptling dict.
func DictIcons(d *object.Dict, key string) ([]mcplib.Icon, error) {
	pair, ok := d.GetByString(key)
	if !ok {
		return nil, nil
	}
	list, ok := pair.Value.(*object.List)
	if !ok {
		return nil, fmt.Errorf("%q must be a list, got %s", key, pair.Value.Type())
	}
	icons := make([]mcplib.Icon, 0, len(list.Elements))
	for i, elem := range list.Elements {
		iconDict, ok := elem.(*object.Dict)
		if !ok {
			return nil, fmt.Errorf("%q[%d] must be a dict, got %s", key, i, elem.Type())
		}
		src := DictString(iconDict, "src")
		if src == "" {
			return nil, fmt.Errorf("%q[%d] requires a non-empty \"src\"", key, i)
		}
		icons = append(icons, mcplib.Icon{
			Src:      src,
			MimeType: DictString(iconDict, "mimeType"),
			Sizes:    DictStringList(iconDict, "sizes"),
			Theme:    DictString(iconDict, "theme"),
		})
	}
	return icons, nil
}

// toolHintKeys maps the snake_case registration keys of a tool's behaviour
// hints to the field of ToolMetadata each one sets.
var toolHintKeys = []struct {
	key   string
	field func(*toolmetadata.ToolMetadata) **bool
}{
	{"read_only", func(m *toolmetadata.ToolMetadata) **bool { return &m.ReadOnly }},
	{"destructive", func(m *toolmetadata.ToolMetadata) **bool { return &m.Destructive }},
	{"idempotent", func(m *toolmetadata.ToolMetadata) **bool { return &m.Idempotent }},
	{"open_world", func(m *toolmetadata.ToolMetadata) **bool { return &m.OpenWorld }},
}

// ApplyToolTitleAndHints reads the optional "title" (str) and the behaviour
// hints "read_only", "destructive", "idempotent" and "open_world" (bool) of
// d into meta; they become the tool's title and annotations in tools/list.
// A missing key or None leaves the value unset, so a hint takes the spec
// default (not read-only, possibly destructive, not idempotent, open world).
// Any other type is an error. Used by both the decorated (@mcp.tool) and
// register_request_tool paths; the .toml format decodes its own.
func ApplyToolTitleAndHints(meta *toolmetadata.ToolMetadata, d *object.Dict) error {
	if pair, ok := d.GetByString("title"); ok {
		switch v := pair.Value.(type) {
		case *object.Null:
		case *object.String:
			meta.Title = v.StringValue()
		default:
			return fmt.Errorf("\"title\" must be a string, got %s", pair.Value.Type())
		}
	}
	for _, h := range toolHintKeys {
		pair, ok := d.GetByString(h.key)
		if !ok {
			continue
		}
		switch v := pair.Value.(type) {
		case *object.Null:
		case *object.Boolean:
			b, _ := v.AsBool()
			*h.field(meta) = &b
		default:
			return fmt.Errorf("%q must be a bool, got %s", h.key, pair.Value.Type())
		}
	}
	return nil
}
