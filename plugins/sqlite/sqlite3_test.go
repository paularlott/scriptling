package sqlite

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/plugin"
	"github.com/paularlott/scriptling/plugins/internal/plugintest"
	"github.com/paularlott/scriptling/stdlib"
)

// evalSqlite3 runs script against the compiled-in form of the plugin with
// the standard library registered (the sqlite3 module uses str, bytes, ...).
func evalSqlite3(t *testing.T, policy *plugin.Policy, script string) (object.Object, error) {
	t.Helper()
	p := scriptling.New()
	stdlib.RegisterAll(p)
	RegisterInProcess(p, policy)
	return p.Eval(script)
}

func mustSqlite3(t *testing.T, script, want string) {
	t.Helper()
	got, err := evalSqlite3(t, nil, script)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got.Inspect() != want {
		t.Fatalf("got %s\nwant %s", got.Inspect(), want)
	}
}

// sqlite3Script exercises the DB-API surface; it is run in both plugin
// modes and must give the same answer.
const sqlite3Script = `
import sqlite3
out = []
con = sqlite3.connect(":memory:")
cur = con.cursor()
cur.execute("create table t (id integer primary key, name text unique, score real, data blob)")
out.append([cur.description, cur.rowcount, cur.lastrowid])
cur.execute("insert into t (name, score, data) values (?, ?, ?)", ("ada", 1.5, b"\x00\xff"))
out.append([cur.lastrowid, cur.rowcount, con.in_transaction])
cur.executemany("insert into t (name, score) values (:n, :s)", [{"n": "bob", "s": 2}, {"n": "cy", "s": 3}])
out.append(cur.rowcount)
con.commit()
out.append([con.in_transaction, con.total_changes])
out.append([row for row in con.execute("select id, name, score, data from t order by id")])
cur.execute("select name, id, name from t where name = :name", {"name": "bob"})
out.append([d[0] for d in cur.description])
out.append([cur.fetchone(), cur.fetchone()])
con.row_factory = sqlite3.Row
r = con.execute("select id, name as Name from t where id = 1").fetchone()
out.append([r["name"], r["NAME"], r[0], r[-1], r.keys(), len(r), tuple(r)])
con.row_factory = lambda c, row: {c.description[i][0]: row[i] for i in range(len(row))}
out.append(con.execute("select 1 as a, 2 as b").fetchone())
con.row_factory = None
c2 = con.execute("select id from t order by id")
out.append([c2.fetchmany(2), c2.fetchmany(), c2.fetchall()])
c2.arraysize = 2
c2.execute("select id from t order by id")
out.append(c2.fetchmany())
con.close()
out
`

const sqlite3Want = `[[None, -1, None], [1, 1, True], 2, [False, 3], [(1, 'ada', 1.5, b'\x00\xff'), (2, 'bob', 2.0, None), (3, 'cy', 3.0, None)], ['name', 'id', 'name'], [('bob', 2, 'bob'), None], ['ada', 'ada', 1, 'ada', ['id', 'Name'], 2, (1, 'ada')], {'a': 1, 'b': 2}, [[(1,), (2,)], [(3,)], []], [(1,), (2,)]]`

func TestSqlite3InProcess(t *testing.T) {
	mustSqlite3(t, sqlite3Script, sqlite3Want)
}

