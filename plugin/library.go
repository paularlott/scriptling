package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/paularlott/scriptling/conversion"
	"github.com/paularlott/scriptling/object"
)

type Registrar interface {
	RegisterLibrary(*object.Library)
}

// LibraryChecker is implemented by registrars that can report whether a
// library name is already taken; the plugin loader refuses plugins whose
// verbatim (dotted) name collides with it.
type LibraryChecker interface {
	HasLibrary(name string) bool
}

type ScriptLibraryRegistrar interface {
	RegisterScriptLibrary(name string, script string) error
}

type LibraryUnregistrar interface {
	UnregisterLibrary(name string)
	UnregisterScriptLibrary(name string)
}

// DefaultReleaseTimeout is used by Release and GC finalizers when no caller
// context is available. Use ReleaseWithContext for request-scoped cleanup.
const DefaultReleaseTimeout = 2 * time.Second

// RegisterLibraries registers the compiled-in plugins, the scriptling.plugin
// control library and every plugin the manager holds on the registrar, with
// process execution allowed. A plugin whose name the registrar already has
// (a registered library, or a module its library loader supplies) is skipped
// with a manager warning rather than shadowing it, so set the interpreter's
// library loader before calling this. pol is the optional host security
// policy.
func RegisterLibraries(registrar Registrar, manager *Manager, policy ...*Policy) {
	var pol *Policy
	if len(policy) > 0 {
		pol = policy[0]
	}
	RegisterLibrariesConfigured(registrar, manager, pol, true)
}

// SubprocessLibraryName is the library name whose absence from the enabled set
// means the host has disabled process execution ("--no-subprocess",
// "--disable-lib subprocess"). Kept here so callers can derive allowProcesses
// without importing extlibs/subprocess.
const SubprocessLibraryName = "subprocess"

// ProcessesAllowed reports whether disabledLibs leaves process execution on,
// so a caller can pass it straight to RegisterLibrariesConfigured.
func ProcessesAllowed(disabledLibs []string) bool {
	for _, n := range disabledLibs {
		if n == SubprocessLibraryName {
			return false
		}
	}
	return true
}

// RegisterLibrariesConfigured is RegisterLibraries with control over process
// execution. A stdio/executable plugin is a subprocess the script names and
// starts, so script-driven plugin.load() of an executable is allowed only
// where the host allows subprocesses: with allowProcesses false, the control
// library loads through an HTTP-only scope, so load()/load_path() of an
// executable is refused while HTTP(S) plugins (not subprocesses) still work.
// pol is the optional host security policy, as for RegisterLibraries.
func RegisterLibrariesConfigured(registrar Registrar, manager *Manager, pol *Policy, allowProcesses bool) {
	// Compiled-in plugins register first: scripts import them as plugin.<name>
	// exactly like discovered plugins, and the compiled-in library wins when
	// both are present. They register even with a nil manager so embedders
	// without external plugins still get the built-in set.
	compiledInNames := make(map[string]bool)
	for _, name := range CompiledInNames() {
		compiledInNames[name] = true
	}
	registerCompiledIn(registrar, pol)
	if manager == nil {
		return
	}
	var scriptRegistrar ScriptLibraryRegistrar
	if r, ok := registrar.(ScriptLibraryRegistrar); ok {
		scriptRegistrar = r
	}
	var unregistrar LibraryUnregistrar
	if r, ok := registrar.(LibraryUnregistrar); ok {
		unregistrar = r
	}
	// Script-driven plugin.load must obey the same restrictions the host
	// applies to the rest of the interpreter: when a policy is configured the
	// control library loads through a restricted scope, so a script cannot
	// spawn an executable outside the allowed paths or open a plugin
	// connection the network policy denies. The manager itself stays
	// unrestricted — the host's boot-time --plugin/--plugin-dir preloads are
	// trusted — and those already-loaded plugins remain visible through the
	// scope's parent chain.
	var scopeOpts []ScopeOption
	if pol != nil {
		scopeOpts = append(scopeOpts, WithExecPaths(pol.ExecPaths()))
	}
	if !allowProcesses {
		// Executable plugins are subprocesses; HTTP(S) plugins are not, so
		// restrict the control scope to HTTP transport rather than blocking
		// plugin loading entirely.
		scopeOpts = append(scopeOpts, WithTransport(TransportHTTP))
	}
	controlManager := manager
	if len(scopeOpts) > 0 {
		controlManager = manager.NewScope(scopeOpts...)
	}
	registrar.RegisterLibrary(NewControlLibrary(controlManager, registrar, scriptRegistrar, unregistrar))
	for _, metadata := range manager.List() {
		client, ok := manager.Get(metadata.Name)
		if !ok {
			continue
		}
		// A discovered plugin that declares the same library name as a
		// compiled-in plugin is skipped: the compiled-in registration above
		// owns that namespace for this interpreter. Dotted names go further:
		// they are the author's namespace, used verbatim, so any collision
		// with a library the host already registered (compiled-in or
		// built-in) is refused the same way. The client is left running —
		// the manager may be shared, and Unregister paths may still
		// reference it.
		if compiledInNames[declaredLibraryName(metadata.Name)] {
			manager.addWarning("plugin %s ignored: compiled-in plugin %s takes precedence", metadata.Name, declaredLibraryName(metadata.Name))
			continue
		}
		if checker, ok := registrar.(LibraryChecker); ok && checker.HasLibrary(metadata.Name) {
			manager.addWarning("plugin %s ignored: library name already registered", metadata.Name)
			continue
		}
		registerClientLibrary(registrar, scriptRegistrar, client)
	}
}

