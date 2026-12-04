package plugin

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/object"
)

const companionSource = "def who():\n    return \"companion\"\n"

// A plugin's companion modules travel in its schema and are registered as
// top-level script modules beside the plugin library, over the wire.
func TestExternalCompanionModuleRegistered(t *testing.T) {
	server := NewServer("plugin.gizmo", "1.0.0", "companion test")
	fb := object.NewFunctionBuilder()
	fb.Function(func() string { return "gizmo" })
	server.RegisterFunc("name", fb)
	server.RegisterScriptModule("gizmo_compat", companionSource)
	server.RegisterScriptModule("gizmo_compat", companionSource) // replaces, no duplicate
	if got := server.schema().Modules; len(got) != 1 || got[0].Name != "gizmo_compat" {
		t.Fatalf("schema modules = %+v", got)
	}
	client := policyPipeServer(t, server, nil)
	defer client.Close()

	p := scriptling.New()
	RegisterClientLibrary(p, client)
	got, err := p.Eval("import gizmo_compat\ngizmo_compat.who()")
	if err != nil {
		t.Fatalf("import companion module: %v", err)
	}
	if got.Inspect() != "companion" {
		t.Fatalf("companion module result: %s", got.Inspect())
	}
}

// A companion module never replaces a library the interpreter already has.
func TestCompanionModuleDoesNotShadow(t *testing.T) {
	server := NewServer("plugin.gizmo2", "1.0.0", "companion test")
	server.RegisterScriptModule("taken", companionSource)
	fb := object.NewFunctionBuilder()
	fb.Function(func() string { return "x" })
	server.RegisterFunc("name", fb)
	client := policyPipeServer(t, server, nil)
	defer client.Close()

	p := scriptling.New()
	if err := p.RegisterScriptLibrary("taken", "def who():\n    return \"host\"\n"); err != nil {
		t.Fatal(err)
	}
	RegisterClientLibrary(p, client)
	got, err := p.Eval("import taken\ntaken.who()")
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got.Inspect() != "host" {
		t.Fatalf("companion module replaced the host's library: %s", got.Inspect())
	}
}

// Unloading a plugin removes only the companion modules it registered: a name
// it was refused because the host had it already stays the host's.
func TestCompanionModuleUnloadKeepsHostLibrary(t *testing.T) {
	server := NewServer("plugin.gizmo3", "1.0.0", "companion test")
	server.RegisterScriptModule("taken3", companionSource)
	server.RegisterScriptModule("mine3", companionSource)
	fb := object.NewFunctionBuilder()
	fb.Function(func() string { return "x" })
	server.RegisterFunc("name", fb)
	client := policyPipeServer(t, server, nil)
	defer client.Close()

	p := scriptling.New()
	if err := p.RegisterScriptLibrary("taken3", "def who():\n    return \"host\"\n"); err != nil {
		t.Fatal(err)
	}
	RegisterClientLibrary(p, client)
	if got := client.OwnedModules(); len(got) != 1 || got[0] != "mine3" {
		t.Fatalf("owned modules = %v, want [mine3]", got)
	}
	unregisterClientLibrary(p, "plugin.gizmo3", client.OwnedModules())
	got, err := p.Eval("import taken3\ntaken3.who()")
	if err != nil || got.Inspect() != "host" {
		t.Fatalf("host library after unload: %v %v", got, err)
	}
	if _, err := p.Eval("import mine3"); err == nil {
		t.Fatal("the plugin's own companion module should be gone after unload")
	}
}

func TestCompiledInCompanionModules(t *testing.T) {
	restore := snapshotCompiledIn()
	defer restore()

	RegisterCompiledIn("gadget3", "test gadget", func(policy *Policy) (*object.Library, string) {
		builder := object.NewLibraryBuilder("gadget3._native", "test gadget")
		builder.Function("ping", func() string { return "pong" })
		return builder.Build(), "def ping():\n    return \"script\"\n"
	}, ModuleSchema{Name: "gadget3_compat", Source: companionSource})

	p := scriptling.New()
	RegisterLibraries(p, nil)
	got, err := p.Eval("import gadget3_compat\ngadget3_compat.who()")
	if err != nil {
		t.Fatalf("import compiled-in companion module: %v", err)
	}
	if got.Inspect() != "companion" {
		t.Fatalf("got %s", got.Inspect())
	}

	// Without the compiled-in plugin there is no companion module.
	restore() // idempotent: the deferred call restores the same registry
	q := scriptling.New()
	RegisterLibraries(q, nil)
	if _, err := q.Eval("import gadget3_compat"); err == nil || !strings.Contains(err.Error(), "gadget3_compat") {
		t.Fatalf("companion module without its plugin: %v", err)
	}
}
