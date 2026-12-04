package sqlite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/plugin"
	"github.com/paularlott/scriptling/plugins/internal/plugintest"
	"github.com/paularlott/scriptling/stdlib"
)

// sandboxDirs returns an allowed directory and a separate outside directory,
// and makes outside the working directory so relative names land there.
func sandboxDirs(t *testing.T) (allowed, outside string, policy *plugin.Policy) {
	t.Helper()
	allowed = t.TempDir()
	outside = t.TempDir()
	t.Chdir(outside)
	return allowed, outside, &plugin.Policy{AllowedPaths: []string{allowed}}
}

// assertNoFiles fails if anything was created in dir.
func assertNoFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("file created outside the allowed paths: %s", e.Name())
	}
}

// escapeStatements are statements that would reach a file outside the
// allowed paths through the database connection itself.
func escapeStatements(outside string) map[string]string {
	return map[string]string{
		"attach":          "ATTACH DATABASE '" + outside + "/evil.db' AS e",
		"attach relative": "ATTACH 'evil-rel.db' AS e",
		"attach uri":      "ATTACH 'file:" + outside + "/uri.db' AS u",
		"attach dup mode": "ATTACH 'file:" + outside + "/dup.db?mode=memory&mode=rwc' AS u",
		"attach memory-x": "ATTACH 'file::memory:x' AS u",
		"attach computed": "ATTACH '" + outside + "/ex' || 'pr.db' AS u",
		"vacuum into":     "VACUUM INTO '" + outside + "/vac.db'",
		"vacuum into uri": "VACUUM INTO 'file:" + outside + "/vacuri.db'",
	}
}

// TestAttachAndVacuumIntoConfined: ATTACH and VACUUM INTO are refused
// outside the allowed paths, through scriptling.sqlite and sqlite3 alike.
func TestAttachAndVacuumIntoConfined(t *testing.T) {
	for name, stmt := range escapeStatements("OUTSIDE") {
		t.Run(name, func(t *testing.T) {
			allowed, outside, policy := sandboxDirs(t)
			stmt = strings.ReplaceAll(stmt, "OUTSIDE", outside)
			for _, script := range []string{`
import scriptling.sqlite as sqlite
conn = sqlite.connect("` + filepath.Join(allowed, "native.db") + `")
conn.execute("create table t (v)")
conn.execute("` + stmt + `")
`, `
import sqlite3
con = sqlite3.connect("` + filepath.Join(allowed, "dbapi.db") + `")
con.execute("create table t (v)")
con.execute("` + stmt + `")
`} {
				_, err := evalSqlite3(t, policy, script)
				if err == nil || !strings.Contains(err.Error(), "not authorized") && !strings.Contains(err.Error(), "authorization denied") {
					t.Errorf("expected authorization refusal, got %v\n%s", err, script)
				}
			}
			assertNoFiles(t, outside)
		})
	}
}

