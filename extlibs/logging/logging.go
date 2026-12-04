// Package logging provides the logging extension library.
package logging

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"weak"

	"github.com/paularlott/logger"
	logslog "github.com/paularlott/logger/slog"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// Python's level numbers.
const (
	levelNotset   = 0
	levelDebug    = 10
	levelInfo     = 20
	levelWarning  = 30
	levelError    = 40
	levelCritical = 50
)

var levelNames = map[int64]string{
	levelNotset: "NOTSET", levelDebug: "DEBUG", levelInfo: "INFO",
	levelWarning: "WARNING", levelError: "ERROR", levelCritical: "CRITICAL",
}

var levelValues = map[string]int64{
	"NOTSET": levelNotset, "DEBUG": levelDebug, "INFO": levelInfo, "WARNING": levelWarning,
	"WARN": levelWarning, "ERROR": levelError, "CRITICAL": levelCritical, "FATAL": levelCritical,
}

// rootName is the root logger's name, as in Python.
const rootName = "root"

// loggerData is a Logger instance's native data.
type loggerData struct {
	log   logger.Logger
	name  string
	state *interpState
}

// interpState is one interpreter's loggers: getLogger(name) returns the same
// object every time within an interpreter, and levels set by setLevel or
// basicConfig never reach the host logger or another interpreter.
type interpState struct {
	mu         sync.Mutex
	loggers    map[string]*object.Instance
	root       *object.Instance
	configured bool // basicConfig has run; later calls need force=True
}

// LoggerClass is the class of the objects getLogger returns.
var LoggerClass = &object.Class{Name: "Logger"}

type loggerMethod func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object

func init() {
	method := func(fn loggerMethod) *object.Builtin {
		return &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if len(args) > 0 {
				if self, ok := args[0].(*object.Instance); ok {
					if d, ok := self.NativeData.(*loggerData); ok {
						return fn(ctx, d, self, kwargs, args[1:])
					}
				}
			}
			return errors.NewTypeErrorTagged("Logger method called without a Logger")
		}}
	}
	methods := map[string]object.Object{
		"log": method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			if len(args) == 0 {
				return errors.NewTypeErrorTagged("log() missing required argument: 'level'")
			}
			lvl, ok := args[0].(*object.Integer)
			if !ok {
				return errors.NewTypeErrorTagged("level must be an integer")
			}
			return d.emit(ctx, self, lvl.IntValue(), false, kwargs, args[1:])
		}),
		"exception": method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			return d.emit(ctx, self, levelError, true, kwargs, args)
		}),
		"setLevel": method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			if len(args) != 1 {
				return errors.NewTypeErrorTagged("setLevel() takes exactly one argument (%d given)", len(args))
			}
			lvl, err := checkLevel(args[0])
			if err != nil {
				return err
			}
			self.SetField("level", object.NewInteger(lvl))
			return &object.Null{}
		}),
		"getEffectiveLevel": method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			return object.NewInteger(d.effectiveLevel(self))
		}),
		"isEnabledFor": method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			if len(args) != 1 {
				return errors.NewTypeErrorTagged("isEnabledFor() takes exactly one argument (%d given)", len(args))
			}
			lvl, ok := args[0].(*object.Integer)
			if !ok {
				return errors.NewTypeErrorTagged("level must be an integer")
			}
			return object.NewBoolean(lvl.IntValue() >= d.effectiveLevel(self))
		}),
	}
	for name, lvl := range map[string]int64{
		"debug": levelDebug, "info": levelInfo, "warning": levelWarning, "warn": levelWarning,
		"error": levelError, "critical": levelCritical, "fatal": levelCritical,
	} {
		methods[name] = method(func(ctx context.Context, d *loggerData, self *object.Instance, kwargs object.Kwargs, args []object.Object) object.Object {
			return d.emit(ctx, self, lvl, false, kwargs, args)
		})
	}
	LoggerClass.Methods = methods
}