func TestSqlite3Exceptions(t *testing.T) {
	mustSqlite3(t, `
import sqlite3
out = []
con = sqlite3.connect(":memory:")
con.execute("create table t (id integer primary key, name text unique not null)")
con.execute("insert into t (name) values ('ada')")
try:
    con.execute("insert into t (name) values ('ada')")
except sqlite3.IntegrityError as e:
    out.append(["IntegrityError", str(e), e.sqlite_errorcode, e.sqlite_errorname])
try:
    con.execute("insert into t (name) values (null)")
except sqlite3.DatabaseError as e:
    out.append(type(e).__name__)
try:
    con.execute("select * from nope")
except sqlite3.OperationalError as e:
    out.append(["OperationalError", str(e)])
try:
    con.execute("selec 1")
except sqlite3.Error as e:
    out.append(type(e).__name__)
try:
    con.execute("select ?", (1, 2))
except sqlite3.ProgrammingError as e:
    out.append(str(e))
try:
    con.execute("select :a", {"b": 1})
except sqlite3.ProgrammingError as e:
    out.append(str(e))
try:
    con.execute("select 1; select 2")
except sqlite3.ProgrammingError as e:
    out.append(str(e))
try:
    con.executemany("select ?", [(1,)])
except sqlite3.ProgrammingError as e:
    out.append(str(e))
try:
    sqlite3.connect(":memory:", isolation_level="SOMETIMES")
except ValueError as e:
    out.append("ValueError")
out.append([issubclass(sqlite3.IntegrityError, sqlite3.DatabaseError), issubclass(sqlite3.DatabaseError, sqlite3.Error),
            issubclass(sqlite3.InterfaceError, sqlite3.Error), issubclass(sqlite3.Error, Exception),
            issubclass(sqlite3.Warning, Exception), issubclass(sqlite3.Warning, sqlite3.Error)])
cur = con.cursor()
cur.close()
try:
    cur.execute("select 1")
except sqlite3.ProgrammingError as e:
    out.append(str(e))
con.close()
con.close()
try:
    con.execute("select 1")
except sqlite3.ProgrammingError as e:
    out.append(str(e))
out
`, `[['IntegrityError', 'UNIQUE constraint failed: t.name', 2067, 'SQLITE_CONSTRAINT_UNIQUE'], 'IntegrityError', ['OperationalError', 'no such table: nope'], 'OperationalError', 'Incorrect number of bindings supplied. The current statement uses 1, and there are 2 supplied.', 'You did not supply a value for binding parameter :a.', 'You can only execute one statement at a time.', 'executemany() can only execute DML statements.', 'ValueError', [True, True, True, True, True, False], 'Cannot operate on a closed cursor.', 'Cannot operate on a closed database.']`)
}

// Python's legacy transaction control: DML opens a transaction that
// commit() ends; DDL and SELECT do not open one; close() discards what was
// not committed; the context manager commits or rolls back without closing.
func TestSqlite3Transactions(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "tx.db")
	got, err := evalSqlite3(t, &plugin.Policy{AllowedPaths: []string{dir}}, `
import sqlite3
out = []
con = sqlite3.connect("`+db+`")
con.execute("create table t (x)")
out.append(con.in_transaction)
con.execute("insert into t values (1)")
out.append(con.in_transaction)
con.rollback()
out.append([con.in_transaction, con.execute("select count(*) from t").fetchone()[0]])
con.execute("insert into t values (2)")
con.commit()
con.execute("insert into t values (3)")
con.close()
con = sqlite3.connect("`+db+`")
out.append(con.execute("select x from t").fetchall())
try:
    with con:
        con.execute("insert into t values (4)")
        raise KeyError("boom")
except KeyError:
    pass
with con:
    con.execute("insert into t values (5)")
out.append([con.in_transaction, con.execute("select x from t order by x").fetchall()])
con.isolation_level = None
out.append(con.isolation_level)
con.execute("insert into t values (6)")
out.append(con.in_transaction)
con.execute("begin")
out.append(con.in_transaction)
con.execute("insert into t values (7)")
con.execute("rollback")
out.append([con.in_transaction, con.execute("select count(*) from t").fetchone()[0]])
con.isolation_level = "IMMEDIATE"
con.execute("insert into t values (8)")
out.append(con.in_transaction)
con.isolation_level = None
out.append(con.in_transaction)
con.executescript("begin; insert into t values (9);")
out.append(con.in_transaction)
con.execute("commit")
con.executescript("""
create table u (y);
insert into u values (1);
create trigger tr after insert on u begin insert into t values (100 + new.y); end;
insert into u values (2);
""")
out.append([con.in_transaction, con.execute("select x from t where x > 100").fetchall(), con.total_changes > 0])
con.close()
out
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	want := `[False, True, [False, 0], [(2,)], [False, [(2,), (5,)]], None, False, True, [False, 3], True, False, True, [False, [(102,)], True]]`
	if got.Inspect() != want {
		t.Fatalf("got  %s\nwant %s", got.Inspect(), want)
	}
}

func TestSqlite3ModuleAttributes(t *testing.T) {
	got, err := evalSqlite3(t, nil, `
import sqlite3
[sqlite3.paramstyle, sqlite3.apilevel, sqlite3.PARSE_DECLTYPES, sqlite3.PARSE_COLNAMES,
 len(sqlite3.sqlite_version_info) == 3, sqlite3.sqlite_version == ".".join([str(p) for p in sqlite3.sqlite_version_info]),
 sqlite3.complete_statement("select 1;"), sqlite3.complete_statement("select 1"),
 sqlite3.complete_statement("select ';"), sqlite3.complete_statement("create trigger tr after insert on u begin select 1; end;"),
 sqlite3.complete_statement("create trigger tr after insert on u begin select 1;")]
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if want := "['qmark', '2.0', 1, 2, True, True, True, False, False, True, False]"; got.Inspect() != want {
		t.Fatalf("got %s, want %s", got.Inspect(), want)
	}
}

