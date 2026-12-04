package sqlite

import (
	"context"
	"database/sql"
	goerrors "errors"
	"fmt"
	"runtime"
	"strings"
	"sync"

	sqlitedriver "modernc.org/sqlite"

	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/plugin"
	"github.com/paularlott/scriptling/plugins/internal/relational"
)

// dbapiConn is the native half of a sqlite3 (DB-API 2.0) connection: one
// dedicated database connection, so the transaction state the sqlite3 module
// tracks is the state of the connection its statements run on. The module's
// Python surface (Connection, Cursor, Row, the exception classes) is script
// source built on top of it (Sqlite3ModuleSource).
//
// Errors carry the sqlite3 exception class the module raises in their text:
// "sqlite3.IntegrityError(2067,SQLITE_CONSTRAINT_UNIQUE): UNIQUE constraint
// failed: t.name". That survives both plugin modes, where an error crosses
// the plugin wire as text.
type dbapiConn struct {
	mu     sync.Mutex
	db     *sql.DB
	conn   *sql.Conn
	closed bool
	// begin is the statement an implicit transaction starts with
	// ("BEGIN DEFERRED"); "" with autocommit set means isolation_level=None.
	begin      string
	autocommit bool
	inTx       bool
}

const dbapiClassName = "_DBAPIConnection"

// dbapiConnectionClass builds the native connection class the sqlite3 module
// wraps. It opens databases through open(), so the host's allowed paths
// apply exactly as for scriptling.sqlite.connect.
func dbapiConnectionClass(policy plugin.PolicySource) *object.Class {
	cb := object.NewClassBuilder(dbapiClassName)
	cb.Constructor(func(ctx context.Context, kwargs object.Kwargs, path string) (*dbapiConn, error) {
		timeout, errObj := kwargs.GetInt("timeout_ms", defaultTimeoutMs)
		if errObj != nil {
			return nil, fmt.Errorf("sqlite3.ProgrammingError: timeout must be a number")
		}
		begin, autocommit, err := isolationBegin(kwargs.Get("isolation_level"))
		if err != nil {
			return nil, err
		}
		rc, err := open(policy, path, timeout)
		if err != nil {
			var se *sqlitedriver.Error
			if goerrors.As(err, &se) {
				return nil, dbapiError(err)
			}
			// The policy refusal and every other open failure are
			// reported exactly as scriptling.sqlite.connect reports them.
			return nil, err
		}
		conn, err := rc.DB.Conn(ctx)
		if err != nil {
			_ = rc.DB.Close()
			return nil, dbapiError(err)
		}
		c := &dbapiConn{db: rc.DB, conn: conn, begin: begin, autocommit: autocommit}
		// An abandoned connection closes once collected, rolling back what
		// it left uncommitted, as Python's does.
		runtime.SetFinalizer(c, func(c *dbapiConn) { c.close() })
		return c, nil
	})
	cb.MethodWithHelp("execute", func(self *dbapiConn, ctx context.Context, query string, params object.Object) (any, error) {
		return relational.ScriptResult(self.execute(ctx, query, params))
	}, `execute(sql, params) -> dict

Run one statement with params (a list for ? placeholders, a dict for named
ones, or None), opening the implicit transaction first for INSERT, UPDATE,
DELETE and REPLACE. Returns {"columns": [...] or None, "rows": [[...]],
"rowcount": int, "lastrowid": int or None, "keyword": str}.`)
	cb.MethodWithHelp("executemany", func(self *dbapiConn, ctx context.Context, query string, seq object.Object) (map[string]any, error) {
		return self.executemany(ctx, query, seq)
	}, "executemany(sql, seq_of_params) -> dict - Run a DML statement once per parameter set; returns {\"rowcount\": int}.")
	cb.MethodWithHelp("executescript", func(self *dbapiConn, ctx context.Context, script string) error {
		return self.executescript(ctx, script)
	}, "executescript(script) - Commit any open transaction, then run every statement in script.")
	cb.MethodWithHelp("commit", func(self *dbapiConn, ctx context.Context) error {
		return self.commit(ctx)
	}, "commit() - Commit the open transaction, if any.")
	cb.MethodWithHelp("rollback", func(self *dbapiConn, ctx context.Context) error {
		return self.rollback(ctx)
	}, "rollback() - Roll back the open transaction, if any.")
	cb.MethodWithHelp("close", func(self *dbapiConn) error {
		return self.close()
	}, "close() - Roll back any open transaction and close the database.")
	cb.MethodWithHelp("in_transaction", func(self *dbapiConn) bool {
		self.mu.Lock()
		defer self.mu.Unlock()
		return self.inTx
	}, "in_transaction() -> bool - Whether a transaction is open.")
	cb.MethodWithHelp("total_changes", func(self *dbapiConn, ctx context.Context) (int64, error) {
		return self.totalChanges(ctx)
	}, "total_changes() -> int - Rows changed since the database was opened.")
	cb.MethodWithHelp("set_isolation_level", func(self *dbapiConn, ctx context.Context, level object.Object) error {
		return self.setIsolationLevel(ctx, level)
	}, "set_isolation_level(level) - DEFERRED, IMMEDIATE, EXCLUSIVE, \"\" or None (autocommit; commits an open transaction).")
	cb.Method("__del__", func(self *dbapiConn) {
		_ = self.close()
	})
	return cb.Build()
}