// checkLevel converts a level given as an int or a level name, as Python's
// setLevel and basicConfig(level=...) accept.
func checkLevel(v object.Object) (int64, object.Object) {
	switch l := v.(type) {
	case *object.Integer:
		return l.IntValue(), nil
	case *object.String:
		if n, ok := levelValues[l.StringValue()]; ok {
			return n, nil
		}
		return 0, errors.NewValueError("Unknown level: %s", strconv.Quote(l.StringValue()))
	}
	return 0, errors.NewTypeErrorTagged("Level not an integer or a valid string: %s", v.Inspect())
}

// levelOf reads a logger's own level; a script may also assign logger.level.
func levelOf(inst *object.Instance) int64 {
	if v, ok := inst.GetField("level"); ok {
		if i, ok := v.(*object.Integer); ok {
			return i.IntValue()
		}
	}
	return levelNotset
}

// effectiveLevel is the logger's own level, else its nearest dotted parent's
// ("a" for "a.b"), else the root's. NOTSET (0) throughout means the script
// filters nothing and the host logger's level alone decides.
func (d *loggerData) effectiveLevel(self *object.Instance) int64 {
	if lvl := levelOf(self); lvl != levelNotset {
		return lvl
	}
	s := d.state
	s.mu.Lock()
	defer s.mu.Unlock()
	name := d.name
	for i := strings.LastIndexByte(name, '.'); i >= 0; i = strings.LastIndexByte(name, '.') {
		name = name[:i]
		if parent, ok := s.loggers[name]; ok {
			if lvl := levelOf(parent); lvl != levelNotset {
				return lvl
			}
		}
	}
	return levelOf(s.root)
}

// emit logs args[0] % args[1:] at lvl, unless the script's level filters it.
func (d *loggerData) emit(ctx context.Context, self *object.Instance, lvl int64, withExc bool, kwargs object.Kwargs, args []object.Object) object.Object {
	if name, ok := kwargs.Unknown("exc_info", "extra", "stack_info", "stacklevel"); ok {
		return errors.NewTypeErrorTagged("got an unexpected keyword argument '%s'", name)
	}
	if len(args) == 0 {
		return errors.NewTypeErrorTagged("missing required argument: 'msg'")
	}
	if lvl < d.effectiveLevel(self) {
		return object.NewBoolean(true)
	}
	msg, errObj := formatMessage(ctx, args[0], args[1:])
	if errObj != nil {
		return errObj
	}
	if excInfo := kwargs.Get("exc_info"); excInfo != nil {
		b, _ := excInfo.AsBool()
		withExc = b
		if _, isExc := excInfo.(*object.Exception); isExc {
			withExc = true
		}
	}
	var kv []any
	if withExc {
		if exc := exceptionText(ctx, kwargs.Get("exc_info")); exc != "" {
			kv = append(kv, "exception", exc)
		}
	}
	if extra, ok := kwargs.Get("extra").(*object.Dict); ok {
		for _, pair := range extra.OrderedPairs() {
			k, _ := object.Str(ctx, pair.Key)
			v, _ := object.Str(ctx, pair.Value)
			kv = append(kv, k, v)
		}
	}

	switch {
	case lvl >= levelError:
		d.log.Error(msg, kv...)
	case lvl >= levelWarning:
		d.log.Warn(msg, kv...)
	case lvl >= levelInfo:
		d.log.Info(msg, kv...)
	default:
		d.log.Debug(msg, kv...)
	}
	return object.NewBoolean(true)
}