// RegisterClientLibrary registers the proxy library for a single already-handshaked
// client. Useful when you have a Client obtained via LoadClientFromIO or
// similar and want to expose it without a full Manager.
func RegisterClientLibrary(registrar Registrar, client *Client) {
	var scriptRegistrar ScriptLibraryRegistrar
	if r, ok := registrar.(ScriptLibraryRegistrar); ok {
		scriptRegistrar = r
	}
	registerClientLibrary(registrar, scriptRegistrar, client)
}

func registerClientLibrary(registrar Registrar, scriptRegistrar ScriptLibraryRegistrar, client *Client) {
	if registrar == nil || client == nil || !client.HandshakeDone() {
		return
	}
	metadata := client.Metadata()
	if needsScriptRegistration(metadata) && scriptRegistrar != nil {
		_ = scriptRegistrar.RegisterScriptLibrary(metadata.Name, buildLibrarySource(metadata))
	} else {
		registrar.RegisterLibrary(buildProxyLibrary(client))
	}
	owned := registerModules(registrar, scriptRegistrar, metadata.Schema.Modules)
	client.mu.Lock()
	client.ownedModules = owned
	client.mu.Unlock()
}

// OwnedModules returns the companion modules this client registered.
func (c *Client) OwnedModules() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ownedModules...)
}

// registerModules registers a plugin's companion script modules (see
// Schema.Modules) beside its library. A module only takes a name that is
// free: one the registrar already has (a built-in, standard or host
// library, or another plugin's module) is left alone, so a plugin cannot
// replace a library by shipping a module of the same name.
// It returns the names it registered. Without a way to check which names
// are taken, no module is registered.
func registerModules(registrar Registrar, scriptRegistrar ScriptLibraryRegistrar, modules []ModuleSchema) []string {
	if scriptRegistrar == nil || len(modules) == 0 {
		return nil
	}
	checker, canCheck := registrar.(LibraryChecker)
	if !canCheck {
		return nil
	}
	var owned []string
	for _, module := range modules {
		if module.Name == "" || module.Source == "" {
			continue
		}
		if checker.HasLibrary(module.Name) {
			continue
		}
		if err := scriptRegistrar.RegisterScriptLibrary(module.Name, module.Source); err == nil {
			owned = append(owned, module.Name)
		}
	}
	return owned
}

func unregisterClientLibrary(unregistrar LibraryUnregistrar, name string, modules []string) {
	if unregistrar == nil || name == "" {
		return
	}
	unregistrar.UnregisterLibrary(name)
	unregistrar.UnregisterScriptLibrary(name)
	// Companion modules are script libraries; only the script registration
	// under their name is removed.
	for _, module := range modules {
		unregistrar.UnregisterScriptLibrary(module)
	}
}

func needsScriptRegistration(metadata Metadata) bool {
	for _, fn := range metadata.Schema.Functions {
		if fn.Source != "" {
			return true
		}
	}
	for _, cls := range metadata.Schema.Classes {
		if cls.Source != "" {
			return true
		}
	}
	return false
}