// isolationBegin validates an isolation_level value and returns the BEGIN
// statement implicit transactions use; None means autocommit.
func isolationBegin(level object.Object) (string, bool, error) {
	if level == nil {
		return "BEGIN DEFERRED", false, nil
	}
	if _, ok := level.(*object.Null); ok {
		return "", true, nil
	}
	s, errObj := level.AsString()
	if errObj != nil {
		return "", false, fmt.Errorf("sqlite3.ProgrammingError: isolation_level must be a string or None, not %s", level.Type())
	}
	switch strings.ToUpper(s) {
	case "", "DEFERRED":
		return "BEGIN DEFERRED", false, nil
	case "IMMEDIATE":
		return "BEGIN IMMEDIATE", false, nil
	case "EXCLUSIVE":
		return "BEGIN EXCLUSIVE", false, nil
	}
	return "", false, fmt.Errorf("sqlite3.ValueError: isolation_level string must be '', 'DEFERRED', 'IMMEDIATE', or 'EXCLUSIVE'")
}

func (c *dbapiConn) checkOpen() error {
	if c.closed {
		return fmt.Errorf("sqlite3.ProgrammingError: Cannot operate on a closed database.")
	}
	return nil
}

// isDML reports whether a statement keyword opens Python's implicit
// transaction (sqlite3 in its legacy transaction control mode).
func isDML(keyword string) bool {
	switch keyword {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	}
	return false
}

// changesTxState reports whether a statement may open or end a transaction
// itself, so the connection re-reads its transaction state afterwards.
func changesTxState(st sqlStatement) bool {
	switch st.keyword {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
		return true
	}
	return false
}

// probeTx reports whether the connection is inside a transaction: BEGIN
// fails there, and an empty transaction it opens is rolled back at once.
func (c *dbapiConn) probeTx(ctx context.Context) bool {
	if _, err := c.conn.ExecContext(ctx, "BEGIN"); err != nil {
		return true
	}
	_, _ = c.conn.ExecContext(ctx, "ROLLBACK")
	return false
}

