<div align="center">
<img src="docs/images/mascot_small.png" alt="Scriptling" />

![GitHub License](https://img.shields.io/github/license/paularlott/scriptling)

</div>

# Scriptling - Python-like Scripting Language for Go

A minimal, sandboxed interpreter for LLM agents to execute code and interact with REST APIs. Python-inspired syntax designed for embedding in Go applications.

## Features

- **Python-like syntax** with indentation-based blocks
- **Core types**: integers, floats, strings, booleans, lists, dictionaries
- **Control flow**: if/elif/else, while, for loops, break, continue
- **Object-oriented**: Classes with single inheritance, methods, and constructors
- **Advanced features**: functions, lambda, list comprehensions, error handling
- **Libraries**: including json, regex, math, time, requests, subprocess (load on demand)
- **Databases**: SQLite, MySQL/MariaDB, PostgreSQL, Valkey/Redis and BadgerDB plugins with a shared API and a script-side ORM (query builders, model gateways)
- **Plugins**: extend with Go, C, PHP or any language speaking JSON-RPC, loaded from disk or http(s)
- **Go integration**: Register functions, exchange variables
- **Fast**: Lightweight interpreter, only loads what you need
- **Sandboxed**: No filesystem or network access unless enabled via libraries
- **MCP support**: Model Context Protocol for LLM integration
- **CLI tool**: Run scripts, start HTTP server with MCP support
- **Script metadata**: Scripts declare their requirements — scriptling version, libraries, plugins — in a PEP 723-style `# /// script` block, checked before they run
- **Extensible**: Create custom functions, libraries, and classes in Go or Scriptling
- **Linter**: Built-in linter for syntax checks
- **OpenAPI support**: Generate Scriptling client libraries from OpenAPI specs with o2s tool

## Differences from Python

While Scriptling is inspired by Python, it has some key differences:

- **Single Inheritance Only**: Classes support single inheritance (e.g., `class Dog(Animal):`), but not multiple inheritance. The one exception is a `str`, `int` or `float` mixin on an enum, as in `class Color(str, Enum):`.
- **No `async`/`await`**. Generators (`yield`, `yield from`, generator expressions) are supported.
- **Simplified Scope**: `nonlocal` and `global` keywords work slightly differently.
- **Eager `lazy import`**: PEP 810 `lazy import x` / `lazy from x import y` is accepted, but the hint is ignored and the module is imported immediately.
- **Go Integration**: Designed primarily for embedding in Go, with direct type mapping.
- **Sandboxed**: No direct access to filesystem or network unless explicitly enabled via libraries.

## Installation

### CLI

```bash
brew install paularlott/tap/scriptling
```

The sqlite, sql, valkey and badgerdb database plugins are compiled in.

Prefer a leaner binary without them? `scriptling-slim` installs the same
CLI with no database drivers — load them at runtime with the
`scriptling-plugins` formula instead:

```bash
brew install paularlott/tap/scriptling-slim
brew install paularlott/tap/scriptling-plugins
export SCRIPTLING_PLUGIN_DIR="$(brew --prefix)/opt/scriptling-plugins/libexec/plugins"
# or pass per run: scriptling --plugin-dir "$(brew --prefix)/opt/scriptling-plugins/libexec/plugins" script.py
```

Need 1Password service accounts in `scriptling.secret`? Two more builds add
them, with and without the database drivers (each adds about 14 MB):

```bash
brew install paularlott/tap/scriptling-onepassword
# or, without the database drivers:
brew install paularlott/tap/scriptling-slim-onepassword
```

| Formula / release zip | Database drivers | 1Password service accounts |
| --- | --- | --- |
| `scriptling` | compiled in | — |
| `scriptling-slim` | load with `scriptling-plugins` | — |
| `scriptling-onepassword` | compiled in | yes |
| `scriptling-slim-onepassword` | load with `scriptling-plugins` | yes |

All four install the same `scriptling` command, so install only one.
1Password Connect works in every build.

Release zips and plugin binaries are on the
[releases page](https://github.com/paularlott/scriptling/releases) — every
zip (all four variants alike) contains the binary named plainly `scriptling`,
and the plugins zip for your platform
(`plugins-linux-arm64.zip` and friends) contains all four binaries named
plainly (`sqlite`, `sql`, `valkey`, `badgerdb`). Unzip it and point
`--plugin-dir` at the folder, or set `SCRIPTLING_PLUGIN_DIR`.

### Go Library

```bash
go get github.com/paularlott/scriptling
```

## Quick Start

```go
package main

import (
    "fmt"
    "github.com/paularlott/scriptling"
    "github.com/paularlott/scriptling/stdlib"
)

func main() {
    // Create interpreter
    p := scriptling.New()

    // Register all standard libraries
    stdlib.RegisterAll(p)

    // Execute Scriptling code
    result, err := p.Eval(`
# Variables and types
x = 42
name = "Alice"
numbers = [1, 2, 3]

# Functions
def greet(n):
    return "Hello " + n

# Output
print(greet(name))
print("Sum:", x + len(numbers))
`)
    if err != nil {
        fmt.Println("Error:", err)
    }
}
```

## CLI Tool

Scriptling includes a command-line interface for running scripts directly:

```bash
# Install Task (build tool)
brew install go-task/tap/go-task

# Build CLI for current platform
task build

# Run scripts
./bin/scriptling script.py
echo 'print("Hello")' | ./bin/scriptling
./bin/scriptling --interactive

# Build for all platforms
task build-all
```

### HTTP, MCP, and JSON-RPC Server

The CLI can also run as an HTTP server with MCP (Model Context Protocol) and JSON-RPC support:

```bash
# Start HTTP server on port 8000
./bin/scriptling --server :8000 script.py

# With MCP tools for LLM integration
./bin/scriptling --server :8000 --mcp-tools ./tools script.py

# With JSON-RPC over HTTP at /json-rpc
./bin/scriptling --server :8000 --json-rpc script.py

# MCP and JSON-RPC can run side by side
./bin/scriptling --server :8000 --mcp-tools ./tools --json-rpc script.py

# With TLS and authentication
./bin/scriptling --server :8443 --tls-generate --bearer-token secret script.py
```

See [scriptling-cli/README.md](scriptling-cli/README.md) for details.

## Go API

### Basic Usage

```go
import (
    "github.com/paularlott/scriptling"
    "github.com/paularlott/scriptling/libloader"
    "github.com/paularlott/scriptling/stdlib"
)

p := scriptling.New()

// Register libraries as needed
stdlib.RegisterAll(p)  // Register all standard libraries
// Or register individual libraries:
// p.RegisterLibrary(stdlib.JSONLibraryName, stdlib.JSONLibrary)
// p.RegisterLibrary(stdlib.MathLibraryName, stdlib.MathLibrary)

// Execute code
result, err := p.Eval("x = 5 + 3")

// Exchange variables
p.SetVar("name", "Alice")
value, objErr := p.GetVarAsString("name")

// Register Go functions
p.RegisterFunc("custom", func(ctx context.Context, kwargs map[string]object.Object, args ...object.Object) object.Object {
    return object.NewString("result")
})

// Register Scriptling functions
p.RegisterScriptFunc("my_func", `
def my_func(x):
    return x * 2
my_func
`)

// Register Scriptling libraries
p.RegisterScriptLibrary("mylib", `
def add(a, b):
    return a + b
PI = 3.14159
`)

// Set up library loader for dynamic loading from filesystem
// Supports Python-style folder structure: libs/knot/groups.py → import knot.groups
loader := libloader.NewFilesystem("/app/libs")
p.SetLibraryLoader(loader)
```

### Libraries

```go
import (
    "github.com/paularlott/scriptling"
    "github.com/paularlott/scriptling/stdlib"
    "github.com/paularlott/scriptling/extlibs/filesystem"
    "github.com/paularlott/scriptling/extlibs/requests"
)

// Create interpreter
p := scriptling.New()

// Register all standard libraries
stdlib.RegisterAll(p)

// Or register individual standard libraries
p.RegisterLibrary(stdlib.JSONLibrary)
p.RegisterLibrary(stdlib.MathLibrary)

// Register extension libraries: each lives in its own package under
// extlibs/, so a program links only the libraries it registers
requests.Register(p)

// Register os and pathlib with security restrictions
filesystem.RegisterOS(p, []string{"/tmp", "/home/user/data"})
filesystem.RegisterPathlib(p, []string{"/tmp", "/home/user/data"})

// Import libraries programmatically (no need for import statements in scripts)
p.Import("json")

// Use in scripts
p.Eval(`
import requests
import os

response = requests.get("https://api.example.com/data")
data = json.parse(response["body"])  # json already imported via p.Import()
files = os.listdir("/tmp")
`)
```

## Examples

See `examples/` directory:

- **scripts/** - Script examples and Go integration
- **openai/scriptlingcoder/** - AI coding assistant with custom tools (inspired by [nanocode](https://github.com/1rgs/nanocode))
- **mcp-tools/** - MCP tools for use with CLI MCP server

Run examples:

```bash
cd examples/scripts
go run main.go test_basics.py

# AI coding assistant (⚠️ executes AI-generated code)
cd examples/openai/scriptlingcoder
../../../bin/scriptling scriptlingcoder.py
```

## Tools

- **[o2s](tools/o2s/README.md)** - OpenAPI to Scriptling converter. Generate HTTP client libraries from OpenAPI v3 specs

## Documentation

Full documentation is available at **[scriptling.dev](https://scriptling.dev)**

- **[Quick Start](https://scriptling.dev/docs/quick-start/)** - Get up and running quickly
- **[Language Guide](https://scriptling.dev/docs/language/)** - Complete syntax reference
- **[Go Integration](https://scriptling.dev/docs/go-integration/)** - Embedding Scriptling in Go applications
- **[Libraries](https://scriptling.dev/docs/libraries/)** - Standard and extended library reference
- **[CLI Reference](https://scriptling.dev/docs/cli/)** - Command-line tool documentation

## Testing

```bash
# Run all tests
go test ./...

# Run benchmarks
go test -bench=. -run=Benchmark
```

## License

MIT

## Contributing

Contributions are welcome! See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.
