package stdlib

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// Python's traceback module. Scriptling exceptions record where they were
// raised (file, line and function) but no stack of frames, so an exception
// formats as a "Traceback (most recent call last):" section with that one
// frame, then the "Type: message" line, preceded by its __cause__ /
// __context__ chain with Python's separator messages. An exception with no
// recorded place (one never raised) formats as CPython formats one whose
// __traceback__ is None: the "Type: message" line alone. format_exc() and
// print_exc() use the exception being handled by the enclosing except block,
// and give "NoneType: None" outside one, as CPython does.

const (
	tbCauseMessage   = "\nThe above exception was the direct cause of the following exception:\n\n"
	tbContextMessage = "\nDuring handling of the above exception, another exception occurred:\n\n"
)

// tbExceptionName is the qualified type name Python prints: the class name,
// prefixed by its module unless that is __main__ or builtins.
func tbExceptionName(v object.Object) string {
	switch e := v.(type) {
	case *object.Exception:
		if e.OriginInstance != nil && e.OriginInstance.Class != nil {
			return tbClassName(e.OriginInstance.Class)
		}
		if e.ExceptionType == "" {
			return "Exception"
		}
		return e.ExceptionType
	case *object.Instance:
		return tbClassName(e.Class)
	}
	return object.PythonTypeName(v)
}

func tbClassName(c *object.Class) string {
	if c.Module != "" && c.Module != "__main__" && c.Module != "builtins" {
		return c.Module + "." + c.Name
	}
	return c.Name
}

// tbChainLinks returns an exception's __cause__, __context__ and
// __suppress_context__ (nil for None).
func tbChainLinks(v object.Object) (cause, context object.Object, suppress bool) {
	switch e := v.(type) {
	case *object.Exception:
		if e.Cause != nil {
			cause = e.Cause
		}
		if e.Context != nil {
			context = e.Context
		}
		return cause, context, e.SuppressContext
	case *object.Instance:
		get := func(name string) object.Object {
			if f, ok := e.GetField(name); ok && f != nil && f.Type() != object.NULL_OBJ {
				return f
			}
			return nil
		}
		if s, ok := e.GetField("__suppress_context__"); ok && s != nil {
			suppress, _ = s.AsBool()
		}
		return get("__cause__"), get("__context__"), suppress
	}
	return nil, nil, false
}

// tbFormatOnly is format_exception_only(value): the "Type: message" line.
func tbFormatOnly(ctx context.Context, value object.Object) (string, object.Object) {
	name := tbExceptionName(value)
	if value == nil || value.Type() == object.NULL_OBJ {
		return "NoneType: None\n", nil
	}
	msg, err := object.Str(ctx, value)
	if err != nil {
		if errors.IsRunStop(err) {
			return "", err
		}
		msg = "<exception str() failed>"
	}
	if msg == "" {
		return name + "\n", nil
	}
	return name + ": " + msg + "\n", nil
}

// tbFrame is the traceback section for where exc was raised, or "" when
// that is not known.
func tbFrame(exc object.Object) string {
	e, ok := exc.(*object.Exception)
	if !ok {
		return ""
	}
	file, line, fn := e.Position()
	if line <= 0 {
		return ""
	}
	if file == "" {
		file = "<string>"
	}
	if fn == "" {
		fn = "<module>"
	}
	return "Traceback (most recent call last):\n  File \"" + file + "\", line " + strconv.Itoa(line) + ", in " + fn + "\n"
}

// tbFormat is format_exception(value, chain=chain): the exception, preceded
// by the exceptions it was raised from or while handling, oldest first.
func tbFormat(ctx context.Context, value object.Object, chain bool) ([]string, object.Object) {
	// TracebackException(compact=True): follow __cause__, else __context__
	// unless suppressed, never revisiting an exception.
	type link struct {
		msg string
		exc object.Object
	}
	links := []link{{"", value}}
	if chain && value != nil {
		seen := []object.Object{value}
		for cur := value; ; {
			cause, context, suppress := tbChainLinks(cur)
			var next object.Object
			msg := ""
			if cause != nil && !slices.Contains(seen, cause) {
				next, msg = cause, tbCauseMessage
			} else if cause == nil && context != nil && !suppress && !slices.Contains(seen, context) {
				next, msg = context, tbContextMessage
			}
			if next == nil {
				break
			}
			links[len(links)-1].msg = msg
			links = append(links, link{"", next})
			seen = append(seen, next)
			cur = next
		}
	}
	limit := object.OutputLimit()
	total := 0
	var out []string
	for i := len(links) - 1; i >= 0; i-- {
		// links[i].msg says how links[i] relates to the older links[i+1],
		// already written: it goes between them.
		if links[i].msg != "" {
			out = append(out, links[i].msg)
		}
		line, err := tbFormatOnly(ctx, links[i].exc)
		if err != nil {
			return nil, err
		}
		line = tbFrame(links[i].exc) + line
		out = append(out, line)
		total += len(line)
		if limit > 0 && int64(total) > limit {
			return nil, object.NewOutputTooLargeError("traceback", limit)
		}
	}
	return out, nil
}