// bindArgs converts the sqlite3 parameters for st: a sequence binds the
// placeholders by position, a dict binds named placeholders.
func bindArgs(st sqlStatement, params object.Object) ([]any, error) {
	var seq []object.Object
	switch p := params.(type) {
	case nil, *object.Null:
	case *object.List:
		seq = p.Elements
	case *object.Tuple:
		seq = p.Elements
	case *object.Dict:
		if st.qmarks > 0 || st.numbered > 0 {
			return nil, fmt.Errorf("sqlite3.ProgrammingError: Binding 1 has no name, but you supplied a dictionary (which has only names).")
		}
		args := make([]any, 0, len(st.named))
		seen := make(map[string]bool, len(st.named))
		for _, name := range st.named {
			if seen[name] {
				continue
			}
			seen[name] = true
			pair, ok := p.GetByString(name)
			if !ok {
				return nil, fmt.Errorf("sqlite3.ProgrammingError: You did not supply a value for binding parameter :%s.", name)
			}
			v, err := bindValue(pair.Value)
			if err != nil {
				return nil, err
			}
			args = append(args, sql.Named(name, v))
		}
		return args, nil
	default:
		return nil, fmt.Errorf("sqlite3.ProgrammingError: parameters are of unsupported type")
	}
	want := st.qmarks + len(uniqueNames(st.named))
	if st.numbered > 0 {
		want = max(st.numbered, st.qmarks)
	}
	if want != len(seq) {
		return nil, fmt.Errorf("sqlite3.ProgrammingError: Incorrect number of bindings supplied. The current statement uses %d, and there are %d supplied.", want, len(seq))
	}
	args := make([]any, len(seq))
	for i, el := range seq {
		v, err := bindValue(el)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return args, nil
}

func uniqueNames(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// blobKey marks a dict that carries bytes across the plugin wire, which has
// no bytes type: {"__sqlite3_blob__": [int, ...]}.
const blobKey = "__sqlite3_blob__"

// bindValue converts one parameter to a driver value: None, int, float,
// str, bool and bytes, as sqlite3 adapts them by default.
func bindValue(obj object.Object) (any, error) {
	switch v := obj.(type) {
	case nil, *object.Null:
		return nil, nil
	case *object.Boolean:
		if v.BoolValue() {
			return int64(1), nil
		}
		return int64(0), nil
	case *object.Integer:
		return v.IntValue(), nil
	case *object.Float:
		return v.FloatValue(), nil
	case *object.String:
		return v.StringValue(), nil
	case *object.Bytes:
		return append([]byte{}, v.BytesValue()...), nil
	case *object.Dict:
		if pair, ok := v.GetByString(blobKey); ok {
			if list, ok := pair.Value.(*object.List); ok {
				b := make([]byte, len(list.Elements))
				for i, el := range list.Elements {
					n, errObj := el.AsInt()
					if errObj != nil || n < 0 || n > 255 {
						return nil, fmt.Errorf("sqlite3.ProgrammingError: invalid blob parameter")
					}
					b[i] = byte(n)
				}
				return b, nil
			}
		}
	}
	return nil, fmt.Errorf("sqlite3.ProgrammingError: Error binding parameter - probably unsupported type: %s", obj.Type())
}

// resultValue maps a column value onto what the sqlite3 module returns. A
// BLOB becomes a list of byte values, the one shape both the in-process
// value conversion and the plugin wire carry (the module makes it bytes
// again); a bool is an int, as SQLite stores it. Everything else converts as
// it does for scriptling.sqlite.
func resultValue(v any) any {
	switch x := v.(type) {
	case []byte:
		out := make([]any, len(x))
		for i, b := range x {
			out[i] = int64(b)
		}
		return out
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	}
	return relational.ConvertValue(v)
}

func (c *dbapiConn) execute(ctx context.Context, query string, params object.Object) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	scan := scanSQL(query)
	if len(scan.statements) > 1 {
		return nil, fmt.Errorf("sqlite3.ProgrammingError: You can only execute one statement at a time.")
	}
	result := map[string]any{"columns": nil, "rows": []any{}, "rowcount": int64(-1), "lastrowid": nil, "keyword": ""}
	if len(scan.statements) == 0 {
		return result, nil
	}
	st := scan.statements[0]
	result["keyword"] = st.keyword
	args, err := bindArgs(st, params)
	if err != nil {
		return nil, err
	}
	dml := isDML(st.keyword)
	if dml && !c.autocommit && !c.inTx {
		if _, err := c.conn.ExecContext(ctx, c.begin); err != nil {
			return nil, dbapiError(err)
		}
		c.inTx = true
	}

	if dml && !st.returning {
		res, err := c.conn.ExecContext(ctx, query, args...)
		if err != nil {
			c.afterError(ctx)
			return nil, dbapiError(err)
		}
		n, _ := res.RowsAffected()
		id, _ := res.LastInsertId()
		result["rowcount"] = n
		result["lastrowid"] = id
		return result, nil
	}

	rows, err := c.conn.QueryContext(ctx, query, args...)
	if err != nil {
		c.afterError(ctx)
		return nil, dbapiError(err)
	}
	columns, data, err := relational.ScanAll(ctx, rows, resultValue)
	if err != nil {
		c.afterError(ctx)
		return nil, dbapiError(err)
	}
	if len(columns) > 0 {
		names := make([]any, len(columns))
		for i, name := range columns {
			names[i] = name
		}
		result["columns"] = names
	}
	result["rows"] = data
	if dml {
		result["rowcount"] = int64(len(data))
		var id int64
		if err := c.conn.QueryRowContext(ctx, "SELECT last_insert_rowid()").Scan(&id); err == nil {
			result["lastrowid"] = id
		}
	}
	if changesTxState(st) {
		c.inTx = c.probeTx(ctx)
	}
	return result, nil
}

// afterError re-reads the transaction state after a failed statement:
// SQLite rolls a transaction back by itself on some errors.
func (c *dbapiConn) afterError(ctx context.Context) {
	if c.inTx {
		c.inTx = c.probeTx(ctx)
	}
}

func (c *dbapiConn) executemany(ctx context.Context, query string, seq object.Object) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return nil, err
	}
	scan := scanSQL(query)
	if len(scan.statements) > 1 {
		return nil, fmt.Errorf("sqlite3.ProgrammingError: You can only execute one statement at a time.")
	}
	if len(scan.statements) == 0 {
		return map[string]any{"rowcount": int64(-1)}, nil
	}
	st := scan.statements[0]
	if !isDML(st.keyword) || st.returning {
		return nil, fmt.Errorf("sqlite3.ProgrammingError: executemany() can only execute DML statements.")
	}
	var sets []object.Object
	switch s := seq.(type) {
	case *object.List:
		sets = s.Elements
	case *object.Tuple:
		sets = s.Elements
	default:
		return nil, fmt.Errorf("sqlite3.ProgrammingError: executemany() needs a sequence of parameter sets")
	}
	if !c.autocommit && !c.inTx {
		if _, err := c.conn.ExecContext(ctx, c.begin); err != nil {
			return nil, dbapiError(err)
		}
		c.inTx = true
	}
	stmt, err := c.conn.PrepareContext(ctx, query)
	if err != nil {
		c.afterError(ctx)
		return nil, dbapiError(err)
	}
	defer stmt.Close()
	var total int64
	for _, set := range sets {
		args, err := bindArgs(st, set)
		if err != nil {
			return nil, err
		}
		res, err := stmt.ExecContext(ctx, args...)
		if err != nil {
			c.afterError(ctx)
			return nil, dbapiError(err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return map[string]any{"rowcount": total}, nil
}

func (c *dbapiConn) executescript(ctx context.Context, script string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return err
	}
	// Python commits a pending transaction first, then runs the script as
	// written (its own BEGIN/COMMIT included).
	if c.inTx {
		if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
			return dbapiError(err)
		}
		c.inTx = false
	}
	if len(scanSQL(script).statements) == 0 {
		return nil
	}
	_, err := c.conn.ExecContext(ctx, script)
	c.inTx = c.probeTx(ctx)
	if err != nil {
		return dbapiError(err)
	}
	return nil
}

