// Package sqlite is the sqlite database plugin. Scripts import it as
// scriptling.sqlite and get a relational API shared with the sql plugin:
//
//	import scriptling.sqlite as sqlite
//	conn = sqlite.connect("app.db")
//	conn.execute("create table t (id integer primary key, name text)")
//	conn.execute("insert into t (name) values (?)", "ada")
//	rows = conn.query("select * from t where name = ?", "ada")
//	tx = conn.begin()
//	tx.execute("insert into t (name) values (?)", "grace")
//	tx.commit()
//	conn.close()
//
// The database file must fall inside the host's allowed paths (":memory:"
// is always allowed). The same library serves two modes: an external plugin
// process (plugins/sqlite/cmd) and compiled-in registration (build tag
// plugin_sqlite) — Build is the single registration for both.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strings"

	sqlitedriver "modernc.org/sqlite"

	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/plugin"
	"github.com/paularlott/scriptling/plugins/internal/kwarg"
	"github.com/paularlott/scriptling/plugins/internal/relational"
)

// Description is the plugin metadata description.
const Description = "SQLite embedded database (pure Go)"

// ConnectSource is the scriptling-source wrapper for connect() used in
// external plugin mode, where a Go function cannot return an instance over
// the wire: it constructs the Connection class through the plugin object
// protocol instead. In compiled-in mode the Go builtin below is used.
const ConnectSource = `def connect(path=":memory:", timeout_ms=5000):
    return Connection(path, timeout_ms=timeout_ms)
`

// ScriptModule is the user-facing scriptling.sqlite module for compiled-in
// registration: the Connection wrapper (with get_orm) plus the shared ORM
// kit, importing the native twin.
func ScriptModule() string {
	return relational.ScriptModuleSource(compiledInTwin, true, relational.SQLiteSpec)
}

// RegisterInProcess registers the plugin for embedders and tests: the
// native twin library, the scriptling.sqlite script module and the
// Python-compatible sqlite3 module built on it.
func RegisterInProcess(registrar interface {
	RegisterLibrary(*object.Library)
	RegisterScriptLibrary(name string, script string) error
}, policy *plugin.Policy) {
	registrar.RegisterLibrary(Build(&plugin.StaticPolicy{P: policy}))
	if err := registrar.RegisterScriptLibrary("scriptling.sqlite", ScriptModule()); err != nil {
		panic("register scriptling.sqlite script module: " + err.Error())
	}
	for _, module := range CompanionModules(compiledInTwin) {
		if err := registrar.RegisterScriptLibrary(module.Name, module.Source); err != nil {
			panic("register " + module.Name + " script module: " + err.Error())
		}
	}
}

// compiledInTwin is the native library of compiled-in registration;
// external plugins serve their natives under the plugin name.
const (
	compiledInTwin = "scriptling._sqlite"
	externalNative = "scriptling.sqlite"
)

// CompanionModules returns the script modules registered beside
// scriptling.sqlite wherever the plugin is: the Python-compatible sqlite3
// module. native is the library holding the plugin's native classes
// ("scriptling._sqlite" compiled in, "scriptling.sqlite" for the external
// plugin process).
func CompanionModules(native string) []plugin.ModuleSchema {
	return []plugin.ModuleSchema{{Name: Sqlite3ModuleName, Source: Sqlite3ModuleSource(native)}}
}

// CompiledInModules is CompanionModules for compiled-in registration.
func CompiledInModules() []plugin.ModuleSchema { return CompanionModules(compiledInTwin) }

// ExternalModules is CompanionModules for the external plugin process.
func ExternalModules() []plugin.ModuleSchema { return CompanionModules(externalNative) }

const connectHelp = `connect(path=":memory:", timeout_ms=5000) -> Connection

Open a SQLite database file and return a Connection. ":memory:" opens a
private in-memory database (always allowed, no file needed). The path must
be inside the host's allowed paths. timeout_ms bounds how long writers wait
for a lock before failing.`