// formatMessage is Python's LogRecord.getMessage: str(msg), then msg % args
// when there are args; a single non-empty dict is the mapping for %(key)s.
// A format that does not fit its args is logged as the message plus the args,
// as Python reports a logging error rather than raising.
func formatMessage(ctx context.Context, msgObj object.Object, args []object.Object) (string, object.Object) {
	msg, errObj := object.Str(ctx, msgObj)
	if errObj != nil || len(args) == 0 {
		return msg, errObj
	}
	ops := evaliface.OperatorsFromContext(ctx)
	if ops == nil {
		return "", errors.NewRuntimeError("logging: no evaluator in context")
	}
	var right object.Object = &object.Tuple{Elements: args}
	if d, ok := args[0].(*object.Dict); ok && len(args) == 1 && d.Len() > 0 {
		right = d
	}
	result := ops.BinaryOp(ctx, "%", object.NewString(msg), right)
	if s, ok := result.(*object.String); ok {
		return s.StringValue(), nil
	}
	reason := result.Inspect()
	if e, ok := result.(*object.Error); ok {
		reason = e.Message
	}
	argsRepr, _ := object.Repr(ctx, right)
	return msg + " (arguments: " + argsRepr + "; logging error: " + reason + ")", nil
}

// exceptionText renders "Type: message" for exc_info: the exception given,
// or the one an enclosing except block is handling (found through the calling
// scope, as a bare raise finds it). Empty when there is none. It is logged as
// the structured field "exception".
func exceptionText(ctx context.Context, excInfo object.Object) string {
	exc, ok := excInfo.(*object.Exception)
	if !ok {
		cur, found := libutil.EnvFromContext(ctx).Get("__current_exception__")
		if !found {
			return ""
		}
		if exc, ok = cur.(*object.Exception); !ok {
			s, _ := object.Str(ctx, cur)
			return s
		}
	}
	typ := exc.ExceptionType
	if typ == "" {
		typ = "Exception"
	}
	if exc.Message == "" {
		return typ
	}
	return typ + ": " + exc.Message
}

// Register registers the logging library with the given registrar and optional logger
// Each environment gets its own logger instance
func Register(registrar interface{ RegisterLibrary(*object.Library) }, loggerInstance logger.Logger) {
	// Create the default logger for this environment
	var envLogger logger.Logger
	if loggerInstance != nil {
		envLogger = loggerInstance
	} else {
		// Create a default logger with stdout output
		envLogger = logslog.New(logslog.Config{
			Level:  "info",
			Format: "console",
			Writer: os.Stdout,
		})
	}

	// Create library with the environment-specific logger
	loggingLibrary := createLoggingLibrary(envLogger)
	registrar.RegisterLibrary(loggingLibrary)
}

// RegisterDefault registers the logging library with default configuration
func RegisterDefault(registrar interface{ RegisterLibrary(*object.Library) }) {
	Register(registrar, nil)
}

// LibraryName is the script-visible name of the logging library.
const LibraryName = "logging"

// basicConfigKeywords are Python's basicConfig keywords.
var basicConfigKeywords = []string{"level", "format", "datefmt", "style", "handlers", "stream",
	"filename", "filemode", "force", "encoding", "errors"}