func (c *dbapiConn) commit(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return err
	}
	if !c.inTx {
		return nil
	}
	if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
		c.inTx = c.probeTx(ctx)
		return dbapiError(err)
	}
	c.inTx = false
	return nil
}

func (c *dbapiConn) rollback(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return err
	}
	if !c.inTx {
		return nil
	}
	_, err := c.conn.ExecContext(ctx, "ROLLBACK")
	c.inTx = false
	if err != nil {
		return dbapiError(err)
	}
	return nil
}

func (c *dbapiConn) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	if c.inTx {
		_, _ = c.conn.ExecContext(context.Background(), "ROLLBACK")
		c.inTx = false
	}
	_ = c.conn.Close()
	return c.db.Close()
}

func (c *dbapiConn) totalChanges(ctx context.Context) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return 0, err
	}
	var n int64
	if err := c.conn.QueryRowContext(ctx, "SELECT total_changes()").Scan(&n); err != nil {
		return 0, dbapiError(err)
	}
	return n, nil
}

func (c *dbapiConn) setIsolationLevel(ctx context.Context, level object.Object) error {
	begin, autocommit, err := isolationBegin(level)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkOpen(); err != nil {
		return err
	}
	// Python commits an open transaction when autocommit is switched on.
	if autocommit && c.inTx {
		if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
			return dbapiError(err)
		}
		c.inTx = false
	}
	c.begin, c.autocommit = begin, autocommit
	return nil
}