// TestAttachAndVacuumIntoWithinPolicy: what the policy allows still works:
// in-memory attachments, and files inside the allowed paths.
func TestAttachAndVacuumIntoWithinPolicy(t *testing.T) {
	allowed, outside, policy := sandboxDirs(t)
	db := filepath.Join(allowed, "app.db")
	got, err := evalSqlite3(t, policy, `
import scriptling.sqlite as sqlite
import sqlite3
conn = sqlite.connect("`+db+`")
conn.execute("create table t (v)")
conn.execute("insert into t values ('x')")
conn.execute("ATTACH ':memory:' AS m")
conn.execute("ATTACH 'file:scratch?mode=memory' AS m2")
conn.execute("ATTACH '`+allowed+`/other.db' AS o")
conn.execute("create table o.t (v)")
conn.execute("VACUUM INTO '`+allowed+`/copy.db'")
conn.close()
con = sqlite3.connect("`+allowed+`/copy.db")
con.execute("ATTACH 'file:`+allowed+`/other.db' AS o")
v = con.execute("select v from t").fetchone()[0]
con.close()
v
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got.Inspect() != "x" {
		t.Fatalf("got %s", got.Inspect())
	}
	assertNoFiles(t, outside)
}

// TestAttachUnrestrictedPolicy: without a path restriction ATTACH is not
// limited, computed names included.
func TestAttachUnrestrictedPolicy(t *testing.T) {
	dir := t.TempDir()
	_, err := evalSqlite3(t, nil, `
import scriptling.sqlite as sqlite
conn = sqlite.connect()
conn.execute("ATTACH '`+dir+`/a' || '.db' AS a")
conn.execute("create table a.t (v)")
conn.close()
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
}

// TestMemoryURITricksConfined: a file: URI is in memory only when SQLite is
// sure to keep it there. A repeated mode (SQLite honours the last) and a
// path that merely starts with ":memory:" are files the policy judges.
func TestMemoryURITricksConfined(t *testing.T) {
	for _, uri := range []string{
		"file:dup.db?mode=memory&mode=rwc",
		"file:OUTSIDE/dup.db?mode=memory&mode=rwc",
		"file::memory:x",
		"file::memory:x?cache=shared",
	} {
		t.Run(uri, func(t *testing.T) {
			_, outside, policy := sandboxDirs(t)
			uri = strings.ReplaceAll(uri, "OUTSIDE", outside)
			for _, script := range []string{`
import scriptling.sqlite as sqlite
conn = sqlite.connect("` + uri + `")
conn.execute("create table t (v)")
`, `
import sqlite3
con = sqlite3.connect("` + uri + `", uri=True)
con.execute("create table t (v)")
`} {
				if _, err := evalSqlite3(t, policy, script); err == nil {
					t.Errorf("connect(%q) should be refused", uri)
				}
			}
			assertNoFiles(t, outside)
		})
	}
}

// TestExternalSandboxConfined runs the escapes against the external plugin
// process, whose connections get the same authorizer.
func TestExternalSandboxConfined(t *testing.T) {
	bin := plugintest.BuildPlugin(t, "./cmd")
	allowed, outside, policy := sandboxDirs(t)
	db := filepath.Join(allowed, "app.db")
	for name, stmt := range escapeStatements(outside) {
		for _, script := range []string{`
import scriptling.sqlite as sqlite
conn = sqlite.connect("` + db + `")
conn.execute("` + stmt + `")
`, `
import sqlite3
con = sqlite3.connect("` + db + `")
con.execute("` + stmt + `")
`} {
			if _, err := plugintest.External(t, bin, policy, script); err == nil {
				t.Errorf("%s: expected refusal", name)
			}
		}
	}
	for _, uri := range []string{"file:dup.db?mode=memory&mode=rwc", "file::memory:x"} {
		if _, err := plugintest.External(t, bin, policy, `
import scriptling.sqlite as sqlite
conn = sqlite.connect("`+uri+`")
conn.execute("create table t (v)")
`); err == nil {
			t.Errorf("external connect(%q) should be refused", uri)
		}
	}
	assertNoFiles(t, outside)
}

// TestQueryResultChargedToMemoryLimit: a materialised result is charged to
// the interpreter's memory limit while it is read, for Connection.query and
// sqlite3's execute alike, and fails with a MemoryError naming it.
func TestQueryResultChargedToMemoryLimit(t *testing.T) {
	const bigQuery = "with recursive n(i) as (select 1 union all select i + 1 from n where i < 2000000) select i, printf('%0200d', i) as pad from n"
	for name, script := range map[string]string{
		"scriptling.sqlite query": `
import scriptling.sqlite as sqlite
conn = sqlite.connect()
try:
    conn.query("` + bigQuery + `")
    r = "no error"
except MemoryError as e:
    r = "MemoryError: " + str(e)
r
`,
		"scriptling.sqlite transaction query": `
import scriptling.sqlite as sqlite
conn = sqlite.connect()
tx = conn.begin()
try:
    tx.query("` + bigQuery + `")
    r = "no error"
except MemoryError as e:
    r = "MemoryError: " + str(e)
tx.rollback()
r
`,
		"sqlite3 execute": `
import sqlite3
con = sqlite3.connect(":memory:")
try:
    con.execute("` + bigQuery + `")
    r = "no error"
except MemoryError as e:
    r = "MemoryError: " + str(e)
r
`,
	} {
		t.Run(name, func(t *testing.T) {
			p := scriptling.New()
			stdlib.RegisterAll(p)
			RegisterInProcess(p, nil)
			p.SetMemoryLimit(32 << 20)
			got, err := p.Eval(script)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			if s, _ := got.(*object.String); s == nil || !strings.HasPrefix(s.StringValue(), "MemoryError: ") || !strings.Contains(s.StringValue(), "query result") {
				t.Fatalf("expected a MemoryError for the query result, got %s", got.Inspect())
			}
		})
	}
}