// tbCurrentException is sys.exception(): the exception the enclosing except
// block is handling, or None.
func tbCurrentException(ctx context.Context) object.Object {
	if v, ok := libutil.EnvFromContext(ctx).Get("__current_exception__"); ok && v != nil {
		return v
	}
	return &object.Null{}
}

func tbStrings(lines []string) *object.List {
	elems := make([]object.Object, len(lines))
	for i, l := range lines {
		elems[i] = object.NewString(l)
	}
	return &object.List{Elements: elems}
}

// tbChainArg reads the chain= option.
func tbChainArg(v object.Object) bool {
	if v == nil {
		return true
	}
	b, _ := v.AsBool()
	return b
}

// tbExceptionArgs resolves format_exception's (exc, value, tb) to the value
// formatted: value and tb must both be given or both omitted.
func tbExceptionArgs(vals map[string]object.Object) (object.Object, object.Object) {
	value, tb := vals["value"], vals["tb"]
	if (value == nil) != (tb == nil) {
		return nil, errors.NewValueError("Both or neither of value and tb must be given")
	}
	if value == nil {
		return vals["exc"], nil
	}
	return value, nil
}

func tbWriteLines(ctx context.Context, file object.Object, lines []string) object.Object {
	if err := ppWrite(ctx, file, strings.Join(lines, ""), true); err != nil {
		return err
	}
	return &object.Null{}
}

// tbBind binds arguments like a Python signature: positional names in
// order (the first positionalOnly of them positional-only), then keyword
// names. A positional-only name given by keyword is an error, as in Python.
func tbBind(fn string, positional []string, positionalOnly, required int, keywords []string, args []object.Object, kwargs object.Kwargs) (map[string]object.Object, object.Object) {
	if len(args) > len(positional) {
		return nil, errors.NewTypeErrorTagged("%s() takes from %d to %d positional arguments but %d were given", fn, required, len(positional), len(args))
	}
	vals := make(map[string]object.Object, len(positional)+len(keywords))
	for i, a := range args {
		vals[positional[i]] = a
	}
	for key, val := range kwargs.All() {
		i := slices.Index(positional, key)
		if (i < 0 || i < positionalOnly) && !slices.Contains(keywords, key) {
			return nil, errors.NewTypeErrorTagged("%s() got an unexpected keyword argument '%s'", fn, key)
		}
		if _, dup := vals[key]; dup {
			return nil, errors.NewTypeErrorTagged("%s() got multiple values for argument '%s'", fn, key)
		}
		vals[key] = val
	}
	for _, name := range positional[:required] {
		if vals[name] == nil {
			return nil, errors.NewTypeErrorTagged("%s() missing 1 required positional argument: '%s'", fn, name)
		}
	}
	return vals, nil
}

// tbCheckTraceback accepts only None: no Scriptling exception has a
// traceback object.
func tbCheckTraceback(fn string, tb object.Object) object.Object {
	if tb != nil && tb.Type() != object.NULL_OBJ {
		return errors.NewTypeErrorTagged("%s() expected a traceback object or None, got %s (Scriptling exceptions have no traceback: __traceback__ is None)", fn, object.PythonTypeName(tb))
	}
	return nil
}