// sqliteCodeNames names SQLite's primary result codes and the extended
// codes scripts most often meet, for sqlite_errorname.
var sqliteCodeNames = map[int]string{
	1: "SQLITE_ERROR", 2: "SQLITE_INTERNAL", 3: "SQLITE_PERM", 4: "SQLITE_ABORT",
	5: "SQLITE_BUSY", 6: "SQLITE_LOCKED", 7: "SQLITE_NOMEM", 8: "SQLITE_READONLY",
	9: "SQLITE_INTERRUPT", 10: "SQLITE_IOERR", 11: "SQLITE_CORRUPT", 12: "SQLITE_NOTFOUND",
	13: "SQLITE_FULL", 14: "SQLITE_CANTOPEN", 15: "SQLITE_PROTOCOL", 16: "SQLITE_EMPTY",
	17: "SQLITE_SCHEMA", 18: "SQLITE_TOOBIG", 19: "SQLITE_CONSTRAINT", 20: "SQLITE_MISMATCH",
	21: "SQLITE_MISUSE", 22: "SQLITE_NOLFS", 23: "SQLITE_AUTH", 24: "SQLITE_FORMAT",
	25: "SQLITE_RANGE", 26: "SQLITE_NOTADB",
	275: "SQLITE_CONSTRAINT_CHECK", 531: "SQLITE_CONSTRAINT_COMMITHOOK",
	787: "SQLITE_CONSTRAINT_FOREIGNKEY", 1043: "SQLITE_CONSTRAINT_FUNCTION",
	1299: "SQLITE_CONSTRAINT_NOTNULL", 1555: "SQLITE_CONSTRAINT_PRIMARYKEY",
	1811: "SQLITE_CONSTRAINT_TRIGGER", 2067: "SQLITE_CONSTRAINT_UNIQUE",
	2323: "SQLITE_CONSTRAINT_VTAB", 2579: "SQLITE_CONSTRAINT_ROWID",
	517: "SQLITE_BUSY_SNAPSHOT", 261: "SQLITE_BUSY_RECOVERY", 1032: "SQLITE_READONLY_DBMOVED",
}

// exceptionForCode is CPython's mapping of SQLite result codes onto the
// DB-API exception classes.
func exceptionForCode(code int) string {
	switch code & 0xff {
	case 2, 12: // INTERNAL, NOTFOUND
		return "InternalError"
	case 7: // NOMEM
		return "MemoryError"
	case 1, 3, 4, 5, 6, 8, 9, 10, 13, 14, 15, 16, 17: // ERROR ... SCHEMA
		return "OperationalError"
	case 11: // CORRUPT
		return "DatabaseError"
	case 18: // TOOBIG
		return "DataError"
	case 19, 20: // CONSTRAINT, MISMATCH
		return "IntegrityError"
	case 21, 25: // MISUSE, RANGE
		return "InterfaceError"
	}
	return "DatabaseError"
}

// dbapiError turns a driver error into the text the sqlite3 module turns
// into one of its exceptions.
func dbapiError(err error) error {
	if err == nil {
		return nil
	}
	// An interpreter limit stopped the read: it is raised as itself (a
	// MemoryError), not as a database error.
	var limit *relational.LimitError
	if goerrors.As(err, &limit) {
		return err
	}
	var se *sqlitedriver.Error
	if goerrors.As(err, &se) {
		code := se.Code()
		msg := se.Error()
		// modernc renders "errstr: errmsg (code)"; Python reports errmsg.
		if i := strings.LastIndex(msg, fmt.Sprintf(" (%d)", code)); i >= 0 {
			msg = msg[:i]
		}
		if i := strings.Index(msg, ": "); i >= 0 {
			msg = msg[i+2:]
		}
		name := sqliteCodeNames[code]
		if name == "" {
			name = sqliteCodeNames[code&0xff]
		}
		return fmt.Errorf("sqlite3.%s(%d,%s): %s", exceptionForCode(code), code, name, msg)
	}
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "sqlite3."):
		return err
	case strings.Contains(msg, "missing named argument"):
		return fmt.Errorf("sqlite3.ProgrammingError: You did not supply a value for binding parameter: %s", msg)
	case strings.Contains(msg, "missing argument with index"):
		return fmt.Errorf("sqlite3.ProgrammingError: Incorrect number of bindings supplied: %s", msg)
	case goerrors.Is(err, context.Canceled), goerrors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("sqlite3.OperationalError: interrupted")
	case goerrors.Is(err, sql.ErrConnDone):
		return fmt.Errorf("sqlite3.ProgrammingError: Cannot operate on a closed database.")
	}
	return fmt.Errorf("sqlite3.DatabaseError: %s", msg)
}

// sqliteVersion reports the SQLite library version the plugin links.
func sqliteVersion() string {
	sqliteVersionOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			return
		}
		defer db.Close()
		_ = db.QueryRow("SELECT sqlite_version()").Scan(&sqliteVersionValue)
	})
	return sqliteVersionValue
}

var (
	sqliteVersionOnce  sync.Once
	sqliteVersionValue string
)