// createLoggingLibrary creates a logging library instance with the given logger
func createLoggingLibrary(hostLogger logger.Logger) *object.Library {
	// Each interpreter (root environment) using this registration has its
	// own loggers; clones and background tasks have their own roots.
	var states sync.Map // weak.Pointer[object.Environment] -> *interpState

	newLogger := func(s *interpState, name string, log logger.Logger) *object.Instance {
		return object.NewInstanceWithData(LoggerClass, map[string]object.Object{
			"name": object.NewString(name), "level": object.NewInteger(levelNotset),
		}, &loggerData{log: log, name: name, state: s})
	}
	stateFor := func(ctx context.Context) *interpState {
		root := libutil.EnvFromContext(ctx).Root()
		key := weak.Make(root)
		if v, ok := states.Load(key); ok {
			return v.(*interpState)
		}
		s := &interpState{loggers: map[string]*object.Instance{}}
		s.root = newLogger(s, rootName, hostLogger)
		v, loaded := states.LoadOrStore(key, s)
		if !loaded {
			runtime.AddCleanup(root, func(k weak.Pointer[object.Environment]) { states.Delete(k) }, key)
		}
		return v.(*interpState)
	}
	// rootCall runs a Logger method on the root logger, for the module-level
	// functions.
	rootCall := func(method string) *object.Builtin {
		m := LoggerClass.Methods[method].(*object.Builtin)
		return &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			return m.Fn(ctx, kwargs, append([]object.Object{stateFor(ctx).root}, args...)...)
		}}
	}

	functions := map[string]*object.Builtin{
		"getLogger": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				name := ""
				if len(args) > 0 {
					switch n := args[0].(type) {
					case *object.String:
						name = n.StringValue()
					case *object.Null:
					default:
						return errors.NewTypeErrorTagged("A logger name must be a string")
					}
				}
				s := stateFor(ctx)
				if name == "" || name == rootName {
					return s.root
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				inst, ok := s.loggers[name]
				if !ok {
					inst = newLogger(s, name, hostLogger.WithGroup(name))
					s.loggers[name] = inst
				}
				return inst
			},
			HelpText: "getLogger(name=None) - Return the logger with this name (the same object each call); the root logger when None",
		},
		"basicConfig": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) > 0 {
					return errors.NewTypeErrorTagged("basicConfig() takes 0 positional arguments but %d were given", len(args))
				}
				if name, ok := kwargs.Unknown(basicConfigKeywords...); ok {
					return errors.NewValueError("Unrecognised argument(s): %s", name)
				}
				// The host owns where log output goes: the library never opens
				// files or installs handlers.
				for _, k := range []string{"filename", "handlers"} {
					if v := kwargs.Get(k); v != nil {
						if _, isNone := v.(*object.Null); !isNone {
							return errors.NewValueError("basicConfig(%s=...) is not supported: log output goes to the host's logger", k)
						}
					}
				}
				if style := kwargs.Get("style"); style != nil {
					if s, ok := style.(*object.String); !ok || (s.StringValue() != "%" && s.StringValue() != "{" && s.StringValue() != "$") {
						return errors.NewValueError("Style must be one of: %%,{,$")
					}
				}
				var lvl object.Object
				if v := kwargs.Get("level"); v != nil {
					n, errObj := checkLevel(v)
					if errObj != nil {
						return errObj
					}
					lvl = object.NewInteger(n)
				}
				force := false
				if v := kwargs.Get("force"); v != nil {
					force, _ = v.AsBool()
				}
				s := stateFor(ctx)
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.configured && !force {
					return &object.Null{}
				}
				s.configured = true
				if lvl != nil {
					s.root.SetField("level", lvl)
				}
				return &object.Null{}
			},
			HelpText: "basicConfig(**kwargs) - Set the root logger's level; format, datefmt, style and stream are accepted and ignored",
		},
		"getLevelName": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) != 1 {
					return errors.NewTypeErrorTagged("getLevelName() takes exactly one argument (%d given)", len(args))
				}
				switch l := args[0].(type) {
				case *object.Integer:
					if name, ok := levelNames[l.IntValue()]; ok {
						return object.NewString(name)
					}
				case *object.String:
					if lvl, ok := levelValues[l.StringValue()]; ok {
						return object.NewInteger(lvl)
					}
				}
				s, _ := object.Str(ctx, args[0])
				return object.NewString("Level " + s)
			},
			HelpText: "getLevelName(level) - The name of a level number, or the number of a level name",
		},
	}
	for _, m := range []string{"debug", "info", "warning", "warn", "error", "critical", "fatal", "exception", "log"} {
		functions[m] = rootCall(m)
	}

	constants := map[string]object.Object{}
	for name, lvl := range levelValues {
		constants[name] = object.NewInteger(lvl)
	}
	return object.NewLibrary(LibraryName, functions, constants, "Python-style logging library")
}