var TracebackLibrary = object.NewLibrary(TracebackLibraryName, map[string]*object.Builtin{
	"format_exc": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("format_exc", []string{"limit", "chain"}, 0, 0, nil, args, kwargs)
			if err != nil {
				return err
			}
			lines, err := tbFormat(ctx, tbCurrentException(ctx), tbChainArg(vals["chain"]))
			if err != nil {
				return err
			}
			return object.NewString(strings.Join(lines, ""))
		},
		HelpText: `format_exc(limit=None, chain=True) - The exception being handled, formatted as a string

Inside an except block returns a "Traceback (most recent call last):"
section naming the file, line and function the exception was raised in,
then "Type: message\n", preceded by any chained exceptions (raise ... from
..., or an exception raised while handling another) with Python's "The
above exception was the direct cause..." and "During handling of the above
exception..." separators. Outside an except block returns
"NoneType: None\n". Only the frame the exception was raised in is shown:
Scriptling does not record the calls that led there.

Example:
  import traceback
  try:
      int("x")
  except ValueError:
      log = traceback.format_exc()`,
	},
	"print_exc": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("print_exc", []string{"limit", "file", "chain"}, 0, 0, nil, args, kwargs)
			if err != nil {
				return err
			}
			lines, err := tbFormat(ctx, tbCurrentException(ctx), tbChainArg(vals["chain"]))
			if err != nil {
				return err
			}
			return tbWriteLines(ctx, vals["file"], lines)
		},
		HelpText: "print_exc(limit=None, file=None, chain=True) - Write format_exc() to file (sys.stderr when None); file is any object with a write() method",
	},
	"format_exception": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("format_exception", []string{"exc", "value", "tb", "limit", "chain"}, 1, 1, nil, args, kwargs)
			if err != nil {
				return err
			}
			value, err := tbExceptionArgs(vals)
			if err != nil {
				return err
			}
			lines, err := tbFormat(ctx, value, tbChainArg(vals["chain"]))
			if err != nil {
				return err
			}
			return tbStrings(lines)
		},
		HelpText: `format_exception(exc, /, value=None, tb=None, limit=None, chain=True) - Format an exception as a list of strings

Accepts the exception itself, or Python's older (type, value, tb) triple.
Each string ends in a newline; "".join() them for the full text.`,
	},
	"format_exception_only": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("format_exception_only", []string{"exc", "value"}, 1, 1, []string{"show_group"}, args, kwargs)
			if err != nil {
				return err
			}
			value := vals["exc"]
			if v := vals["value"]; v != nil {
				value = v
			}
			line, err := tbFormatOnly(ctx, value)
			if err != nil {
				return err
			}
			return tbStrings([]string{line})
		},
		HelpText: "format_exception_only(exc, /, value=None) - The exception's \"Type: message\\n\" line, in a list",
	},
	"print_exception": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("print_exception", []string{"exc", "value", "tb", "limit", "file", "chain"}, 1, 1, nil, args, kwargs)
			if err != nil {
				return err
			}
			value, err := tbExceptionArgs(vals)
			if err != nil {
				return err
			}
			lines, err := tbFormat(ctx, value, tbChainArg(vals["chain"]))
			if err != nil {
				return err
			}
			return tbWriteLines(ctx, vals["file"], lines)
		},
		HelpText: "print_exception(exc, /, value=None, tb=None, limit=None, file=None, chain=True) - Write format_exception() to file (sys.stderr when None)",
	},
	"extract_tb": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("extract_tb", []string{"tb", "limit"}, 0, 1, nil, args, kwargs)
			if err != nil {
				return err
			}
			if err := tbCheckTraceback("extract_tb", vals["tb"]); err != nil {
				return err
			}
			return &object.List{}
		},
		HelpText: "extract_tb(tb, limit=None) - The frames of a traceback: always [] (Scriptling exceptions have no traceback; __traceback__ is None)",
	},
	"format_tb": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("format_tb", []string{"tb", "limit"}, 0, 1, nil, args, kwargs)
			if err != nil {
				return err
			}
			if err := tbCheckTraceback("format_tb", vals["tb"]); err != nil {
				return err
			}
			return &object.List{}
		},
		HelpText: "format_tb(tb, limit=None) - The formatted frames of a traceback: always [] (Scriptling exceptions have no traceback)",
	},
	"print_tb": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			vals, err := tbBind("print_tb", []string{"tb", "limit", "file"}, 0, 1, nil, args, kwargs)
			if err != nil {
				return err
			}
			if err := tbCheckTraceback("print_tb", vals["tb"]); err != nil {
				return err
			}
			return &object.Null{}
		},
		HelpText: "print_tb(tb, limit=None, file=None) - Print a traceback's frames: prints nothing (Scriptling exceptions have no traceback)",
	},
}, nil, "Format and print exceptions (Python's traceback)")