// sqlite3 opens databases through the plugin's open(): a path outside the
// allowed paths is refused with exactly the error scriptling.sqlite gives.
func TestSqlite3PathPolicyMatchesScriptlingSqlite(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside", "app.db")
	policy := &plugin.Policy{AllowedPaths: []string{filepath.Join(dir, "allowed")}}
	_, nativeErr := evalSqlite3(t, policy, `
import scriptling.sqlite as sqlite
sqlite.connect("`+outside+`")
`)
	_, dbapiErr := evalSqlite3(t, policy, `
import sqlite3
sqlite3.connect("`+outside+`")
`)
	if nativeErr == nil || dbapiErr == nil {
		t.Fatalf("both must be refused: scriptling.sqlite=%v sqlite3=%v", nativeErr, dbapiErr)
	}
	if !strings.Contains(dbapiErr.Error(), "is not in the allowed paths") {
		t.Fatalf("sqlite3 refusal: %v", dbapiErr)
	}
	// The position differs by design: each names the module that raised it.
	stripLoc := func(s string) string {
		if i := strings.LastIndex(s, " ("); i >= 0 && strings.HasSuffix(s, ")") {
			return s[:i]
		}
		return s
	}
	nativeMsg := nativeErr.Error()
	dbapiMsg := dbapiErr.Error()
	if i := strings.Index(nativeMsg, "path "); i >= 0 {
		nativeMsg = nativeMsg[i:]
	}
	if i := strings.Index(dbapiMsg, "path "); i >= 0 {
		dbapiMsg = dbapiMsg[i:]
	}
	if stripLoc(nativeMsg) != stripLoc(dbapiMsg) {
		t.Fatalf("refusals differ:\n scriptling.sqlite: %v\n sqlite3:           %v", nativeErr, dbapiErr)
	}

	// The refusal is not one of sqlite3's own exceptions, and a script
	// catching Exception sees the same message for both.
	got, err := evalSqlite3(t, policy, `
import sqlite3
import scriptling.sqlite as sqlite
msgs = []
for open_db in [lambda: sqlite.connect("`+outside+`"), lambda: sqlite3.connect("`+outside+`")]:
    try:
        open_db()
        msgs.append("opened")
    except sqlite3.Error:
        msgs.append("sqlite3.Error")
    except Exception as e:
        msgs.append(str(e))
[msgs[0] == msgs[1], msgs[1]]
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if !strings.HasPrefix(got.Inspect(), "[True, 'path ") {
		t.Fatalf("got %s", got.Inspect())
	}

	// uri=False keeps a file: name a plain (relative) path, still judged.
	_, err = evalSqlite3(t, policy, `
import sqlite3
sqlite3.connect("file:`+outside+`", uri=True)
`)
	if err == nil || !strings.Contains(err.Error(), "allowed paths") {
		t.Fatalf("file: uri outside the allowed paths: %v", err)
	}
}

func TestSqlite3FileWithinAllowedPaths(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "app.db")
	got, err := evalSqlite3(t, &plugin.Policy{AllowedPaths: []string{dir}}, `
import sqlite3
con = sqlite3.connect("`+db+`", timeout=2)
con.execute("create table t (v text)")
con.execute("insert into t values (?)", ["kept"])
con.commit()
con.close()
con = sqlite3.connect("file:`+db+`?mode=ro", uri=True)
v = con.execute("select v from t").fetchone()[0]
con.close()
v
`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got.Inspect() != "kept" {
		t.Fatalf("got %s", got.Inspect())
	}
}

// Without the plugin there is no sqlite3 module.
func TestSqlite3AbsentWithoutPlugin(t *testing.T) {
	p := scriptling.New()
	stdlib.RegisterAll(p)
	if _, err := p.Eval("import sqlite3"); err == nil || !strings.Contains(err.Error(), "sqlite3") {
		t.Fatalf("import sqlite3 without the plugin: %v", err)
	}
}

func TestExternalSqlite3(t *testing.T) {
	bin := plugintest.BuildPlugin(t, "./cmd")
	result, err := plugintest.External(t, bin, nil, sqlite3Script)
	if err != nil {
		t.Fatalf("external eval: %v", err)
	}
	if result.Inspect() != sqlite3Want {
		t.Fatalf("external sqlite3:\n got  %s\n want %s", result.Inspect(), sqlite3Want)
	}
}

func TestExternalSqlite3PathPolicy(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside", "app.db")
	bin := plugintest.BuildPlugin(t, "./cmd")
	policy := &plugin.Policy{AllowedPaths: []string{filepath.Join(dir, "allowed")}}
	_, err := plugintest.External(t, bin, policy, `
import sqlite3
sqlite3.connect("`+outside+`")
`)
	if err == nil || !strings.Contains(err.Error(), "is not in the allowed paths") {
		t.Fatalf("external sqlite3 outside the allowed paths: %v", err)
	}
	result, err := plugintest.External(t, bin, nil, `
import sqlite3
con = sqlite3.connect(":memory:")
con.execute("create table t (id integer primary key, name text unique)")
con.execute("insert into t (name) values ('a')")
try:
    con.execute("insert into t (name) values ('a')")
    r = "no error"
except sqlite3.IntegrityError as e:
    r = [str(e), e.sqlite_errorcode]
r
`)
	if err != nil {
		t.Fatalf("external eval: %v", err)
	}
	if want := "['UNIQUE constraint failed: t.name', 2067]"; result.Inspect() != want {
		t.Fatalf("external IntegrityError: got %s want %s", result.Inspect(), want)
	}
}

func TestScanSQL(t *testing.T) {
	for _, tc := range []struct {
		src        string
		statements int
		complete   bool
		qmarks     int
		named      int
		keyword    string
	}{
		{"", 0, false, 0, 0, ""},
		{";", 0, true, 0, 0, ""},
		{"select 1", 1, false, 0, 0, "SELECT"},
		{"select ?, ?;", 1, true, 2, 0, "SELECT"},
		{"select '?;' -- ; ?\n, \"a;\" /* ; ? */ , ?", 1, false, 1, 0, "SELECT"},
		{"insert into t values (:a, @b, $c, :a)", 1, false, 0, 4, "INSERT"},
		{"select 1; select 2;", 2, true, 0, 0, "SELECT"},
		{"  -- only a comment\n /* and this */ ", 0, false, 0, 0, ""},
		{"create trigger tr after insert on t begin insert into u values (1); update u set x = case when 1 then 2 end; end; select 1;", 2, true, 0, 0, "CREATE"},
		{"create temp trigger tr after insert on t begin select 1;", 1, false, 0, 0, "CREATE"},
		{"select [a;b], `c;d` from t", 1, false, 0, 0, "SELECT"},
	} {
		res := scanSQL(tc.src)
		if len(res.statements) != tc.statements || res.complete != tc.complete {
			t.Errorf("%q: %d statements complete=%v, want %d complete=%v", tc.src, len(res.statements), res.complete, tc.statements, tc.complete)
			continue
		}
		if tc.statements > 0 {
			st := res.statements[0]
			if st.qmarks != tc.qmarks || len(st.named) != tc.named || st.keyword != tc.keyword {
				t.Errorf("%q: qmarks=%d named=%d keyword=%q", tc.src, st.qmarks, len(st.named), st.keyword)
			}
		}
	}
}
