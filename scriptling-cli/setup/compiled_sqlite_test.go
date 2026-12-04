//go:build plugin_sqlite

package setup

import (
	"path/filepath"
	"strings"
	"testing"

	scriptlingplugin "github.com/paularlott/scriptling/plugin"
)

// With the SQLite plugin compiled in, sqlite3 is registered beside
// scriptling.sqlite and opens databases under the CLI's allowed paths.
func TestCompiledInSqlite3(t *testing.T) {
	dir := t.TempDir()
	allowed := []string{filepath.Join(dir, "allowed")}
	p := cliInterp(nil)
	scriptlingplugin.RegisterLibrariesConfigured(p, nil, scriptlingplugin.PolicyFromSecurity(nil, allowed), true)
	got, err := p.Eval(`
import sqlite3
con = sqlite3.connect(":memory:")
con.execute("create table t (x)")
con.execute("insert into t values (?)", (42,))
v = con.execute("select x from t").fetchone()[0]
con.close()
v`)
	if err != nil {
		t.Fatalf("sqlite3 with the compiled-in plugin: %v", err)
	}
	if got.Inspect() != "42" {
		t.Fatalf("got %s", got.Inspect())
	}
	outside := filepath.Join(dir, "outside.db")
	if _, err := p.Eval(`import sqlite3
sqlite3.connect("` + outside + `")`); err == nil || !strings.Contains(err.Error(), "is not in the allowed paths") {
		t.Fatalf("sqlite3 outside the allowed paths: %v", err)
	}
}