func buildLibrarySource(metadata Metadata) string {
	var builder strings.Builder
	builder.WriteString("import scriptling.plugin\n\n")
	for _, fn := range metadata.Schema.Functions {
		if fn.Source != "" {
			builder.WriteString(fn.Source)
			if fn.Source[len(fn.Source)-1] != '\n' {
				builder.WriteByte('\n')
			}
			builder.WriteByte('\n')
		} else {
			builder.WriteString("def ")
			builder.WriteString(fn.Name)
			builder.WriteString("(*args, **kwargs):\n")
			builder.WriteString("    return scriptling.plugin.call_function(")
			builder.WriteString(strconv.Quote(metadata.Name))
			builder.WriteString(", ")
			builder.WriteString(strconv.Quote(fn.Name))
			builder.WriteString(", *args, **kwargs)\n\n")
		}
	}
	for _, cls := range metadata.Schema.Classes {
		if cls.Source != "" {
			builder.WriteString(cls.Source)
			if cls.Source[len(cls.Source)-1] != '\n' {
				builder.WriteByte('\n')
			}
			builder.WriteByte('\n')
		} else {
			builder.WriteString("class ")
			builder.WriteString(cls.Name)
			builder.WriteString(":\n")
			builder.WriteString("    def __init__(self, *args, **kwargs):\n")
			builder.WriteString("        self._plugin_remote = scriptling.plugin._new_object(")
			builder.WriteString(strconv.Quote(metadata.Name))
			builder.WriteString(", ")
			builder.WriteString(strconv.Quote(cls.Name))
			builder.WriteString(", *args, **kwargs)\n")
			for _, method := range cls.Methods {
				builder.WriteString("    def ")
				builder.WriteString(method.Name)
				builder.WriteString("(self, *args, **kwargs):\n")
				builder.WriteString("        return scriptling.plugin.call_method(self._plugin_remote, ")
				builder.WriteString(strconv.Quote(method.Name))
				builder.WriteString(", *args, **kwargs)\n")
			}
			for _, property := range cls.Properties {
				builder.WriteString("    @property\n")
				builder.WriteString("    def ")
				builder.WriteString(property.Name)
				builder.WriteString("(self):\n")
				builder.WriteString("        return scriptling.plugin.call_method(self._plugin_remote, ")
				builder.WriteString(strconv.Quote(property.Name))
				builder.WriteString(")\n")
				if property.Settable {
					builder.WriteString("    @")
					builder.WriteString(property.Name)
					builder.WriteString(".setter\n")
					builder.WriteString("    def ")
					builder.WriteString(property.Name)
					builder.WriteString("(self, value):\n")
					builder.WriteString("        return scriptling.plugin.call_method(self._plugin_remote, ")
					builder.WriteString(strconv.Quote(property.Name))
					builder.WriteString(", value)\n")
				}
			}
			builder.WriteString("    def __del__(self):\n")
			builder.WriteString("        scriptling.plugin.release(self._plugin_remote)\n")
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func buildProxyLibrary(client *Client) *object.Library {
	metadata := client.Metadata()
	functions := make(map[string]*object.Builtin)
	constants := make(map[string]object.Object)

	for _, fn := range metadata.Schema.Functions {
		name := fn.Name
		functions[name] = &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				return callPluginFunction(ctx, client, name, kwargs, args...)
			},
			HelpText: fn.Description,
		}
	}

	for _, classSchema := range metadata.Schema.Classes {
		class := buildProxyClass(client, metadata.Name, classSchema)
		constants[classSchema.Name] = class
	}

	for _, constant := range metadata.Schema.Constants {
		obj, err := valueToObject(constant.Value)
		if err != nil {
			obj = object.NewString(err.Error())
		}
		constants[constant.Name] = obj
	}

	return object.NewLibrary(metadata.Name, functions, constants, metadata.Description)
}

func pluginErr(msg string) *object.Error {
	return &object.Error{Message: msg}
}

func pluginErrf(format string, args ...any) *object.Error {
	return &object.Error{Message: fmt.Sprintf(format, args...)}
}

func buildProxyClass(client *Client, library string, schema ClassSchema) *object.Class {
	methods := make(map[string]object.Object)
	className := schema.Name

	methods["__init__"] = &object.Builtin{
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if len(args) == 0 {
				return pluginErr("plugin class initialization requires self")
			}
			self, ok := args[0].(*object.Instance)
			if !ok {
				return pluginErr("plugin class initialization requires instance self")
			}
			if err := initPluginObject(ctx, self, client, library, className, kwargs, args[1:]...); err != nil {
				return pluginErr(err.Error())
			}
			return &object.Null{}
		},
	}

	for _, methodSchema := range schema.Methods {
		methodName := methodSchema.Name
		methods[methodName] = &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) == 0 {
					return pluginErr("plugin method requires self")
				}
				self, ok := args[0].(*object.Instance)
				if !ok {
					return pluginErr("plugin method requires instance self")
				}
				remote, ok := remoteFromInstance(self)
				if !ok {
					return pluginErr("plugin method called on non-plugin instance")
				}
				return callPluginMethod(ctx, remote, methodName, kwargs, args[1:]...)
			},
			HelpText: methodSchema.Description,
		}
	}
	for _, propertySchema := range schema.Properties {
		propertyName := propertySchema.Name
		property := &object.Property{
			Getter: &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if len(args) == 0 {
						return pluginErr("plugin property requires self")
					}
					self, ok := args[0].(*object.Instance)
					if !ok {
						return pluginErr("plugin property requires instance self")
					}
					remote, ok := remoteFromInstance(self)
					if !ok {
						return pluginErr("plugin property called on non-plugin instance")
					}
					return callPluginMethod(ctx, remote, propertyName, object.Kwargs{}, args[1:]...)
				},
				HelpText: propertySchema.Description,
			},
		}
		if propertySchema.Settable {
			property.Setter = &object.Builtin{
				Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
					if len(args) == 0 {
						return pluginErr("plugin property setter requires self")
					}
					self, ok := args[0].(*object.Instance)
					if !ok {
						return pluginErr("plugin property setter requires instance self")
					}
					remote, ok := remoteFromInstance(self)
					if !ok {
						return pluginErr("plugin property setter called on non-plugin instance")
					}
					return callPluginMethod(ctx, remote, propertyName, kwargs, args[1:]...)
				},
				HelpText: propertySchema.Description,
			}
		}
		methods[propertyName] = property
	}

	return &object.Class{Name: className, Methods: methods}
}

