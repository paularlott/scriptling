package sqlite

import "strings"

// Sqlite3ModuleName is the module name of the Python-compatible sqlite3
// layer. It exists only where the SQLite plugin is loaded: it is registered
// beside scriptling.sqlite (RegisterInProcess, the compiled-in registration
// and the external plugin's companion module), never on its own.
const Sqlite3ModuleName = "sqlite3"

// Sqlite3ModuleSource returns the sqlite3 module's script source. native is
// the library holding the plugin's native classes: "scriptling._sqlite" for
// compiled-in registration, "scriptling.sqlite" for the external plugin.
func Sqlite3ModuleSource(native string) string {
	return strings.ReplaceAll(sqlite3Source, "§NATIVE§", native)
}

const sqlite3Source = `"""Python-compatible sqlite3 (DB-API 2.0) built on the SQLite plugin."""
import §NATIVE§ as _native

apilevel = "2.0"
paramstyle = "qmark"
threadsafety = 1
version = "2.6.0"
version_info = (2, 6, 0)
sqlite_version = _native._sqlite_version()
sqlite_version_info = tuple([int(_p) for _p in sqlite_version.split(".")])
PARSE_DECLTYPES = 1
PARSE_COLNAMES = 2


class Warning(Exception):
    pass


class Error(Exception):
    pass


class InterfaceError(Error):
    pass


class DatabaseError(Error):
    pass


class DataError(DatabaseError):
    pass


class OperationalError(DatabaseError):
    pass


class IntegrityError(DatabaseError):
    pass


class InternalError(DatabaseError):
    pass


class ProgrammingError(DatabaseError):
    pass


class NotSupportedError(DatabaseError):
    pass


_EXCEPTIONS = {
    "Warning": Warning,
    "Error": Error,
    "InterfaceError": InterfaceError,
    "DatabaseError": DatabaseError,
    "DataError": DataError,
    "OperationalError": OperationalError,
    "IntegrityError": IntegrityError,
    "InternalError": InternalError,
    "ProgrammingError": ProgrammingError,
    "NotSupportedError": NotSupportedError,
    "ValueError": ValueError,
    "MemoryError": MemoryError,
}


def _translate(err):
    # The native layer reports "sqlite3.<Class>(<code>,<name>): <message>"
    # or "sqlite3.<Class>: <message>"; anything else is not ours.
    text = str(err)
    at = text.find("sqlite3.")
    if at < 0:
        return None
    rest = text[at + 8:]
    sep = rest.find(": ")
    if sep < 0:
        return None
    head = rest[:sep]
    message = rest[sep + 2:]
    code = None
    codename = None
    paren = head.find("(")
    if paren >= 0 and head.endswith(")"):
        info = head[paren + 1:len(head) - 1].split(",")
        head = head[:paren]
        if len(info) == 2:
            code = int(info[0])
            codename = info[1]
    cls = _EXCEPTIONS.get(head)
    if cls is None:
        return None
    exc = cls(message)
    if code is not None:
        exc.sqlite_errorcode = code
        exc.sqlite_errorname = codename
    return exc


def _call(fn, *args, **kwargs):
    try:
        return fn(*args, **kwargs)
    except Exception as e:
        mapped = _translate(e)
        if mapped is None:
            raise
        raise mapped from None


def _blob(value):
    # bytes cross the plugin wire as a marked list of byte values.
    if isinstance(value, bytes) or isinstance(value, bytearray):
        return {"__sqlite3_blob__": list(value)}
    return value


def _params(parameters):
    if parameters is None:
        return []
    if isinstance(parameters, dict):
        out = {}
        for k in parameters:
            out[k] = _blob(parameters[k])
        return out
    if isinstance(parameters, str) or isinstance(parameters, bytes):
        raise ProgrammingError("parameters are of unsupported type")
    return [_blob(v) for v in parameters]


def _value(v):
    if isinstance(v, list):
        return bytes(v)
    return v


def complete_statement(statement):
    """True if statement holds one or more complete SQL statements."""
    return _native._complete_statement(statement)


class Row:
    """A row with access by index and by case-insensitive column name."""

    def __init__(self, cursor, values):
        desc = cursor.description
        self._keys = [d[0] for d in desc] if desc is not None else []
        self._values = tuple(values)

    def keys(self):
        return list(self._keys)

    def __len__(self):
        return len(self._values)

    def __iter__(self):
        return iter(self._values)

    def __getitem__(self, key):
        if isinstance(key, str):
            want = key.lower()
            for i in range(len(self._keys)):
                if self._keys[i].lower() == want:
                    return self._values[i]
            raise IndexError("No item with that key")
        return self._values[key]

    def __contains__(self, value):
        return value in self._values

    def __eq__(self, other):
        if not isinstance(other, Row):
            return False
        return self._keys == other._keys and self._values == other._values

    def __ne__(self, other):
        return not self.__eq__(other)

    def __hash__(self):
        return hash((tuple(self._keys), self._values))

    def __repr__(self):
        return "<sqlite3.Row " + repr(self._values) + ">"


class Cursor:
    """A DB-API cursor. Results are read in full when a statement runs."""

    def __init__(self, connection):
        if not isinstance(connection, Connection):
            raise TypeError("Cursor needs a sqlite3.Connection")
        self.connection = connection
        self.arraysize = 1
        self.row_factory = connection.row_factory
        self.description = None
        self.rowcount = -1
        self.lastrowid = None
        self._rows = []
        self._pos = 0
        self._closed = False

    def _check(self):
        if self._closed:
            raise ProgrammingError("Cannot operate on a closed cursor.")
        self.connection._check()

    def _reset(self):
        self.description = None
        self.rowcount = -1
        self._rows = []
        self._pos = 0

    def execute(self, sql, parameters=()):
        self._check()
        if not isinstance(sql, str):
            raise TypeError("execute() argument 1 must be str")
        self._reset()
        res = _call(self.connection._native.execute, sql, _params(parameters))
        cols = res["columns"]
        if cols is not None:
            self.description = tuple([(c, None, None, None, None, None, None) for c in cols])
        self._rows = res["rows"]
        self.rowcount = res["rowcount"]
        kw = res["keyword"]
        if (kw == "INSERT" or kw == "REPLACE") and res["lastrowid"] is not None:
            self.lastrowid = res["lastrowid"]
        return self

    def executemany(self, sql, seq_of_parameters):
        self._check()
        if not isinstance(sql, str):
            raise TypeError("executemany() argument 1 must be str")
        self._reset()
        sets = [_params(p) for p in seq_of_parameters]
        res = _call(self.connection._native.executemany, sql, sets)
        self.rowcount = res["rowcount"]
        return self

    def executescript(self, sql_script):
        self._check()
        if not isinstance(sql_script, str):
            raise ValueError("script argument must be unicode.")
        self._reset()
        _call(self.connection._native.executescript, sql_script)
        return self

    def _make(self, values):
        row = tuple([_value(v) for v in values])
        factory = self.row_factory
        if factory is None:
            return row
        return factory(self, row)

    def fetchone(self):
        self._check()
        if self._pos >= len(self._rows):
            return None
        values = self._rows[self._pos]
        self._pos += 1
        return self._make(values)

    def fetchmany(self, size=None):
        self._check()
        if size is None:
            size = self.arraysize
        out = []
        while len(out) < size:
            row = self.fetchone()
            if row is None:
                break
            out.append(row)
        return out

    def fetchall(self):
        self._check()
        out = []
        while self._pos < len(self._rows):
            out.append(self.fetchone())
        return out

    def close(self):
        self._closed = True
        self._rows = []

    def setinputsizes(self, sizes):
        pass

    def setoutputsize(self, size, column=None):
        pass

    def __iter__(self):
        return self

    def __next__(self):
        row = self.fetchone()
        if row is None:
            raise StopIteration
        return row


class Connection:
    """A connection to a SQLite database file, or ":memory:"."""

    def __init__(self, database, timeout=5.0, detect_types=0, isolation_level="DEFERRED",
                 check_same_thread=True, factory=None, cached_statements=128, uri=False):
        path = database
        if isinstance(path, bytes):
            path = path.decode()
        path = str(path)
        if not uri and path.startswith("file:"):
            # Without uri=True the name is a plain file name, as in Python.
            path = "./" + path
        timeout_ms = int(float(timeout) * 1000)
        if timeout_ms < 1:
            timeout_ms = 1
        self._native = _call(_native._DBAPIConnection, path, timeout_ms=timeout_ms, isolation_level=isolation_level)
        self._isolation_level = isolation_level
        self._closed = False
        self.row_factory = None
        self.text_factory = str
        self.Warning = Warning
        self.Error = Error
        self.InterfaceError = InterfaceError
        self.DatabaseError = DatabaseError
        self.DataError = DataError
        self.OperationalError = OperationalError
        self.IntegrityError = IntegrityError
        self.InternalError = InternalError
        self.ProgrammingError = ProgrammingError
        self.NotSupportedError = NotSupportedError

    def _check(self):
        if self._closed:
            raise ProgrammingError("Cannot operate on a closed database.")

    @property
    def isolation_level(self):
        return self._isolation_level

    @isolation_level.setter
    def isolation_level(self, value):
        self._check()
        _call(self._native.set_isolation_level, value)
        self._isolation_level = value

    @property
    def in_transaction(self):
        self._check()
        return _call(self._native.in_transaction)

    @property
    def total_changes(self):
        self._check()
        return _call(self._native.total_changes)

    def cursor(self, factory=None):
        self._check()
        if factory is None:
            return Cursor(self)
        return factory(self)

    def execute(self, sql, parameters=()):
        return self.cursor().execute(sql, parameters)

    def executemany(self, sql, seq_of_parameters):
        return self.cursor().executemany(sql, seq_of_parameters)

    def executescript(self, sql_script):
        return self.cursor().executescript(sql_script)

    def commit(self):
        self._check()
        _call(self._native.commit)

    def rollback(self):
        self._check()
        _call(self._native.rollback)

    def close(self):
        if self._closed:
            return
        self._closed = True
        _call(self._native.close)

    def __enter__(self):
        self._check()
        return self

    def __exit__(self, exc_type, exc_value, traceback):
        # Commit on success, roll back on an exception; the connection stays
        # open, as in Python.
        if exc_type is None:
            try:
                self.commit()
            except Exception:
                self.rollback()
                raise
        else:
            self.rollback()
        return False


def connect(database, timeout=5.0, detect_types=0, isolation_level="DEFERRED",
            check_same_thread=True, factory=None, cached_statements=128, uri=False):
    """Open a connection to a SQLite database (":memory:" for a private
    in-memory one). The path must be inside the host's allowed paths."""
    if factory is not None:
        return factory(database, timeout=timeout, detect_types=detect_types,
                       isolation_level=isolation_level, check_same_thread=check_same_thread,
                       cached_statements=cached_statements, uri=uri)
    return Connection(database, timeout=timeout, detect_types=detect_types,
                      isolation_level=isolation_level, check_same_thread=check_same_thread,
                      cached_statements=cached_statements, uri=uri)
`
