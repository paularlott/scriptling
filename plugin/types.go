package plugin

import (
	"encoding/json"
)

const (
	// ProtocolVersion is the JSON-RPC plugin protocol version supported by this host.
	ProtocolVersion = "1.0"
	// NamespacePrefix is where plugins declaring a bare name register: a
	// plugin declaring "hello" becomes plugin.hello, keeping third-party
	// code visibly namespaced and unable to collide with single-word
	// built-in libraries. A name containing a dot is used verbatim — its
	// author owns the namespace ("paul.hello", or "scriptling.sqlite" for
	// first-party plugins whose imports match compiled-in builds) — and
	// registration refuses names already taken by another library.
	NamespacePrefix = "plugin."
	// PluginPeerEnv is the environment variable set (to the host version) on
	// every executable spawned as a plugin peer. Multi-role executables check
	// it to divert a bare invocation into plugin mode without a subcommand.
	PluginPeerEnv = "SCRIPTLING_PLUGIN_PEER"

	valueNull     = "null"
	valueBool     = "bool"
	valueInt      = "int"
	valueFloat    = "float"
	valueString   = "string"
	valueList     = "list"
	valueDict     = "dict"
	valueRemote   = "remote"
	valueCallback = "callback"
)

func declaredLibraryName(name string) string {
	if len(name) > len(NamespacePrefix) && name[:len(NamespacePrefix)] == NamespacePrefix {
		return name[len(NamespacePrefix):]
	}
	return name
}

// Metadata describes a loaded plugin library.
type Metadata struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Description  string   `json:"description"`
	Transport    string   `json:"transport,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Scheme       string   `json:"scheme,omitempty"` // the source scheme this plugin's fetcher serves
	Schema       Schema   `json:"schema"`
	// Custom is opaque host-defined manifest data the plugin declares at
	// handshake (Server.SetMetadata). Scriptling carries it verbatim and never
	// interprets it; a host reads it to learn plugin-specific declarations
	// without running plugin code. Nil when the plugin declared none.
	Custom map[string]any `json:"custom,omitempty"`
}

// Schema describes functions, classes, and constants exposed by a plugin.
type Schema struct {
	Functions []FunctionSchema `json:"functions"`
	Classes   []ClassSchema    `json:"classes"`
	Constants []ConstantSchema `json:"constants"`
	// Modules are companion script modules the plugin supplies beside its
	// own library (the SQLite plugin's Python-compatible sqlite3). They are
	// registered wherever the plugin library is, only under names still
	// free there, so a plugin can never replace a library the host has.
	Modules []ModuleSchema `json:"modules,omitempty"`
}

// ModuleSchema is a companion script module: a top-level module name and
// the Scriptling source registered under it.
type ModuleSchema struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// FunctionSchema describes a plugin function or supplied wrapper source.
type FunctionSchema struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ClassSchema describes a plugin class and its methods.
type ClassSchema struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Constructor FunctionSchema   `json:"constructor,omitempty"`
	Methods     []FunctionSchema `json:"methods,omitempty"`
	Properties  []PropertySchema `json:"properties,omitempty"`
	Source      string           `json:"source,omitempty"`
}

// PropertySchema describes a plugin class property.
type PropertySchema struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Settable    bool   `json:"settable,omitempty"`
}

// ConstantSchema describes a plugin constant.
type ConstantSchema struct {
	Name  string `json:"name"`
	Value Value  `json:"value"`
}

// Value is the JSON-RPC transport representation of Scriptling values.
type Value struct {
	Type     string           `json:"type"`
	Value    any              `json:"value,omitempty"`
	Items    []Value          `json:"items,omitempty"`
	Entries  map[string]Value `json:"entries,omitempty"`
	Remote   *RemoteRef       `json:"remote,omitempty"`
	Callback *CallbackRef     `json:"callback,omitempty"`
}

// RemoteRef identifies an object stored in a plugin process.
type RemoteRef struct {
	Library string `json:"library"`
	Class   string `json:"class"`
	ID      string `json:"id"`
}

// CallbackRef identifies a callback valid during one outer plugin call.
type CallbackRef struct {
	ID string `json:"id"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type batchRequest struct {
	Method string
	Params any
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type handshakeParams struct {
	Protocol     string   `json:"protocol"`
	Host         string   `json:"host"`
	HostVersion  string   `json:"host_version"`
	Transports   []string `json:"transports"`
	Capabilities []string `json:"capabilities"`
	// Policy is the host's security context for this plugin session:
	// filesystem path restrictions and the outbound network policy. Plugins
	// that understand it advertise the "policy" capability and enforce it on
	// file/network operations; older plugins ignore the field. Nil (or an
	// omitted block) means the host imposes no restrictions.
	Policy *Policy `json:"policy,omitempty"`
}

type handshakeResult struct {
	Protocol     string      `json:"protocol"`
	Transport    string      `json:"transport"`
	Library      libraryInfo `json:"library"`
	Capabilities []string    `json:"capabilities"`
	Scheme       string      `json:"scheme,omitempty"` // the source scheme this plugin's fetcher serves
	Schema       Schema      `json:"schema"`
}

type libraryInfo struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	// Custom is opaque host-defined manifest data (Server.SetMetadata). Sent
	// only when the plugin declared some; older plugins omit it and older
	// hosts ignore it, so it is fully backward-compatible.
	Custom map[string]any `json:"custom,omitempty"`
}

type functionCallParams struct {
	Name   string           `json:"name"`
	Args   []Value          `json:"args,omitempty"`
	Kwargs map[string]Value `json:"kwargs,omitempty"`
}

// fetchReadParams asks a fetcher plugin for one file. Path is a slash path
// relative to source; empty means the source itself is a single file (a
// script). Data in fetchReadResult is transported base64 ([]byte JSON
// encoding), which is what lets binary assets travel intact.
type fetchReadParams struct {
	Source string `json:"source"`
	Path   string `json:"path,omitempty"`
}

type fetchReadResult struct {
	Data []byte `json:"data,omitempty"`
}

type fetchGlobParams struct {
	Source  string `json:"source"`
	Pattern string `json:"pattern,omitempty"`
}

type fetchGlobResult struct {
	Entries []FetchEntry `json:"entries"`
}

type objectNewParams struct {
	Class  string           `json:"class"`
	Args   []Value          `json:"args,omitempty"`
	Kwargs map[string]Value `json:"kwargs,omitempty"`
}

type methodCallParams struct {
	ObjectID string           `json:"object_id"`
	Method   string           `json:"method"`
	Args     []Value          `json:"args,omitempty"`
	Kwargs   map[string]Value `json:"kwargs,omitempty"`
}

type objectDestroyParams struct {
	ObjectID string `json:"object_id"`
}

type callbackCallParams struct {
	ID     string           `json:"id"`
	Args   []Value          `json:"args,omitempty"`
	Kwargs map[string]Value `json:"kwargs,omitempty"`
}

type logParams struct {
	Level   string  `json:"level"`
	Message string  `json:"message"`
	Args    []Value `json:"args,omitempty"`
}