// decodeCallResult turns a plugin call result into an object, materialising
// remote references (a cursor handed out by query_iter) as live proxies whose
// class comes from the plugin's declared schema.
func decodeCallResult(client *Client, result Value) (object.Object, error) {
	if result.Type != valueRemote {
		return valueToObject(result)
	}
	if result.Remote == nil {
		return nil, fmt.Errorf("invalid remote reference in plugin result")
	}
	remote := &remoteObject{
		Client:  client,
		Library: result.Remote.Library,
		Class:   result.Remote.Class,
		ID:      result.Remote.ID,
	}
	class := &object.Class{Name: result.Remote.Class, Methods: map[string]object.Object{}}
	for _, classSchema := range client.Metadata().Schema.Classes {
		if classSchema.Name == result.Remote.Class {
			class = buildProxyClass(client, result.Remote.Library, classSchema)
			break
		}
	}
	instance := object.NewInstanceWithFields(class, make(map[string]object.Object))
	instance.SetField(remoteFieldName, &object.ClientWrapper{TypeName: result.Remote.Class, Client: remote})
	installRemoteFinalizer(instance, remote)
	return instance, nil
}

func callPluginFunction(ctx context.Context, client *Client, name string, kwargs object.Kwargs, args ...object.Object) object.Object {
	if !client.HandshakeDone() {
		return callRawFunction(ctx, client, name, kwargs, args...)
	}
	callbacks := newCallbackSet()
	encodedArgs, err := valuesFromObjectsWithCallbacks(args, callbacks)
	if err != nil {
		return pluginErr(err.Error())
	}
	encodedKwargs, err := valuesFromKwargsWithCallbacks(kwargs, callbacks)
	if err != nil {
		return pluginErr(err.Error())
	}
	var result Value
	object.RunBlocking(ctx, func() {
		result, err = client.CallFunctionWithCallbacks(ctx, name, encodedArgs, encodedKwargs, callbacks)
	})
	if err != nil {
		return pluginErr(err.Error())
	}
	obj, err := decodeCallResult(client, result)
	if err != nil {
		return pluginErr(err.Error())
	}
	return obj
}

type batchCallSpec struct {
	Name   string
	Args   []object.Object
	Kwargs object.Kwargs
}