// Build returns the scriptling.sqlite library. policy is read at call time so an
// external plugin sees the policy its handshake delivered (the handshake
// always precedes the first function call).
func Build(policy plugin.PolicySource) *object.Library {
	connectionClass := relational.ConnectionClass(func(kwargs object.Kwargs, path string) (*relational.Conn, error) {
		timeout, errObj := kwargs.GetInt("timeout_ms", defaultTimeoutMs)
		if errObj != nil {
			return nil, kwarg.Err(errObj)
		}
		return open(policy, path, timeout)
	}).Build()

	functions := map[string]*object.Builtin{
		"connect": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				path, errObj := connectArgs(kwargs, args)
				if errObj != nil {
					return errObj
				}
				timeout, errObj := kwargs.GetInt("timeout_ms", defaultTimeoutMs)
				if errObj != nil {
					return errObj
				}
				conn, err := open(policy, path, timeout)
				if err != nil {
					return &object.Error{Message: err.Error()}
				}
				return object.NewReceiverInstance(connectionClass, "Connection", conn)
			},
			HelpText: connectHelp,
		},
		// The native half of the sqlite3 module (Sqlite3ModuleSource);
		// underscored because scripts use it through sqlite3.
		"_sqlite_version": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				return object.NewString(sqliteVersion())
			},
			HelpText: "_sqlite_version() -> str - The SQLite library version (sqlite3.sqlite_version).",
		},
		"_complete_statement": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) != 1 {
					return &object.Error{Message: "complete_statement() takes exactly one argument (statement)"}
				}
				statement, errObj := args[0].AsString()
				if errObj != nil {
					return errObj
				}
				return object.NewBoolean(scanSQL(statement).complete)
			},
			HelpText: "_complete_statement(sql) -> bool - Whether sql ends with a complete statement (sqlite3.complete_statement).",
		},
	}
	constants := map[string]object.Object{
		"Connection":   connectionClass,
		"Cursor":       relational.CursorClass().Build(),
		"Transaction":  relational.TransactionClass().Build(),
		dbapiClassName: dbapiConnectionClass(policy),
	}
	// The library registers under the twin name: the user-facing
	// scriptling.sqlite module is script source (ScriptModule) wrapping this.
	return object.NewLibrary("scriptling._sqlite", functions, constants, Description)
}

const defaultTimeoutMs = int64(5000)

// connectArgs resolves connect()'s optional path: absent means ":memory:",
// and a lone positional is the database path.
func connectArgs(kwargs object.Kwargs, args []object.Object) (string, object.Object) {
	if len(args) > 1 {
		return "", &object.Error{Message: fmt.Sprintf("connect takes at most 1 positional argument (path), got %d", len(args))}
	}
	path := ":memory:"
	if len(args) == 1 {
		value, err := args[0].AsString()
		if err != nil {
			return "", err
		}
		path = value
	}
	return path, nil
}

