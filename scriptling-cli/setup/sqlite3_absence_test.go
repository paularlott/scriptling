//go:build !plugin_sqlite

package setup

import (
	"strings"
	"testing"

	scriptlingplugin "github.com/paularlott/scriptling/plugin"
)

// Without the SQLite plugin there is no sqlite3 module: it is not a
// built-in and is not part of the CLI's own libraries.
func TestSqlite3AbsentWithoutPlugin(t *testing.T) {
	p := cliInterp(nil)
	scriptlingplugin.RegisterLibrariesConfigured(p, nil, nil, true)
	if _, err := p.Eval("import sqlite3"); err == nil || !strings.Contains(err.Error(), "sqlite3") {
		t.Fatalf("import sqlite3 without the plugin: %v", err)
	}
}