func batchCallPluginFunctions(ctx context.Context, client *Client, calls []batchCallSpec) object.Object {
	if len(calls) == 0 {
		return &object.List{}
	}
	requests := make([]batchRequest, len(calls))
	for i, call := range calls {
		if err := rejectBatchCallbacks(call.Args, call.Kwargs); err != nil {
			return pluginErrf("batch call %d (%s): %v", i, call.Name, err)
		}
		if client.HandshakeDone() {
			encodedArgs, err := valuesFromObjects(call.Args)
			if err != nil {
				return pluginErrf("batch call %d (%s): %v", i, call.Name, err)
			}
			encodedKwargs, err := valuesFromKwargs(call.Kwargs)
			if err != nil {
				return pluginErrf("batch call %d (%s): %v", i, call.Name, err)
			}
			requests[i] = batchRequest{
				Method: "function.call",
				Params: functionCallParams{
					Name:   call.Name,
					Args:   encodedArgs,
					Kwargs: encodedKwargs,
				},
			}
			continue
		}
		params := rawParamsFromObjects(call.Kwargs, call.Args...)
		requests[i] = batchRequest{Method: call.Name, Params: params}
	}

	results, err := client.Batch(ctx, requests)
	if err != nil {
		return pluginErr(err.Error())
	}
	items := make([]object.Object, len(results))
	for i, raw := range results {
		if len(raw) == 0 {
			items[i] = &object.Null{}
			continue
		}
		if client.HandshakeDone() {
			var value Value
			if err := json.Unmarshal(raw, &value); err != nil {
				return pluginErrf("batch call %d (%s): failed to decode result: %v", i, calls[i].Name, err)
			}
			obj, err := valueToObject(value)
			if err != nil {
				return pluginErrf("batch call %d (%s): %v", i, calls[i].Name, err)
			}
			items[i] = obj
			continue
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return pluginErrf("batch call %d (%s): failed to decode result: %v", i, calls[i].Name, err)
		}
		items[i] = conversion.FromGo(decoded)
	}
	return &object.List{Elements: items}
}

// callRawFunction sends a raw JSON-RPC request for a client that did not
// perform the plugin handshake. The function name goes directly on the wire
// as the JSON-RPC method (no function.call wrapper). Params are mapped from
// the Scriptling args/kwargs:
//   - kwargs present → params is a JSON object
//   - single positional arg, no kwargs → params is that value
//   - multiple positional args, no kwargs → params is a JSON array
//   - nothing → params omitted
func callRawFunction(ctx context.Context, client *Client, name string, kwargs object.Kwargs, args ...object.Object) object.Object {
	params := rawParamsFromObjects(kwargs, args...)
	var raw json.RawMessage
	var callErr error
	object.RunBlocking(ctx, func() { callErr = client.Call(ctx, name, params, &raw) })
	if callErr != nil {
		return pluginErr(callErr.Error())
	}
	if len(raw) == 0 {
		return &object.Null{}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return pluginErrf("failed to decode result: %v", err)
	}
	return conversion.FromGo(decoded)
}

func rawParamsFromObjects(kwargs object.Kwargs, args ...object.Object) any {
	switch {
	case kwargs.Len() > 0:
		m := make(map[string]any, kwargs.Len())
		for k, v := range kwargs.All() {
			m[k] = conversion.ToGo(v)
		}
		return m
	case len(args) == 1:
		return conversion.ToGo(args[0])
	case len(args) > 1:
		arr := make([]any, len(args))
		for i, a := range args {
			arr[i] = conversion.ToGo(a)
		}
		return arr
	default:
		return nil
	}
}

func rejectBatchCallbacks(args []object.Object, kwargs object.Kwargs) error {
	for _, arg := range args {
		if containsCallable(arg) {
			return fmt.Errorf("batch_call does not support callback arguments")
		}
	}
	for _, arg := range kwargs.All() {
		if containsCallable(arg) {
			return fmt.Errorf("batch_call does not support callback arguments")
		}
	}
	return nil
}

func containsCallable(obj object.Object) bool {
	switch v := obj.(type) {
	case *object.Function, *object.LambdaFunction, *object.Builtin:
		return true
	case *object.List:
		for _, item := range v.Elements {
			if containsCallable(item) {
				return true
			}
		}
	case *object.Tuple:
		for _, item := range v.Elements {
			if containsCallable(item) {
				return true
			}
		}
	case *object.Dict:
		for _, pair := range v.All() {
			if containsCallable(pair.Value) {
				return true
			}
		}
	}
	return false
}

func newPluginObject(ctx context.Context, client *Client, library, className string, kwargs object.Kwargs, args ...object.Object) object.Object {
	instance := object.NewInstanceWithFields(&object.Class{Name: className, Methods: map[string]object.Object{}}, make(map[string]object.Object))
	if err := initPluginObject(ctx, instance, client, library, className, kwargs, args...); err != nil {
		return pluginErr(err.Error())
	}
	return instance
}