func open(policy plugin.PolicySource, path string, timeoutMilliseconds int64) (*relational.Conn, error) {
	if timeoutMilliseconds <= 0 {
		timeoutMilliseconds = defaultTimeoutMs
	}
	if path == "" {
		path = ":memory:"
	}
	isMemory, sharedCache, err := checkDatabase(policy.Policy(), path)
	if err != nil {
		return nil, err
	}

	// busy_timeout keeps writers from failing immediately when another
	// connection holds the lock; foreign_keys is what scripts expect on by
	// default.
	dsn := path
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn = dsn + sep + fmt.Sprintf("_pragma=busy_timeout(%d)&_pragma=foreign_keys(1)", timeoutMilliseconds)

	db := sql.OpenDB(newConnector(policy, dsn))
	// An in-memory database lives inside a single pooled connection; pooling
	// several would give each its own private database. A shared-cache memory
	// database is the exception: cache=shared is exactly the mechanism that
	// lets connections share one, so pooling stays enabled.
	if isMemory && !sharedCache {
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// A private in-memory database runs on the one pooled connection, so a
	// transaction holding it starves connection-level calls; the flag makes
	// those fail fast instead of blocking on the exhausted pool.
	return &relational.Conn{DB: db, SingleConn: isMemory && !sharedCache}, nil
}

// checkDatabase classifies a database name the way SQLite will open it and
// applies the path policy to anything that is a file. It judges both the
// database connect() opens and every ATTACH (VACUUM INTO included) a script
// runs on it, so one rule decides which files a script may reach.
//
// A name is in memory only when SQLite is sure to keep it there: ":memory:",
// a file: URI whose path is exactly ":memory:", or one whose single mode
// parameter is "memory". SQLite honours the last of repeated parameters
// where url.Values.Get returns the first, so a repeated mode is refused
// rather than guessed at. Anything else is a file the policy must allow;
// unparseable or non-local URIs fail closed.
func checkDatabase(policy *plugin.Policy, name string) (memory, sharedCache bool, err error) {
	if name == ":memory:" {
		return true, false, nil
	}
	checkPath := name
	if strings.HasPrefix(name, "file:") {
		uri, uriErr := url.Parse(name)
		if uriErr != nil || uri.Host != "" {
			return false, false, fmt.Errorf("invalid file: uri %q", name)
		}
		query, queryErr := url.ParseQuery(uri.RawQuery)
		if queryErr != nil {
			return false, false, fmt.Errorf("invalid file: uri %q", name)
		}
		uriPath := uri.Path
		if uriPath == "" {
			uriPath = uri.Opaque
		}
		modes := query["mode"]
		if len(modes) > 1 {
			return false, false, fmt.Errorf("invalid file: uri %q: mode given more than once", name)
		}
		// cache=shared shares one memory database across connections;
		// without it each pooled connection would see a private one. SQLite
		// takes the last value given.
		if caches := query["cache"]; len(caches) > 0 {
			sharedCache = caches[len(caches)-1] == "shared"
		}
		if uriPath == ":memory:" || (len(modes) == 1 && modes[0] == "memory") {
			return true, sharedCache, nil
		}
		checkPath = uriPath
	}
	if checkPath == "" {
		return false, false, fmt.Errorf("invalid database name %q", name)
	}
	if !policy.PathAllowed(checkPath) {
		return false, false, fmt.Errorf("path %q is not in the allowed paths", checkPath)
	}
	return false, sharedCache, nil
}

// connector opens the plugin's connections through a private driver whose
// connection hook installs attachAuthorizer on every physical connection,
// pooled ones included. A private driver keeps the hook off connections
// other code in the process opens through the shared "sqlite" driver.
type connector struct {
	drv *sqlitedriver.Driver
	dsn string
}

func newConnector(policy plugin.PolicySource, dsn string) connector {
	drv := &sqlitedriver.Driver{}
	authorize := attachAuthorizer(policy)
	drv.RegisterConnectionHook(func(conn sqlitedriver.ExecQuerierContext, _ string) error {
		registerer, ok := conn.(sqlitedriver.AuthorizerRegisterer)
		if !ok {
			return fmt.Errorf("sqlite driver offers no authorizer")
		}
		return registerer.RegisterAuthorizer(authorize)
	})
	return connector{drv: drv, dsn: dsn}
}

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.dsn) }
func (c connector) Driver() driver.Driver                        { return c.drv }

// attachAuthorizer refuses an ATTACH whose database the path policy would
// not let connect() open. VACUUM INTO attaches its output file, so it is
// judged the same way. SQLite passes the file name only when it is a literal;
// a computed or bound name arrives empty and is refused under a restricting
// policy, since there is nothing to judge.
func attachAuthorizer(policy plugin.PolicySource) sqlitedriver.AuthorizerFn {
	return func(action sqlitedriver.AuthorizerActionCode, file, _, _, _ string) sqlitedriver.AuthorizerReturnCode {
		if action != sqlitedriver.AuthAttach {
			return sqlitedriver.AuthorizerOK
		}
		p := policy.Policy()
		if p == nil || p.AllowedPaths == nil {
			return sqlitedriver.AuthorizerOK
		}
		if _, _, err := checkDatabase(p, file); err != nil {
			return sqlitedriver.AuthorizerDeny
		}
		return sqlitedriver.AuthorizerOK
	}
}