func initPluginObject(ctx context.Context, instance *object.Instance, client *Client, library, className string, kwargs object.Kwargs, args ...object.Object) error {
	callbacks := newCallbackSet()
	encodedArgs, err := valuesFromObjectsWithCallbacks(args, callbacks)
	if err != nil {
		return err
	}
	encodedKwargs, err := valuesFromKwargsWithCallbacks(kwargs, callbacks)
	if err != nil {
		return err
	}
	var ref *RemoteRef
	object.RunBlocking(ctx, func() {
		ref, err = client.NewObjectWithCallbacks(ctx, className, encodedArgs, encodedKwargs, callbacks)
	})
	if err != nil {
		return err
	}
	remote := &remoteObject{
		Client:  client,
		Library: library,
		Class:   className,
		ID:      ref.ID,
	}
	instance.SetField(remoteFieldName, &object.ClientWrapper{TypeName: className, Client: remote})
	installRemoteFinalizer(instance, remote)
	return nil
}

func callPluginMethod(ctx context.Context, remote *remoteObject, name string, kwargs object.Kwargs, args ...object.Object) object.Object {
	if atomic.LoadInt32(&remote.released) != 0 {
		return pluginErr("plugin object has been released")
	}
	callbacks := newCallbackSet()
	encodedArgs, err := valuesFromObjectsWithCallbacks(args, callbacks)
	if err != nil {
		return pluginErr(err.Error())
	}
	encodedKwargs, err := valuesFromKwargsWithCallbacks(kwargs, callbacks)
	if err != nil {
		return pluginErr(err.Error())
	}
	var result Value
	object.RunBlocking(ctx, func() {
		result, err = remote.Client.CallMethodWithCallbacks(ctx, remote.ID, name, encodedArgs, encodedKwargs, callbacks)
	})
	if err != nil {
		return pluginErr(err.Error())
	}
	obj, err := decodeCallResult(remote.Client, result)
	if err != nil {
		return pluginErr(err.Error())
	}
	return obj
}

func Release(obj object.Object) error {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultReleaseTimeout)
	defer cancel()
	return ReleaseWithContext(ctx, obj)
}

// ReleaseWithContext explicitly releases a remote plugin object using ctx.
func ReleaseWithContext(ctx context.Context, obj object.Object) error {
	instance, ok := obj.(*object.Instance)
	if !ok {
		return fmt.Errorf("expected plugin instance")
	}
	remote, ok := remoteFromInstance(instance)
	if !ok {
		return fmt.Errorf("expected plugin instance")
	}
	return releaseRemote(ctx, remote, instance)
}

func releaseRemote(ctx context.Context, remote *remoteObject, instance *object.Instance) error {
	// Claim the release under the mutex together with publishing its done
	// channel: concurrent releasers (GC finalizer, explicit release) then
	// wait for the winner's outcome instead of returning success while the
	// destroy may still fail.
	done := make(chan struct{})
	remote.releaseMu.Lock()
	if !atomic.CompareAndSwapInt32(&remote.released, 0, 1) {
		inFlight := remote.releaseDone
		remote.releaseMu.Unlock()
		if inFlight == nil {
			return nil // a previous attempt failed and was un-claimed; nothing running
		}
		select {
		case <-inFlight:
		case <-ctx.Done():
			return ctx.Err()
		}
		remote.releaseMu.Lock()
		err := remote.releaseErr
		remote.releaseMu.Unlock()
		return err
	}
	remote.releaseDone = done
	remote.releaseMu.Unlock()

	var dErr error
	object.RunBlocking(ctx, func() { dErr = remote.Client.DestroyObject(ctx, remote.ID) })

	remote.releaseMu.Lock()
	remote.releaseErr = dErr
	remote.releaseMu.Unlock()
	close(done)

	if dErr != nil {
		// A failed destroy stays retryable: un-claim so a later explicit
		// release or the finalizer tries again rather than leaking the
		// remote object on one transient RPC failure. Destroy is
		// idempotent, so a retry after a lost reply is safe too.
		atomic.StoreInt32(&remote.released, 0)
		return dErr
	}
	if instance != nil {
		_ = object.ClearGCReleaseHook(instance)
		instance.DeleteField(remoteFieldName)
	}
	return nil
}

func installRemoteFinalizer(instance *object.Instance, remote *remoteObject) {
	_ = object.SetGCReleaseHook(instance, func() {
		ctx, cancel := context.WithTimeout(context.Background(), DefaultReleaseTimeout)
		defer cancel()
		_ = releaseRemote(ctx, remote, nil)
	})
}
