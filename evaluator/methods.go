package evaluator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
)

func dictCallableMethodExists(dict *object.Dict, method string) bool {
	pair, ok := dict.GetByString(method)
	if !ok {
		return false
	}

	switch pair.Value.(type) {
	case *object.Builtin, *object.Function, *object.LambdaFunction, *object.Class:
		return true
	default:
		return false
	}
}

func fastStringUpper(s string) string {
	// First pass: check for any non-ASCII byte. If present, defer to the
	// Unicode-aware implementation so characters like "é" are uppercased
	// correctly even when they appear after an ASCII lowercase letter.
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			// Python's full case mapping: ß uppercases to SS, ﬁ to FI.
			return unicodeUpper(s)
		}
	}
	// Pure ASCII fast path.
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' {
			buf := make([]byte, len(s))
			copy(buf, s[:i])
			buf[i] = c - ('a' - 'A')
			for j := i + 1; j < len(s); j++ {
				c = s[j]
				if 'a' <= c && c <= 'z' {
					buf[j] = c - ('a' - 'A')
				} else {
					buf[j] = c
				}
			}
			return string(buf)
		}
	}
	return s
}

func fastStringLower(s string) string {
	// First pass: check for any non-ASCII byte. If present, defer to the
	// Unicode-aware implementation so characters like "É" are lowercased
	// correctly even when they appear after an ASCII uppercase letter.
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			// Full mapping, with a final Σ lowercased to ς.
			return unicodeLower(s)
		}
	}
	// Pure ASCII fast path.
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			buf := make([]byte, len(s))
			copy(buf, s[:i])
			buf[i] = c + ('a' - 'A')
			for j := i + 1; j < len(s); j++ {
				c = s[j]
				if 'A' <= c && c <= 'Z' {
					buf[j] = c + ('a' - 'A')
				} else {
					buf[j] = c
				}
			}
			return string(buf)
		}
	}
	return s
}

// codecParams are the parameters of str.encode and bytes.decode.
var codecParams = []string{"encoding", "errors"}

func callStringMethodWithKeywords(ctx context.Context, obj object.Object, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	// Handle universal methods
	switch method {
	case "type":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("type() does not accept keyword arguments")
		}
		return typeOf(obj)
	}

	// A keyword the built-in method does not read is a TypeError. A dict is
	// checked in callDictMethod, after its library members.
	if keywords.Len() > 0 {
		if obj.Type() != object.DICT_OBJ {
			if err := checkMethodKeywords(obj, method, keywords); err != nil {
				return err
			}
		}
	}

	// Handle library method calls (dictionaries)
	if obj.Type() == object.DICT_OBJ {
		return checkResult(callDictMethod(ctx, obj.(*object.Dict), method, args, keywords, env))
	}

	// Handle integer methods
	if obj.Type() == object.INTEGER_OBJ {
		return callIntegerMethod(ctx, obj, obj.(*object.Integer), method, args, keywords)
	}

	// Handle float methods
	if obj.Type() == object.FLOAT_OBJ {
		return callFloatMethod(ctx, obj.(*object.Float), method, args, keywords)
	}

	// Handle list methods
	if obj.Type() == object.LIST_OBJ {
		return checkResult(callListMethod(ctx, obj.(*object.List), method, args, keywords, env))
	}

	// Handle set methods
	if obj.Type() == object.SET_OBJ {
		return checkResult(callSetMethod(ctx, obj.(*object.Set), method, args, keywords, env))
	}

	// Handle tuple methods
	if obj.Type() == object.TUPLE_OBJ {
		return checkResult(callTupleMethod(ctx, obj.(*object.Tuple), method, args, env))
	}

	// Handle FloatArray methods
	if obj.Type() == object.FLOAT_ARRAY_OBJ {
		return checkResult(callFloatArrayMethod(obj.(*object.FloatArray), method, args))
	}

	// Handle Instance method calls
	if obj.Type() == object.INSTANCE_OBJ {
		return callInstanceMethod(ctx, obj.(*object.Instance), method, args, keywords, env)
	}

	// Handle Class method calls (e.g. Math.square(4) for staticmethods)
	if obj.Type() == object.CLASS_OBJ {
		cl := obj.(*object.Class)
		if fn, ok := cl.LookupMember(method); ok {
			if sm, ok := fn.(*object.StaticMethod); ok {
				return applyFunctionWithContext(ctx, sm.Fn, args, keywords, env)
			}
			if cm, ok := fn.(*object.ClassMethod); ok {
				newArgs := prependSelf(cl, args)
				return applyFunctionWithContext(ctx, cm.Fn, newArgs, keywords, env)
			}
			return applyFunctionWithContext(ctx, fn, args, keywords, env)
		}
		return attributeError(cl, method)
	}

	// Handle Super method calls
	if obj.Type() == object.SUPER_OBJ {
		return callSuperMethod(ctx, obj.(*object.Super), method, args, keywords, env)
	}

	// Handle Builtin with Attributes (like Promise objects from async library)
	if obj.Type() == object.BUILTIN_OBJ {
		if builtin, ok := obj.(*object.Builtin); ok && builtin.Attributes != nil {
			if attr, exists := builtin.Attributes[method]; exists {
				return applyFunctionWithContext(ctx, attr, args, keywords, env)
			}
		}
		// A type's dunder used unbound: int.__add__(1, 2), object.__repr__(x).
		if m := typeDunderMethod(obj.(*object.Builtin), method); m != nil {
			return applyFunctionWithContext(ctx, m, args, keywords, env)
		}
	}

	// Default to string methods if object is a string
	if obj.Type() == object.STRING_OBJ {
		return checkResult(callStringMethod(ctx, obj.(*object.String), method, args, keywords, env))
	}

	// Bytes methods
	if obj.Type() == object.BYTES_OBJ {
		return checkResult(callBytesMethod(ctx, obj.(*object.Bytes), method, args, keywords, env))
	}

	// range objects: index and count
	if it, ok := obj.(*object.Iterator); ok && (method == "index" || method == "count") {
		if _, _, _, isRange := it.RangeObject(); isRange {
			return applyFunctionWithContext(ctx, rangeMethod(it, method), args, keywords, env)
		}
	}
	// A callable attribute of a function: f.__wrapped__(x)
	if t := obj.Type(); t == object.FUNCTION_OBJ || t == object.LAMBDA_OBJ {
		if attr := functionAttribute(ctx, obj, method); !propagates(attr) {
			return applyFunctionWithContext(ctx, attr, args, keywords, env)
		}
	}
	// bool is an int: True.bit_length(), True.to_bytes(1, "big").
	if b, ok := obj.(*object.Boolean); ok {
		return callIntegerMethod(ctx, b, object.NewInteger(boolToInt64(b.BoolValue())), method, args, keywords)
	}

	return missingBuiltinMethod(ctx, obj, method, args, keywords)
}

func callSuperMethod(ctx context.Context, super *object.Super, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	if super.Class.BaseClass != nil {
		if fn, ok := super.Class.BaseClass.LookupMember(method); ok {
			// A static method takes no receiver and a class method takes the
			// instance's class, as when either is called on the instance.
			switch m := fn.(type) {
			case *object.StaticMethod:
				return applyFunctionWithContext(ctx, m.Fn, args, keywords, env)
			case *object.ClassMethod:
				owner := super.Owner
				if super.Instance != nil {
					owner = super.Instance.Class
				}
				return applyFunctionWithContext(ctx, m.Fn, prependSelf(owner, args), keywords, env)
			}
			if super.Instance == nil {
				// super() in a class method: __init_subclass__ is an implicit
				// class method; anything else is reached unbound, as in Python.
				if method == "__init_subclass__" {
					return applyFunctionWithContext(ctx, fn, prependSelf(super.Owner, args), keywords, env)
				}
				return applyFunctionWithContext(ctx, fn, args, keywords, env)
			}
			// Bind 'self' for all other callable types (Function, Builtin, LambdaFunction, etc.)
			newArgs := prependSelf(super.Instance, args)
			return applyFunctionWithContext(ctx, fn, newArgs, keywords, env)
		}
	}

	if super.Instance == nil {
		// object.__init_subclass__ takes no arguments and does nothing.
		if method == "__init_subclass__" {
			if len(args) > 0 || keywords.Len() > 0 {
				return errors.NewTypeErrorTagged("%s.__init_subclass__() takes no keyword arguments", super.Owner.Name)
			}
			return NULL
		}
		return attributeError(super, method)
	}
	if res := callObjectDefault(super.Instance, method, args, keywords); res != nil {
		return res
	}
	return attributeError(super, method)
}

// callObjectDefault supplies Python's `object` base-class methods for a
// super() call that no user base class handles: super().__init__() in a class
// whose base defines no __init__, and super().__repr__/__str__/__eq__/__ne__.
// Returns nil when method is not one of them.
func callObjectDefault(self object.Object, method string, args []object.Object, keywords object.Kwargs) object.Object {
	switch method {
	case "__init__":
		// A class deriving directly from a built-in exception has that
		// exception's __init__ as its base: it keeps the arguments as e.args.
		if inst, ok := self.(*object.Instance); ok && inst.Class != nil && inst.Class.ExceptionBase != "" {
			if keywords.Len() > 0 {
				return errors.NewTypeErrorTagged("%s() takes no keyword arguments", inst.Class.ExceptionBase)
			}
			inst.SetField("args", &object.Tuple{Elements: append([]object.Object{}, args...)})
			return NULL
		}
		// object.__init__ takes only self; extra arguments are a TypeError.
		if len(args) > 0 || keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("object.__init__() takes exactly one argument (the instance to initialize)")
		}
		return NULL
	case "__setattr__":
		// object.__setattr__: store the attribute directly.
		inst, ok := self.(*object.Instance)
		if !ok || len(args) != 2 {
			return errors.NewTypeErrorTagged("__setattr__() takes a name and a value")
		}
		name, ok := args[0].(*object.String)
		if !ok {
			return errors.NewTypeErrorTagged("attribute name must be string, not '%s'", getTypeName(args[0]))
		}
		inst.SetField(name.StringValue(), args[1])
		inst.InvalidateBoundMethod(name.StringValue())
		return NULL
	case "__repr__", "__str__":
		return object.NewString(self.Inspect())
	case "__eq__", "__ne__":
		if len(args) != 1 {
			return errors.NewTypeErrorTagged("expected 1 argument, got %d", len(args))
		}
		same := args[0] == self
		if method == "__ne__" {
			same = !same
		}
		return nativeBoolToBooleanObject(same)
	}
	return nil
}

// prependSelf returns args with self inserted at the front.
//
// It allocates: the result is handed to applyFunction, which passes it on, so a
// local buffer would escape anyway — and sizing it to the argument count beats
// rounding every call up to a fixed buffer. Hot instance method calls avoid this
// entirely via tryEvalInstanceMethodFast.
func prependSelf(self object.Object, args []object.Object) []object.Object {
	newArgs := make([]object.Object, len(args)+1)
	newArgs[0] = self
	copy(newArgs[1:], args)
	return newArgs
}

func callInstanceMethod(ctx context.Context, instance *object.Instance, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	// First check if it's an instance field (which might be a callable)
	if val, ok := instance.GetField(method); ok {
		// If it's callable, call it without prepending self
		switch fn := val.(type) {
		case *object.Function, *object.LambdaFunction, *object.Builtin, *object.BoundMethod:
			return applyFunctionWithContext(ctx, fn, args, keywords, env)
		}
		return notCallableError(val)
	}

	if fn, ok := instance.Class.LookupMember(method); ok {
		// StaticMethod: call without self
		if sm, ok := fn.(*object.StaticMethod); ok {
			return applyFunctionWithContext(ctx, sm.Fn, args, keywords, env)
		}
		// ClassMethod: call with class as first arg
		if cm, ok := fn.(*object.ClassMethod); ok {
			newArgs := prependSelf(instance.Class, args)
			return applyFunctionWithContext(ctx, cm.Fn, newArgs, keywords, env)
		}
		// Property: calling a property raises an error (not callable)
		if _, ok := fn.(*object.Property); ok {
			return errors.NewTypeErrorTagged("'property' object is not callable")
		}
		// Bind 'self'
		newArgs := prependSelf(instance, args)
		return applyFunctionWithContext(ctx, fn, newArgs, keywords, env)
	}

	if m := boundObjectDunder(instance, method); m != nil {
		return applyFunctionWithContext(ctx, m, args, keywords, env)
	}
	// As in Python, __getattr__ supplies attributes normal lookup misses.
	if getattr, ok := instance.Class.LookupMember("__getattr__"); ok {
		attr := applyFunctionWithContext(ctx, getattr, []object.Object{instance, object.NewString(method)}, object.Kwargs{}, env)
		if propagates(attr) {
			return attr
		}
		return applyFunctionWithContext(ctx, attr, args, keywords, env)
	}
	// An IntEnum or StrEnum member has its value's methods (T.X.upper()).
	if v, ok := valueMember(instance); ok {
		if attr := evalIndexExpression(ctx, v, object.NewString(method), true); !isAttributeError(attr) {
			if propagates(attr) {
				return attr
			}
			return applyFunctionWithContext(ctx, attr, args, keywords, env)
		}
	}
	return attributeError(instance, method)
}

func callDictMethod(ctx context.Context, dict *object.Dict, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	// First check for library methods (callable functions stored in dict)
	// This takes priority over dict instance methods like get, pop, etc.
	if pair, ok := dict.GetByString(method); ok {
		switch fn := pair.Value.(type) {
		case *object.Builtin:
			ctxWithEnv := SetEnvInContext(ctx, env)
			return checkResult(fn.Fn(ctxWithEnv, keywords, args...))
		case *object.Function:
			return applyFunctionWithContext(ctx, fn, args, keywords, env)
		case *object.LambdaFunction:
			return applyFunctionWithContext(ctx, fn, args, keywords, env)
		case *object.Class:
			return applyFunctionWithContext(ctx, fn, args, keywords, env)
		}
		// If it's not a callable, fall through to dict instance methods
		if dict.Module != "" {
			// Documented Scriptling convenience: a module constant called
			// with no arguments returns itself (os.environ()).
			if len(args) == 0 && keywords.Len() == 0 {
				return pair.Value
			}
			return notCallableError(pair.Value)
		}
	}
	// A module has only its members: math.keys() is an AttributeError.
	if dict.Module != "" {
		return attributeError(dict, method)
	}

	if keywords.Len() > 0 {
		if err := checkMethodKeywords(dict, method, keywords); err != nil {
			return err
		}
	}

	// Check for dict instance methods
	switch method {
	case "keys":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("keys() does not accept keyword arguments")
		}
		if builtin, ok := builtins["keys"]; ok {
			ctxWithEnv := SetEnvInContext(ctx, env)
			return builtin.Fn(ctxWithEnv, object.NewKwargs(nil), dict)
		}
	case "values":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("values() does not accept keyword arguments")
		}
		if builtin, ok := builtins["values"]; ok {
			ctxWithEnv := SetEnvInContext(ctx, env)
			return builtin.Fn(ctxWithEnv, object.NewKwargs(nil), dict)
		}
	case "items":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("items() does not accept keyword arguments")
		}
		if builtin, ok := builtins["items"]; ok {
			ctxWithEnv := SetEnvInContext(ctx, env)
			return builtin.Fn(ctxWithEnv, object.NewKwargs(nil), dict)
		}
	case "get":
		if len(args) < 1 || len(args) > 2 {
			return errors.NewTypeErrorTagged("get() takes 1-2 arguments (%d given)", len(args))
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("get() does not accept keyword arguments")
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		if pair, ok := dict.Lookup(key); ok {
			return pair.Value
		}
		if len(args) == 2 {
			return args[1]
		}
		return NULL
	case "pop":
		if len(args) < 1 || len(args) > 2 {
			return errors.NewTypeErrorTagged("pop() takes 1-2 arguments (%d given)", len(args))
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("pop() does not accept keyword arguments")
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		if pair, ok := dict.Lookup(key); ok {
			dict.Delete(key)
			return pair.Value
		}
		if len(args) == 2 {
			return args[1]
		}
		// Python raises KeyError(key); its message is the key's repr.
		rendered, rerr := renderConvertedValue(ctx, args[0], "r", env)
		if rerr != nil {
			return rerr
		}
		return object.NewKeyError(args[0], rendered)
	case "update":
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("update() takes at most 1 argument (%d given)", len(args))
		}
		// The positional argument (another dict or an iterable of pairs)
		// first, then the keywords, which win, as in Python.
		if len(args) == 1 {
			switch other := object.UnwrapBuiltin(args[0]).(type) {
			case *object.Dict:
				if errObj := checkDictMerge(dict, other); errObj != nil {
					return errObj
				}
				dict.StoreFrom(other)
			default:
				// Any other iterable of pairs: a list, a generator, ...
				elems, ok, rerr := iterableToSliceChecked(ctx, other, env)
				if rerr != nil {
					return rerr
				}
				if !ok {
					return errors.NewTypeErrorTagged("'%s' object is not iterable", getTypeName(other))
				}
				if errObj := storeDictPairs(ctx, dict, elems, env); errObj != nil {
					return errObj
				}
			}
		}
		for k, v := range keywords.All() {
			dict.SetByString(k, v)
		}
		return NULL
	case "clear":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("clear() does not accept keyword arguments")
		}
		dict.Clear()
		return NULL
	case "copy":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("copy() does not accept keyword arguments")
		}
		copied := object.NewDictSized(dict.Len())
		copied.SetFactory(dict.Factory())
		copied.SetOrdered(dict.IsOrderedDict())
		copied.StoreFrom(dict)
		return copied
	case "setdefault":
		if len(args) < 1 || len(args) > 2 {
			return errors.NewTypeErrorTagged("setdefault() takes 1-2 arguments (%d given)", len(args))
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("setdefault() does not accept keyword arguments")
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		if pair, ok := dict.Lookup(key); ok {
			return pair.Value
		}
		var defaultVal object.Object = NULL
		if len(args) == 2 {
			defaultVal = args[1]
		}
		if errObj := checkDictGrowth(dict, key); errObj != nil {
			return errObj
		}
		dict.Store(key, args[0], defaultVal)
		return defaultVal
	case "popitem":
		// popitem(last=True): the newest pair, or the oldest with last=False
		// (OrderedDict.popitem).
		last, lerr := dictLastArg(args, keywords, 0, "popitem")
		if lerr != nil {
			return lerr
		}
		var canonical string
		var pair object.DictPair
		var ok bool
		if last {
			canonical, pair, ok = dict.LastInserted()
		} else {
			canonical, pair, ok = dict.FirstInserted()
		}
		if ok {
			dict.Delete(canonical)
			return &object.Tuple{Elements: []object.Object{pair.Key, pair.Value}}
		}
		return object.NewKeyError(object.NewString("popitem(): dictionary is empty"), "'popitem(): dictionary is empty'")
	case "move_to_end":
		// move_to_end(key, last=True): reposition an existing key at the end,
		// or the front with last=False (OrderedDict.move_to_end).
		if len(args) < 1 || len(args) > 2 {
			return errors.NewTypeErrorTagged("move_to_end() takes 1-2 arguments (%d given)", len(args))
		}
		last, lerr := dictLastArg(args, keywords, 1, "move_to_end")
		if lerr != nil {
			return lerr
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		if !dict.MoveToEnd(key, last) {
			rendered, rerr := renderConvertedValue(ctx, args[0], "r", env)
			if rerr != nil {
				return rerr
			}
			return object.NewKeyError(args[0], rendered)
		}
		return NULL
	case "fromkeys":
		// dict.fromkeys(iterable[, value]) - create new dict with keys from iterable
		if len(args) < 1 || len(args) > 2 {
			return errors.NewTypeErrorTagged("fromkeys() takes 1-2 arguments (%d given)", len(args))
		}
		if keywords.Len() > 0 {
			return errors.NewTypeErrorTagged("fromkeys() does not accept keyword arguments")
		}
		var defaultVal object.Object = NULL
		if len(args) == 2 {
			defaultVal = args[1]
		}
		newDict := object.NewDict()
		switch iter := args[0].(type) {
		case *object.List:
			for _, elem := range iter.Elements {
				key, rerr := evalHashKeyChecked(ctx, elem)
				if rerr != nil {
					return rerr
				}
				newDict.Store(key, elem, defaultVal)
			}
		case *object.Tuple:
			for _, elem := range iter.Elements {
				key, rerr := evalHashKeyChecked(ctx, elem)
				if rerr != nil {
					return rerr
				}
				newDict.Store(key, elem, defaultVal)
			}
		case *object.String:
			for _, ch := range iter.StringValue() {
				s := string(ch)
				key := object.DictKey(object.NewString(s))
				newDict.Store(key, object.NewString(s), defaultVal)
			}
		default:
			return errors.NewTypeError("iterable (LIST, TUPLE, STRING)", args[0].Type().String())
		}
		return newDict
	}

	// Check for non-callable dict values (for accessing dict attributes)
	dictKey := object.DictKey(object.NewString(method))
	if pair, ok := dict.Lookup(dictKey); ok {
		// If it's not a callable, just return the value
		if len(args) == 0 && keywords.Len() == 0 {
			return pair.Value
		}
		return notCallableError(pair.Value)
	}
	return missingBuiltinMethod(ctx, dict, method, args, keywords)
}

func callListMethod(ctx context.Context, list *object.List, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	switch method {
	case "append":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		if errObj := appendElement(&list.Elements, args[0]); errObj != nil {
			return errObj
		}
		return NULL
	case "extend":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		if inst, isInst := args[0].(*object.Instance); isInst {
			elems, ok, rerr := iterableToSliceChecked(ctx, inst, env)
			if rerr != nil {
				return rerr
			}
			if !ok {
				return errors.NewTypeError("iterable", inst.Type().String())
			}
			grown, errObj := appendElements(list.Elements, elems...)
			if errObj != nil {
				return errObj
			}
			list.Elements = grown
			return NULL
		}
		elements, err := args[0].AsList()
		if err != nil {
			// Any other iterable: a str extends by its characters.
			elems, ok, rerr := iterableToSliceChecked(ctx, args[0], env)
			if rerr != nil {
				return rerr
			}
			if !ok {
				return errors.ParameterError("iterable", err)
			}
			elements = elems
		}
		grown, errObj := appendElements(list.Elements, elements...)
		if errObj != nil {
			return errObj
		}
		list.Elements = grown
		return NULL
	case "index":
		if len(args) < 1 || len(args) > 3 {
			return errors.NewTypeErrorTagged("index() takes 1-3 arguments (%d given)", len(args))
		}
		value := args[0]
		start := 0
		end := len(list.Elements)
		if len(args) >= 2 {
			s, errObj := args[1].AsInt()
			if errObj != nil {
				return errors.ParameterError("start", errObj)
			}
			start = int(s)
			if start < 0 {
				start = len(list.Elements) + start
				if start < 0 {
					start = 0
				}
			}
		}
		if len(args) == 3 {
			e, errObj := args[2].AsInt()
			if errObj != nil {
				return errors.ParameterError("end", errObj)
			}
			end = int(e)
			if end < 0 {
				end = len(list.Elements) + end
			}
		}
		if start > len(list.Elements) {
			start = len(list.Elements)
		}
		if end > len(list.Elements) {
			end = len(list.Elements)
		}
		for i := start; i < end; i++ {
			eq, rerr := searchEqual(ctx, list.Elements[i], value, env)
			if rerr != nil {
				return rerr
			}
			if eq {
				return object.NewInteger(int64(i))
			}
		}
		return errors.NewValueError("list.index(x): x not in list")
	case "count":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		value := args[0]
		count := int64(0)
		for _, elem := range list.Elements {
			eq, rerr := searchEqual(ctx, elem, value, env)
			if rerr != nil {
				return rerr
			}
			if eq {
				count++
			}
		}
		return object.NewInteger(count)
	case "pop":
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("pop() takes at most 1 argument (%d given)", len(args))
		}
		if len(list.Elements) == 0 {
			return &object.Exception{Message: "pop from empty list", ExceptionType: object.ExceptionTypeIndexError, Raised: true}
		}
		idx := len(list.Elements) - 1
		if len(args) == 1 {
			i, errObj := args[0].AsInt()
			if errObj != nil {
				return errors.ParameterError("index", errObj)
			}
			idx = int(i)
			if idx < 0 {
				idx = len(list.Elements) + idx
			}
			if idx < 0 || idx >= len(list.Elements) {
				return &object.Exception{Message: "pop index out of range", ExceptionType: object.ExceptionTypeIndexError, Raised: true}
			}
		}
		result := list.Elements[idx]
		list.Elements = append(list.Elements[:idx], list.Elements[idx+1:]...)
		return result
	case "insert":
		if err := errors.ExactArgs(args, 2); err != nil {
			return err
		}
		idx, errObj := args[0].AsInt()
		if errObj != nil {
			return errors.ParameterError("index", errObj)
		}
		i := int(idx)
		if i < 0 {
			// Python behavior: negative index inserts at len + i (e.g., -1 inserts before last element)
			i = len(list.Elements) + i
			if i < 0 {
				i = 0
			}
		}
		if i > len(list.Elements) {
			i = len(list.Elements)
		}
		// Optimized insert: avoid intermediate slice allocation
		if errObj := appendElement(&list.Elements, nil); errObj != nil {
			return errObj
		}
		copy(list.Elements[i+1:], list.Elements[i:])
		list.Elements[i] = args[1]
		return NULL
	case "remove":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		value := args[0]
		for i, elem := range list.Elements {
			eq, rerr := searchEqual(ctx, elem, value, env)
			if rerr != nil {
				return rerr
			}
			if eq {
				list.Elements = append(list.Elements[:i], list.Elements[i+1:]...)
				return NULL
			}
		}
		return errors.NewValueError("list.remove(x): x not in list")
	case "clear":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		list.Elements = []object.Object{}
		return NULL
	case "copy":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		elements := make([]object.Object, len(list.Elements))
		object.TrackSlice(elements)
		copy(elements, list.Elements)
		return &object.List{Elements: elements}
	case "reverse":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		for i, j := 0, len(list.Elements)-1; i < j; i, j = i+1, j-1 {
			list.Elements[i], list.Elements[j] = list.Elements[j], list.Elements[i]
		}
		return NULL
	case "sort":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		// Check for key and reverse kwargs
		var keyFunc object.Object
		reverse := false
		if keywords.Len() > 0 {
			if kf, ok := keywords.Lookup("key"); ok && kf.Type() != object.NULL_OBJ {
				if !isCallableObject(kf) {
					return notCallableError(kf)
				}
				keyFunc = kf // key=None means no key function
			}
			if rev, ok := keywords.Lookup("reverse"); ok {
				if b, err := rev.AsBool(); err == nil {
					reverse = b
				}
			}
		}
		// Sort in place using Go's efficient sort (O(n log n))
		n := len(list.Elements)
		if n > 1 {
			// Pre-compute keys if key function is provided
			var keys []object.Object
			if keyFunc != nil {
				keys = make([]object.Object, n)
				var callArg [1]object.Object // reused: a callee never keeps its args slice
				for i, elem := range list.Elements {
					callArg[0] = elem
					key := applyFunctionWithContext(ctx, keyFunc, callArg[:], object.Kwargs{}, env)
					if object.IsError(key) {
						return key
					}
					keys[i] = key
				}
			}
			// Create index array to track original positions
			indices := make([]int, n)
			for i := range indices {
				indices[i] = i
			}
			// Sort indices with the same comparator sorted() uses: numbers
			// order together, strings lexicographically, tuples/lists
			// element-wise, instances through their dunders, and anything
			// incomparable is an error rather than a silent no-op (which is
			// what compareObjects' 0-for-incomparable would do here).
			var sortErr object.Object
			// A comparison that raised ends the sort: later ones are skipped.
			// Cancellation is checked as for sorted(): in script calls and
			// nested walks, not per comparison.
			sortBudget := cmpBudget{ctx: ctx}
			sort.SliceStable(indices, func(i, j int) bool {
				if sortErr != nil {
					return false
				}
				var left, right object.Object
				if keys != nil {
					left, right = keys[indices[i]], keys[indices[j]]
				} else {
					left, right = list.Elements[indices[i]], list.Elements[indices[j]]
				}
				cmp, cerr := compareForSortDepth(ctx, left, right, env, 0, &sortBudget)
				if cerr != nil {
					sortErr = cerr
					return false
				}
				if reverse {
					return cmp > 0
				}
				return cmp < 0
			})
			if sortErr != nil {
				return sortErr
			}
			// Reorder elements according to sorted indices
			newElements := make([]object.Object, n)
			for i, idx := range indices {
				newElements[i] = list.Elements[idx]
			}
			copy(list.Elements, newElements)
		}
		return NULL
	default:
		return missingBuiltinMethod(ctx, list, method, args, keywords)
	}
}

// callBytesMethod handles method dispatch on Bytes values. The method set is
// intentionally minimal — decode/hex/base64 cover the round-trips users
// actually need in glue scripts.
func callBytesMethod(ctx context.Context, b *object.Bytes, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	if keywords.Len() > 0 && (method == "split" || method == "rsplit") {
		var errObj object.Object
		if args, errObj = splitKeywordArgs(method, args, keywords); errObj != nil {
			return errObj
		}
	}
	switch method {
	case "join":
		// b"-".join([b"a", b"b"]): concatenate an iterable of bytes.
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		elements, ok, rerr := iterableToSliceChecked(ctx, args[0], env)
		if rerr != nil {
			return rerr
		}
		if !ok {
			return errors.NewTypeError("iterable of bytes", args[0].Type().String())
		}
		total := len(b.BytesValue()) * max(0, len(elements)-1)
		for _, elem := range elements {
			bb, isBytes := elem.(*object.Bytes)
			if !isBytes {
				return errors.NewTypeErrorTagged("sequence item: expected bytes, got %s", elem.Type().String())
			}
			total += len(bb.BytesValue())
		}
		if errObj := checkSize("joined bytes", int64(total)); errObj != nil {
			return errObj
		}
		out := make([]byte, 0, total)
		sep := b.BytesValue()
		for i, elem := range elements {
			if i > 0 {
				out = append(out, sep...)
			}
			out = append(out, elem.(*object.Bytes).BytesValue()...)
		}
		return object.NewBytes(out)
	case "split", "rsplit":
		// Python bytes.split(sep=None, maxsplit=-1): runs of ASCII whitespace
		// when there is no separator, else separator occurrences. rsplit
		// counts maxsplit from the right.
		data := b.BytesValue()
		sep, whitespace, maxSplit, errObj := bytesSplitArgs(method, args, len(data))
		if errObj != nil {
			return errObj
		}
		limitParts := func(n int) int {
			if maxSplit >= 0 {
				return min(n, int(maxSplit)+1)
			}
			return n
		}
		var parts [][]byte
		if whitespace {
			if errObj := checkBytesSplit(len(data), int64(limitParts(len(data)/2+1)), func() int { return limitParts(countBytesFields(data)) }); errObj != nil {
				return errObj
			}
			switch {
			case maxSplit < 0:
				parts = bytesFields(data)
			case method == "split":
				parts = stringsToBytes(whitespaceSplit(string(data), maxSplit, isBytesSpace))
			default:
				parts = stringsToBytes(rsplitFields(string(data), maxSplit, isBytesSpace))
			}
		} else {
			if errObj := checkBytesSplit(len(data), int64(limitParts(len(data)/len(sep)+1)), func() int { return limitParts(bytes.Count(data, sep) + 1) }); errObj != nil {
				return errObj
			}
			switch {
			case maxSplit < 0:
				parts = bytes.Split(data, sep)
			case method == "split":
				parts = bytes.SplitN(data, sep, int(maxSplit)+1)
			default:
				parts = stringsToBytes(rsplitSep(string(data), string(sep), maxSplit))
			}
		}
		elems := make([]object.Object, len(parts))
		object.TrackSlice(elems)
		for i, p := range parts {
			elems[i] = object.NewBytes(p)
		}
		return &object.List{Elements: elems}
	case "decode":
		// Python signature: decode(encoding="utf-8", errors="strict"),
		// positional or keyword.
		if keywords.Len() > 0 && len(args) > 0 {
			if _, errObj := foldKeywords("decode", args, keywords, codecParams, nil); errObj != nil {
				return errObj
			}
		}
		if len(args) > 2 {
			return errors.NewTypeErrorTagged("decode() takes at most 2 arguments (%d given)", len(args))
		}
		encoding := "utf-8"
		errorsMode := "strict"
		if len(args) >= 1 {
			s, err := args[0].AsString()
			if err != nil {
				return err
			}
			encoding = s
		} else if keywords.Len() > 0 {
			if encObj, ok := keywords.Lookup("encoding"); ok {
				s, err := encObj.AsString()
				if err != nil {
					return err
				}
				encoding = s
			}
		}
		if len(args) >= 2 {
			s, err := args[1].AsString()
			if err != nil {
				return err
			}
			errorsMode = s
		} else if keywords.Len() > 0 {
			if errObj, ok := keywords.Lookup("errors"); ok {
				s, err := errObj.AsString()
				if err != nil {
					return err
				}
				errorsMode = s
			}
		}
		if errorsMode != "strict" && errorsMode != "ignore" && errorsMode != "replace" {
			return errors.NewLookupError("decode: unknown error handler %q (use strict, ignore or replace)", errorsMode)
		}
		decoded, errObj := decodeBytes(b.BytesValue(), encoding, errorsMode)
		if errObj != nil {
			return errObj
		}
		return object.NewString(decoded)
	case "hex":
		if len(args) > 0 || keywords.Len() > 0 {
			return bytesHex(b.BytesValue(), args, keywords)
		}
		if errObj := checkSize("hex string", int64(len(b.BytesValue()))*2); errObj != nil {
			return errObj
		}
		return object.NewString(hex.EncodeToString(b.BytesValue()))
	case "splitlines":
		keepends := false
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("splitlines() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			keepends = isTruthy(args[0])
		} else if kw, ok := keywords.Lookup("keepends"); ok {
			keepends = isTruthy(kw)
		}
		return bytesSplitlines(b.BytesValue(), keepends)
	case "translate":
		return bytesTranslate(b.BytesValue(), args, keywords)
	case "maketrans":
		return bytesMaketrans(args)
	case "base64":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if errObj := checkSize("Base64 string", int64(base64.StdEncoding.EncodedLen(len(b.BytesValue())))); errObj != nil {
			return errObj
		}
		return object.NewString(base64.StdEncoding.EncodeToString(b.BytesValue()))
	case "length":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return object.NewInteger(int64(b.Len()))
	}
	if bytesViaStrMethods[method] {
		return callBytesViaStr(ctx, b, method, args, keywords, env)
	}
	return missingBuiltinMethod(ctx, b, method, args, keywords)
}

// bytesSplitArgs parses the (sep, maxsplit) arguments of bytes.split and
// rsplit the way splitArgs does for str.
func bytesSplitArgs(method string, args []object.Object, length int) (sep []byte, whitespace bool, maxsplit int64, errObj object.Object) {
	if len(args) > 2 {
		return nil, false, 0, errors.NewTypeErrorTagged("%s() takes at most 2 arguments (%d given)", method, len(args))
	}
	maxsplit = -1
	if len(args) == 2 {
		n, e := indexArg("maxsplit", args[1])
		if e != nil {
			return nil, false, 0, e
		}
		maxsplit = clampMaxsplit(n, length)
	}
	if len(args) == 0 || args[0].Type() == object.NULL_OBJ {
		return nil, true, maxsplit, nil
	}
	sepObj, ok := args[0].(*object.Bytes)
	if !ok {
		return nil, false, 0, errors.NewTypeErrorTagged("a bytes-like object is required, not '%s'", object.PythonTypeName(args[0]))
	}
	if len(sepObj.BytesValue()) == 0 {
		return nil, false, 0, errors.NewValueError("empty separator")
	}
	return sepObj.BytesValue(), false, maxsplit, nil
}

// stringsToBytes converts each part to a byte slice.
func stringsToBytes(parts []string) [][]byte {
	out := make([][]byte, len(parts))
	for i, p := range parts {
		out[i] = []byte(p)
	}
	return out
}

// splitKeywordArgs folds the sep= and maxsplit= keywords of split and rsplit
// into positional arguments (sep, maxsplit), so s.split(",", maxsplit=1) is
// s.split(",", 1). Any other keyword, or one that repeats a positional
// argument, is a TypeError.
func splitKeywordArgs(method string, args []object.Object, keywords object.Kwargs) ([]object.Object, object.Object) {
	out := []object.Object{NULL, object.NewInteger(-1)}
	n := copy(out, args)
	if len(args) > 2 {
		return args, nil // the method reports the arity error
	}
	for name, val := range keywords.All() {
		idx := 0
		switch name {
		case "sep":
		case "maxsplit":
			idx = 1
		default:
			return nil, errors.NewTypeErrorTagged("%s() got an unexpected keyword argument '%s'", method, name)
		}
		if idx < n {
			return nil, errors.NewTypeErrorTagged("%s() got multiple values for argument '%s'", method, name)
		}
		out[idx] = val
	}
	return out, nil
}

// indexArg reads an integer argument the way Python's __index__ does: an int
// or a bool. Anything else, a float included, is a TypeError naming param.
func indexArg(param string, obj object.Object) (int64, object.Object) {
	switch v := obj.(type) {
	case *object.Integer:
		return v.AsInt()
	case *object.Boolean:
		return boolToInt64(v.BoolValue()), nil
	}
	return 0, errors.NewTypeErrorTagged("%s: '%s' object cannot be interpreted as an integer", param, object.PythonTypeName(obj))
}

// strArg reads a str argument; anything else is a TypeError naming param.
func strArg(param string, obj object.Object) (string, object.Object) {
	if s, ok := obj.(*object.String); ok {
		return s.StringValue(), nil
	}
	return "", errors.NewTypeErrorTagged("%s: must be str, not %s", param, object.PythonTypeName(obj))
}

// runeByteOffset returns the byte offset in s of the character at index i,
// or len(s) when s has i characters or fewer.
func runeByteOffset(s string, i int) int {
	for off := range s {
		if i == 0 {
			return off
		}
		i--
	}
	return len(s)
}

// charIndex converts a byte offset into s to a character index.
func charIndex(s string, off int, ascii bool) int {
	if ascii {
		return off
	}
	return utf8.RuneCountInString(s[:off])
}

// stringWindow reads the optional start and end arguments (args[i] and
// args[i+1], None meaning not given) of a str method that searches s[start:end].
// They are character positions adjusted like slice indices, except that start
// is not capped at the length. It returns the window as byte offsets into s,
// with start > end when the window is empty, and whether s is ASCII, in which
// case byte offsets are character positions.
func stringWindow(s string, args []object.Object, i int) (start, end int, ascii bool, errObj object.Object) {
	ascii = isASCII(s)
	n := len(s)
	if !ascii {
		n = utf8.RuneCountInString(s)
	}
	end = n
	if len(args) > i && args[i].Type() != object.NULL_OBJ {
		v, e := indexArg("start", args[i])
		if e != nil {
			return 0, 0, ascii, e
		}
		start = int(v)
		if start < 0 {
			start = max(n+start, 0)
		}
	}
	if len(args) > i+1 && args[i+1].Type() != object.NULL_OBJ {
		v, e := indexArg("end", args[i+1])
		if e != nil {
			return 0, 0, ascii, e
		}
		end = int(v)
		if end < 0 {
			end = max(n+end, 0)
		}
		end = min(end, n)
	}
	if !ascii && start <= end {
		startByte := runeByteOffset(s, start)
		end = startByte + runeByteOffset(s[startByte:], end-start)
		start = startByte
	}
	return start, end, ascii, nil
}

// stringSearchWindow parses the (sub[, start[, end]]) arguments shared by find,
// rfind, index, rindex and count; the window is as stringWindow returns it.
func stringSearchWindow(name, s string, args []object.Object) (sub string, start, end int, ascii bool, errObj object.Object) {
	if len(args) < 1 || len(args) > 3 {
		return "", 0, 0, false, errors.NewTypeErrorTagged("%s() takes 1-3 arguments (%d given)", name, len(args))
	}
	sub, errObj = strArg("sub", args[0])
	if errObj != nil {
		return "", 0, 0, false, errObj
	}
	start, end, ascii, errObj = stringWindow(s, args, 1)
	return sub, start, end, ascii, errObj
}

// stringPadArgs parses the (width[, fillchar]) arguments shared by ljust, rjust
// and center. It returns the width and number of fill characters to add, both
// in characters, and the fill character, or a non-nil early result (the string
// itself when it is already wide enough, or an error).
func stringPadArgs(name string, str *object.String, args []object.Object) (w, pad int, fillChar string, early object.Object) {
	if len(args) < 1 || len(args) > 2 {
		return 0, 0, "", errors.NewTypeErrorTagged("%s() takes 1-2 arguments (%d given)", name, len(args))
	}
	width, errObj := indexArg("width", args[0])
	if errObj != nil {
		return 0, 0, "", errObj
	}
	fillChar = " "
	if len(args) == 2 {
		fill, ok := args[1].(*object.String)
		if !ok {
			return 0, 0, "", errors.NewTypeErrorTagged("The fill character must be a unicode character, not %s", object.PythonTypeName(args[1]))
		}
		fillChar = fill.StringValue()
		if len(fillChar) != 1 && utf8.RuneCountInString(fillChar) != 1 {
			return 0, 0, "", errors.NewTypeErrorTagged("The fill character must be exactly one character long")
		}
	}
	s := str.StringValue()
	n := len(s)
	if !isASCII(s) {
		n = utf8.RuneCountInString(s)
	}
	w = int(width)
	if w <= n {
		return 0, 0, "", str
	}
	pad = w - n
	if errObj := checkWidth("padded string", int64(len(s))+int64(pad)*int64(len(fillChar))); errObj != nil {
		return 0, 0, "", errObj
	}
	return w, pad, fillChar, nil
}

// splitArgs parses the (sep, maxsplit) arguments of str.split and rsplit.
// whitespace is true when sep is absent or None; maxsplit is -1 when absent
// and is clamped by clampMaxsplit. An empty separator is a ValueError.
func splitArgs(method string, args []object.Object, length int) (sep string, whitespace bool, maxsplit int64, errObj object.Object) {
	if len(args) > 2 {
		return "", false, 0, errors.NewTypeErrorTagged("%s() takes at most 2 arguments (%d given)", method, len(args))
	}
	maxsplit = -1
	if len(args) == 2 {
		n, e := indexArg("maxsplit", args[1])
		if e != nil {
			return "", false, 0, e
		}
		maxsplit = clampMaxsplit(n, length)
	}
	if len(args) == 0 || args[0].Type() == object.NULL_OBJ {
		return "", true, maxsplit, nil
	}
	s, ok := args[0].(*object.String)
	if !ok {
		return "", false, 0, errors.NewTypeErrorTagged("sep: must be str or None, not %s", object.PythonTypeName(args[0]))
	}
	if s.StringValue() == "" {
		return "", false, 0, errors.NewValueError("empty separator")
	}
	return s.StringValue(), false, maxsplit, nil
}

func callStringMethod(ctx context.Context, str *object.String, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	if keywords.Len() > 0 && (method == "split" || method == "rsplit") {
		var errObj object.Object
		if args, errObj = splitKeywordArgs(method, args, keywords); errObj != nil {
			return errObj
		}
	}
	switch method {
	case "upper":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return object.NewString(fastStringUpper(str.StringValue()))
	case "lower":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return object.NewString(fastStringLower(str.StringValue()))
	case "split", "rsplit":
		// No separator, or an explicit None, splits on whitespace runs.
		// rsplit counts maxsplit from the right, so the leftmost element
		// keeps the un-split remainder.
		s := str.StringValue()
		sep, whitespace, maxsplit, errObj := splitArgs(method, args, len(s))
		if errObj != nil {
			return errObj
		}
		if errObj := checkSplitCount(s, sep, maxsplit); errObj != nil {
			return errObj
		}
		var parts []string
		switch {
		case whitespace && method == "split":
			parts = whitespaceSplit(s, maxsplit, nil)
		case whitespace:
			parts = rsplitFields(s, maxsplit, nil)
		case method == "rsplit":
			parts = rsplitSep(s, sep, maxsplit)
		case maxsplit < 0:
			parts = strings.Split(s, sep)
		default:
			parts = strings.SplitN(s, sep, int(maxsplit+1))
		}
		elements := make([]object.Object, len(parts))
		object.TrackSlice(elements)
		for i, part := range parts {
			elements[i] = object.NewSubstring(part, s)
		}
		return &object.List{Elements: elements}
	case "replace":
		if keywords.Len() > 0 {
			var errObj object.Object
			if args, errObj = foldKeywords("replace", args, keywords, []string{"old", "new", "count"}, nil); errObj != nil {
				return errObj
			}
		}
		if len(args) < 2 || len(args) > 3 {
			return errors.NewTypeErrorTagged("replace() takes 2-3 arguments (%d given)", len(args))
		}
		old, err := args[0].AsString()
		if err != nil {
			return err
		}
		newVal, err := args[1].AsString()
		if err != nil {
			return err
		}
		count := -1
		if len(args) == 3 {
			c, err := args[2].AsInt()
			if err != nil {
				return errors.ParameterError("count", err)
			}
			count = int(c)
		}
		if errObj := checkReplaceSize(str.StringValue(), old, newVal, count); errObj != nil {
			return errObj
		}
		return object.NewString(strings.Replace(str.StringValue(), old, newVal, count))
	case "join":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		// Accept any iterable of strings (list, tuple, set, dict, dict views,
		// string, iterator, class instances with __iter__) — matching Python's
		// str.join. A raise from the iterator protocol propagates.
		elements, ok, rerr := iterableToSliceChecked(ctx, args[0], env)
		if rerr != nil {
			return rerr
		}
		if !ok {
			return errors.NewTypeError("iterable", args[0].Type().String())
		}
		parts := make([]string, len(elements))
		sepLen := int64(len(str.StringValue()))
		var total int64
		for i, elem := range elements {
			// Elements convert with str() semantics: instances dispatch
			// __str__ and exceptions use their message (a raise propagates
			// from renderFormatArg); plain strings are used as-is, as
			// are str enum members (str subclass instances).
			if v, ok := valueMember(elem); ok && v.Type() == object.STRING_OBJ {
				parts[i] = v.(*object.String).StringValue()
			} else if inst, isInst := elem.(*object.Instance); isInst {
				rendered, rerr := strInstanceChecked(ctx, inst, env)
				if rerr != nil {
					return rerr
				}
				parts[i] = rendered
			} else if s, err := elem.AsString(); err == nil {
				parts[i] = s
			} else {
				parts[i] = elem.Inspect()
			}
			// Check the joined length as the parts are rendered, so parts
			// rendered from shared references stop at the limit rather
			// than all being built first.
			total += int64(len(parts[i]))
			if i > 0 {
				total += sepLen
			}
			if !object.AllocWithin(total) {
				if errObj := checkSize("joined string", total); errObj != nil {
					return errObj
				}
			}
		}
		return object.NewString(strings.Join(parts, str.StringValue()))
	case "capitalize":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return str
		}
		return object.NewString(pyCapitalize(str.StringValue()))
	case "title":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return object.NewString(pyTitle(str.StringValue()))
	case "strip":
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("strip() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			chars, errObj := args[0].AsString()
			if errObj != nil {
				return errors.ParameterError("chars", errObj)
			}
			return object.NewSubstring(strings.Trim(str.StringValue(), chars), str.StringValue())
		}
		return object.NewSubstring(strings.TrimSpace(str.StringValue()), str.StringValue())
	case "lstrip":
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("lstrip() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			chars, errObj := args[0].AsString()
			if errObj != nil {
				return errors.ParameterError("chars", errObj)
			}
			return object.NewSubstring(strings.TrimLeft(str.StringValue(), chars), str.StringValue())
		}
		return object.NewSubstring(strings.TrimLeft(str.StringValue(), " \t\n\r\v\f"), str.StringValue())
	case "rstrip":
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("rstrip() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			chars, errObj := args[0].AsString()
			if errObj != nil {
				return errors.ParameterError("chars", errObj)
			}
			return object.NewSubstring(strings.TrimRight(str.StringValue(), chars), str.StringValue())
		}
		return object.NewSubstring(strings.TrimRight(str.StringValue(), " \t\n\r\v\f"), str.StringValue())
	case "startswith", "endswith":
		if len(args) < 1 || len(args) > 3 {
			return errors.NewTypeErrorTagged("%s() takes 1-3 arguments (%d given)", method, len(args))
		}
		atStart := method == "startswith"
		if _, isTuple := args[0].(*object.Tuple); !isTuple {
			if _, errObj := args[0].AsString(); errObj != nil {
				return errors.NewTypeErrorTagged("%s first arg must be str or a tuple of str, not %s", method, object.PythonTypeName(args[0]))
			}
		}
		s := str.StringValue()
		if len(args) > 1 {
			start, end, _, errObj := stringWindow(s, args, 1)
			if errObj != nil {
				return errObj
			}
			if start > end {
				return FALSE
			}
			s = s[start:end]
		}
		check := func(prefix string) bool {
			if atStart {
				return strings.HasPrefix(s, prefix)
			}
			return strings.HasSuffix(s, prefix)
		}
		switch prefixes := args[0].(type) {
		case *object.String:
			return nativeBoolToBooleanObject(check(prefixes.StringValue()))
		case *object.Tuple:
			for _, e := range prefixes.Elements {
				prefix, errObj := e.AsString()
				if errObj != nil {
					return errors.NewTypeErrorTagged("tuple for %s must only contain str, not %s", method, object.PythonTypeName(e))
				}
				if check(prefix) {
					return TRUE
				}
			}
			return FALSE
		default:
			prefix, _ := args[0].AsString() // checked above
			return nativeBoolToBooleanObject(check(prefix))
		}
	case "find", "index":
		s := str.StringValue()
		sub, start, end, ascii, errObj := stringSearchWindow(method, s, args)
		if errObj != nil {
			return errObj
		}
		idx := -1
		if start <= end {
			idx = strings.Index(s[start:end], sub)
		}
		if idx >= 0 {
			return object.NewInteger(int64(charIndex(s, start+idx, ascii)))
		}
		if method == "index" {
			return errors.NewValueError("substring not found")
		}
		return object.NewInteger(-1)
	case "rfind", "rindex":
		s := str.StringValue()
		sub, start, end, ascii, errObj := stringSearchWindow(method, s, args)
		if errObj != nil {
			return errObj
		}
		idx := -1
		if start <= end {
			idx = strings.LastIndex(s[start:end], sub)
		}
		if idx >= 0 {
			return object.NewInteger(int64(charIndex(s, start+idx, ascii)))
		}
		if method == "rindex" {
			return errors.NewValueError("substring not found")
		}
		return object.NewInteger(-1)
	case "count":
		s := str.StringValue()
		sub, start, end, _, errObj := stringSearchWindow("count", s, args)
		if errObj != nil {
			return errObj
		}
		if start > end {
			return object.NewInteger(0)
		}
		return object.NewInteger(int64(strings.Count(s[start:end], sub)))
	case "format":
		// Python-style formatting: {}, {0}, {name}, {{ }} escapes and
		// optional :format specs. Positional fields draw on the arguments,
		// named fields on the keyword arguments.
		result, ferr := evalStringFormatMethod(ctx, str.StringValue(), args, keywords, env)
		if ferr != nil {
			return ferr
		}
		return object.NewString(result)
	case "isdigit":
		// Python's isdigit covers the Unicode decimal digits (category Nd)
		// plus digit-like characters; Nd is the practical core (Arabic-Indic,
		// Devanagari, fullwidth, ...). Superscripts like '²' are Numeric_Type
		// Digit, which Go does not expose — they report False here.
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !isDigitRune(ch) {
				return FALSE
			}
		}
		return TRUE
	case "isascii":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return nativeBoolToBooleanObject(isASCII(str.StringValue()))
	case "isalpha":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !unicode.IsLetter(ch) {
				return FALSE
			}
		}
		return TRUE
	case "isalnum":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !unicode.IsLetter(ch) && !unicode.IsNumber(ch) {
				return FALSE
			}
		}
		return TRUE
	case "isspace":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !unicode.IsSpace(ch) {
				return FALSE
			}
		}
		return TRUE
	case "isupper":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return nativeBoolToBooleanObject(pyIsUpper(str.StringValue()))
	case "islower":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return nativeBoolToBooleanObject(pyIsLower(str.StringValue()))
	case "zfill":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		width, errObj := args[0].AsInt()
		if errObj != nil {
			return errors.ParameterError("width", errObj)
		}
		s := str.StringValue()
		n := len(s)
		if !isASCII(s) {
			n = utf8.RuneCountInString(s)
		}
		w := int(width)
		if w <= n {
			return str
		}
		pad := w - n
		if errObj := checkWidth("padded string", int64(len(s)+pad)); errObj != nil {
			return errObj
		}
		// Handle negative sign
		if len(s) > 0 && (s[0] == '-' || s[0] == '+') {
			var builder strings.Builder
			builder.Grow(len(s) + pad)
			builder.WriteByte(s[0])
			builder.WriteString(strings.Repeat("0", pad))
			builder.WriteString(s[1:])
			return object.NewString(builder.String())
		}
		var builder strings.Builder
		builder.Grow(len(s) + pad)
		builder.WriteString(strings.Repeat("0", pad))
		builder.WriteString(str.StringValue())
		return object.NewString(builder.String())
	case "center":
		w, padding, fillChar, early := stringPadArgs("center", str, args)
		if early != nil {
			return early
		}
		// CPython's center: left = padding/2 + (padding & width & 1).
		// The extra character alternates with the parity of the target
		// width: 'ab'.center(7, '*') is '***ab**' but 'x'.center(6) is
		// '  x   '.
		leftPad := padding/2 + (padding & w & 1)
		rightPad := padding - leftPad
		// Use strings.Builder for efficient concatenation
		var builder strings.Builder
		builder.Grow(len(str.StringValue()) + padding*len(fillChar))
		builder.WriteString(strings.Repeat(fillChar, leftPad))
		builder.WriteString(str.StringValue())
		builder.WriteString(strings.Repeat(fillChar, rightPad))
		return object.NewString(builder.String())
	case "ljust":
		_, padding, fillChar, early := stringPadArgs("ljust", str, args)
		if early != nil {
			return early
		}
		var builder strings.Builder
		builder.Grow(len(str.StringValue()) + padding*len(fillChar))
		builder.WriteString(str.StringValue())
		builder.WriteString(strings.Repeat(fillChar, padding))
		return object.NewString(builder.String())
	case "rjust":
		_, padding, fillChar, early := stringPadArgs("rjust", str, args)
		if early != nil {
			return early
		}
		var builder strings.Builder
		builder.Grow(len(str.StringValue()) + padding*len(fillChar))
		builder.WriteString(strings.Repeat(fillChar, padding))
		builder.WriteString(str.StringValue())
		return object.NewString(builder.String())
	case "splitlines":
		keepends := false
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("splitlines() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			b, errObj := args[0].AsBool()
			if errObj != nil {
				return errors.ParameterError("keepends", errObj)
			}
			keepends = b
		} else if keywords.Len() > 0 {
			if kw := keywords.Get("keepends"); kw != nil {
				b, errObj := kw.AsBool()
				if errObj != nil {
					return errors.ParameterError("keepends", errObj)
				}
				keepends = b
			}
		}
		text := str.StringValue()
		if errObj := checkLineCount(text); errObj != nil {
			return errObj
		}
		lines := []object.Object{}
		start := 0
		for i := 0; i < len(text); i++ {
			if text[i] == '\n' {
				if keepends {
					lines = append(lines, object.NewSubstring(text[start:i+1], text))
				} else {
					lines = append(lines, object.NewSubstring(text[start:i], text))
				}
				start = i + 1
			} else if n := otherLineBreak(text, i); n > 0 {
				// \v \f \x1c-\x1e \x85 \u2028 \u2029 end lines too.
				if keepends {
					lines = append(lines, object.NewSubstring(text[start:i+n], text))
				} else {
					lines = append(lines, object.NewSubstring(text[start:i], text))
				}
				i += n - 1
				start = i + 1
			} else if text[i] == '\r' {
				end := i
				if i+1 < len(text) && text[i+1] == '\n' {
					i++
				}
				if keepends {
					lines = append(lines, object.NewSubstring(text[start:i+1], text))
				} else {
					lines = append(lines, object.NewSubstring(text[start:end], text))
				}
				start = i + 1
			}
		}
		if start < len(text) {
			lines = append(lines, object.NewSubstring(text[start:], text))
		}
		object.TrackSlice(lines)
		return &object.List{Elements: lines}
	case "swapcase":
		if len(args) != 0 {
			return errors.NewTypeErrorTagged("swapcase() takes no arguments (%d given)", len(args))
		}
		return object.NewString(pySwapcase(str.StringValue()))
	case "partition":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		sep, err := args[0].AsString()
		if err != nil {
			return err
		}
		if sep == "" {
			return errors.NewValueError("empty separator")
		}
		idx := strings.Index(str.StringValue(), sep)
		if idx < 0 {
			return &object.Tuple{Elements: []object.Object{
				str,
				object.NewString(""),
				object.NewString(""),
			}}
		}
		return &object.Tuple{Elements: []object.Object{
			object.NewSubstring(str.StringValue()[:idx], str.StringValue()),
			object.NewString(sep),
			object.NewSubstring(str.StringValue()[idx+len(sep):], str.StringValue()),
		}}
	case "rpartition":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		sep, err := args[0].AsString()
		if err != nil {
			return err
		}
		if sep == "" {
			return errors.NewValueError("empty separator")
		}
		idx := strings.LastIndex(str.StringValue(), sep)
		if idx < 0 {
			return &object.Tuple{Elements: []object.Object{
				object.NewString(""),
				object.NewString(""),
				str,
			}}
		}
		return &object.Tuple{Elements: []object.Object{
			object.NewSubstring(str.StringValue()[:idx], str.StringValue()),
			object.NewString(sep),
			object.NewSubstring(str.StringValue()[idx+len(sep):], str.StringValue()),
		}}
	case "removeprefix":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		prefix, err := args[0].AsString()
		if err != nil {
			return err
		}
		if strings.HasPrefix(str.StringValue(), prefix) {
			return object.NewSubstring(str.StringValue()[len(prefix):], str.StringValue())
		}
		return str
	case "removesuffix":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		suffix, err := args[0].AsString()
		if err != nil {
			return err
		}
		if strings.HasSuffix(str.StringValue(), suffix) {
			return object.NewSubstring(str.StringValue()[:len(str.StringValue())-len(suffix)], str.StringValue())
		}
		return str
	case "encode":
		// Python signature: encode(encoding="utf-8", errors="strict").
		if keywords.Len() > 0 && len(args) > 0 {
			if _, errObj := foldKeywords("encode", args, keywords, codecParams, nil); errObj != nil {
				return errObj
			}
		}
		if len(args) > 2 {
			return errors.NewTypeErrorTagged("encode() takes at most 2 arguments (%d given)", len(args))
		}
		encoding := "utf-8"
		errorsMode := "strict"
		if len(args) >= 1 {
			enc, errObj := args[0].AsString()
			if errObj != nil {
				return errors.ParameterError("encoding", errObj)
			}
			encoding = enc
		} else if keywords.Len() > 0 {
			if encObj, ok := keywords.Lookup("encoding"); ok {
				enc, errObj := encObj.AsString()
				if errObj != nil {
					return errors.ParameterError("encoding", errObj)
				}
				encoding = enc
			}
		}
		if len(args) >= 2 {
			em, errObj := args[1].AsString()
			if errObj != nil {
				return errors.ParameterError("errors", errObj)
			}
			errorsMode = em
		} else if keywords.Len() > 0 {
			if emObj, ok := keywords.Lookup("errors"); ok {
				em, errObj := emObj.AsString()
				if errObj != nil {
					return errors.ParameterError("errors", errObj)
				}
				errorsMode = em
			}
		}
		switch errorsMode {
		case "strict", "ignore", "replace", "xmlcharrefreplace", "backslashreplace":
		default:
			return errors.NewLookupError("encode: unknown error handler %q (use strict, ignore, replace, xmlcharrefreplace or backslashreplace)", errorsMode)
		}
		out, errObj := encodeStr(str.StringValue(), encoding, errorsMode)
		if errObj != nil {
			return errObj
		}
		return object.NewBytes(out)
	case "expandtabs":
		if keywords.Len() > 0 {
			var errObj object.Object
			if args, errObj = foldKeywords("expandtabs", args, keywords, []string{"tabsize"}, nil); errObj != nil {
				return errObj
			}
		}
		tabsize := 8
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("expandtabs() takes at most 1 argument (%d given)", len(args))
		}
		if len(args) == 1 {
			ts, errObj := args[0].AsInt()
			if errObj != nil {
				return errors.ParameterError("tabsize", errObj)
			}
			tabsize = int(ts)
		}
		// Python removes tabs for a tab size of zero or less.
		tabsize = max(tabsize, 0)
		if tabs := strings.Count(str.StringValue(), "\t"); tabs > 0 && tabsize > 0 {
			if int64(tabs) > absoluteMaxBytes/int64(tabsize) {
				return object.NewMemoryError("expanded string too large")
			}
			// Each tab becomes at most tabsize spaces.
			if errObj := checkWidth("expanded string", int64(len(str.StringValue())-tabs)+int64(tabs)*int64(tabsize)); errObj != nil {
				return errObj
			}
		}
		var result strings.Builder
		col := 0
		for _, ch := range str.StringValue() {
			if ch == '\t' {
				if tabsize == 0 {
					continue
				}
				spaces := tabsize - (col % tabsize)
				result.WriteString(strings.Repeat(" ", spaces))
				col += spaces
			} else if ch == '\n' || ch == '\r' {
				result.WriteRune(ch)
				col = 0
			} else {
				result.WriteRune(ch)
				col++
			}
		}
		return object.NewString(result.String())
	case "casefold":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		// Unicode full case folding: ß folds to ss.
		return object.NewString(pyCasefold(str.StringValue()))
	case "maketrans":
		if len(args) < 1 || len(args) > 3 {
			return errors.NewTypeErrorTagged("maketrans() takes 1, 2, or 3 arguments (%d given)", len(args))
		}
		transMap := object.NewDict()
		if len(args) == 1 {
			// Single argument: must be a dict
			d, err := args[0].AsDict()
			if err != nil {
				return errors.ParameterError("table", err)
			}
			// Keys become ordinals, as in Python: {'a': 'b'} is {97: 'b'}.
			src, _ := args[0].(*object.Dict)
			if src == nil {
				for k, v := range d {
					storeTransKey(transMap, object.NewString(k), v)
				}
				return transMap
			}
			for _, pair := range src.All() {
				if errObj := storeTransKey(transMap, pair.Key, pair.Value); errObj != nil {
					return errObj
				}
			}
			return transMap
		}
		// Two arguments: from and to strings
		from, errFrom := args[0].AsString()
		if errFrom != nil {
			return errors.ParameterError("from", errFrom)
		}
		to, errTo := args[1].AsString()
		if errTo != nil {
			return errors.ParameterError("to", errTo)
		}
		fromRunes := []rune(from)
		toRunes := []rune(to)
		if len(fromRunes) != len(toRunes) {
			return errors.NewValueError("maketrans() arguments must have equal length")
		}
		for i, ch := range fromRunes {
			k := object.NewInteger(int64(ch))
			transMap.Store(object.DictKey(k), k, object.NewInteger(int64(toRunes[i])))
		}
		// Third argument: characters to delete
		if len(args) == 3 {
			del, errDel := args[2].AsString()
			if errDel != nil {
				return errors.ParameterError("deletechars", errDel)
			}
			for _, ch := range del {
				k := object.NewInteger(int64(ch))
				transMap.Store(object.DictKey(k), k, NULL)
			}
		}
		return transMap
	case "translate":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		transMap, ok := args[0].(*object.Dict)
		if !ok {
			return errors.NewTypeError("DICT", args[0].Type().String())
		}
		var result strings.Builder
		for _, ch := range str.StringValue() {
			// Python looks characters up by ordinal; a one-character str
			// key is accepted too.
			pair, exists := transMap.Lookup(object.DictKey(object.NewInteger(int64(ch))))
			if !exists {
				pair, exists = transMap.Lookup(object.DictKey(object.NewString(string(ch))))
			}
			if !exists {
				result.WriteRune(ch)
				continue
			}
			switch v := pair.Value.(type) {
			case *object.Null:
				// Delete character
			case *object.String:
				result.WriteString(v.StringValue())
			case *object.Integer:
				result.WriteRune(rune(v.IntValue()))
			default:
				return errors.NewTypeErrorTagged("character mapping must return integer, None or str")
			}
		}
		return object.NewString(result.String())
	case "isnumeric":
		// Returns True if all characters are numeric (0-9, superscripts, fractions, etc.)
		// For simplicity, we check for Unicode numeric characters
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !isNumericRune(ch) {
				return FALSE
			}
		}
		return TRUE
	case "isdecimal":
		// Decimal digits are exactly Unicode category Nd.
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if len(str.StringValue()) == 0 {
			return FALSE
		}
		for _, ch := range str.StringValue() {
			if !unicode.IsDigit(ch) {
				return FALSE
			}
		}
		return TRUE
	case "istitle":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return nativeBoolToBooleanObject(pyIsTitle(str.StringValue()))
	case "isidentifier":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return nativeBoolToBooleanObject(pyIsIdentifier(str.StringValue()))
	case "isprintable":
		// Returns True if all characters are printable
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		// Empty string is considered printable
		for _, ch := range str.StringValue() {
			if !unicode.IsPrint(ch) && ch != ' ' {
				return FALSE
			}
		}
		return TRUE
	default:
		return missingBuiltinMethod(ctx, str, method, args, keywords)
	}
}
func callTupleMethod(ctx context.Context, tuple *object.Tuple, method string, args []object.Object, env *object.Environment) object.Object {
	switch method {
	case "count":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		count := int64(0)
		for _, elem := range tuple.Elements {
			eq, rerr := searchEqual(ctx, elem, args[0], env)
			if rerr != nil {
				return rerr
			}
			if eq {
				count++
			}
		}
		return object.NewInteger(count)
	case "index":
		if len(args) < 1 || len(args) > 3 {
			return errors.NewTypeErrorTagged("index() takes 1-3 arguments (%d given)", len(args))
		}
		start, end := 0, len(tuple.Elements)
		if len(args) >= 2 {
			s, err := args[1].AsInt()
			if err != nil {
				return errors.ParameterError("start", err)
			}
			start = int(s)
			if start < 0 {
				start = len(tuple.Elements) + start
			}
			if start < 0 {
				start = 0
			}
		}
		if len(args) == 3 {
			e, err := args[2].AsInt()
			if err != nil {
				return errors.ParameterError("end", err)
			}
			end = int(e)
			if end < 0 {
				end = len(tuple.Elements) + end
			}
		}
		if start > len(tuple.Elements) {
			start = len(tuple.Elements)
		}
		if end > len(tuple.Elements) {
			end = len(tuple.Elements)
		}
		for i := start; i < end; i++ {
			eq, rerr := searchEqual(ctx, tuple.Elements[i], args[0], env)
			if rerr != nil {
				return rerr
			}
			if eq {
				return object.NewInteger(int64(i))
			}
		}
		return errors.NewValueError("tuple.index(x): x not in tuple")
	}
	return missingBuiltinMethod(ctx, tuple, method, args, object.Kwargs{})
}

func callFloatArrayMethod(fa *object.FloatArray, method string, args []object.Object) object.Object {
	switch method {
	case "tolist":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return fa.ToList()
	case "shape":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		elems := make([]object.Object, len(fa.Shape))
		for i, v := range fa.Shape {
			elems[i] = object.NewInteger(int64(v))
		}
		object.TrackSlice(elems)
		return &object.List{Elements: elems}
	default:
		return attributeError(fa, method)
	}
}

func callSetMethod(ctx context.Context, set *object.Set, method string, args []object.Object, keywords object.Kwargs, env *object.Environment) object.Object {
	// Frozen sets have no mutating methods at all, exactly as Python's
	// frozenset: calling one is an AttributeError naming the method.
	if set.Frozen {
		switch method {
		case "add", "remove", "discard", "pop", "clear", "update",
			"intersection_update", "difference_update", "symmetric_difference_update":
			return &object.Exception{
				Message:       fmt.Sprintf("'frozenset' object has no attribute '%s'", method),
				ExceptionType: object.ExceptionTypeAttributeError,
				Raised:        true,
			}
		}
	}
	switch method {
	case "add":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		if err := evalSetAdd(ctx, set, args[0]); err != nil {
			return err
		}
		return NULL
	case "remove":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		if !set.ContainsKeyed(key) {
			// Python's KeyError message is the repr of the missing key.
			rendered, rerr := renderConvertedValue(ctx, args[0], "r", env)
			if rerr != nil {
				return rerr
			}
			return object.NewKeyError(args[0], rendered)
		}
		set.DeleteKeyed(key)
		return NULL
	case "discard":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		key, rerr := evalHashKeyChecked(ctx, args[0])
		if rerr != nil {
			return rerr
		}
		set.DeleteKeyed(key)
		return NULL
	case "pop":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		if set.Len() == 0 {
			return object.NewKeyError(object.NewString("pop from an empty set"), "'pop from an empty set'")
		}
		// Any element will do: Python's pop removes an arbitrary one.
		for k, elem := range set.All() {
			set.DeleteKeyed(k)
			return elem
		}
	case "clear":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		set.Clear()
		return NULL
	case "copy":
		if err := errors.ExactArgs(args, 0); err != nil {
			return err
		}
		return set.Copy()
	case "update", "intersection_update", "difference_update", "symmetric_difference_update":
		// In-place variants accepting any number of arguments; non-set
		// iterables are materialized first (Python accepts any iterable).
		if len(args) == 0 {
			// Python's update() with nothing to add does nothing;
			// symmetric_difference_update takes exactly one.
			if method == "symmetric_difference_update" {
				return errors.NewTypeErrorTagged("%s() takes exactly one argument (0 given)", method)
			}
			return NULL
		}
		sets := make([]*object.Set, 0, len(args))
		for _, arg := range args {
			other, errObj := iterableToSet(ctx, arg, env)
			if errObj != nil {
				return errObj
			}
			sets = append(sets, other)
		}
		for _, other := range sets {
			switch method {
			case "update":
				if errObj := checkSetMerge(set, other); errObj != nil {
					return errObj
				}
				set.InPlaceUnion(other)
			case "intersection_update":
				set.InPlaceIntersection(other)
			case "difference_update":
				set.InPlaceDifference(other)
			case "symmetric_difference_update":
				if errObj := checkSetMerge(set, other); errObj != nil {
					return errObj
				}
				set.InPlaceSymmetricDifference(other)
			}
		}
		return NULL
	case "union", "intersection", "difference":
		// Python takes any number of arguments, each any iterable.
		if len(args) == 0 {
			return set.Copy() // s.union() is a copy of s, as in Python
		}
		result := set
		for _, arg := range args {
			other, errObj := iterableToSet(ctx, arg, env)
			if errObj != nil {
				return errObj
			}
			switch method {
			case "union":
				result = result.Union(other)
			case "intersection":
				result = result.Intersection(other)
			case "difference":
				result = result.Difference(other)
			}
		}
		return result
	case "symmetric_difference":
		// Python's symmetric_difference takes exactly one other set/iterable.
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		other, errObj := iterableToSet(ctx, args[0], env)
		if errObj != nil {
			return errObj
		}
		return set.SymmetricDifference(other)
	case "issubset":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		other, errObj := iterableToSet(ctx, args[0], env)
		if errObj != nil {
			return errObj
		}
		return nativeBoolToBooleanObject(set.IsSubset(other))
	case "isdisjoint":
		// Python: true when the two sets share no element.
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		other, errObj := iterableToSet(ctx, args[0], env)
		if errObj != nil {
			return errObj
		}
		for key := range set.All() {
			if other.ContainsKeyed(key) {
				return FALSE
			}
		}
		return TRUE
	case "issuperset":
		if err := errors.ExactArgs(args, 1); err != nil {
			return err
		}
		other, errObj := iterableToSet(ctx, args[0], env)
		if errObj != nil {
			return errObj
		}
		return nativeBoolToBooleanObject(set.IsSuperset(other))
	default:
		return missingBuiltinMethod(ctx, set, method, args, keywords)
	}
	return NULL
}

// evalStringFormatMethod implements str.format: substitution fields are {}
// (auto-numbered), {0} (explicit index) or {name} (keyword argument), each
// with an optional ":spec" format spec applied via formatWithSpec. "{{" and
// "}}" are literal braces. Values render the way str() would: exceptions use
// their message, instances dispatch __str__ (whose raise propagates).
func evalStringFormatMethod(ctx context.Context, format string, args []object.Object, keywords object.Kwargs, env *object.Environment) (string, object.Object) {
	var b strings.Builder
	auto := 0
	for i := 0; i < len(format); {
		c := format[i]
		if c == '{' {
			if i+1 < len(format) && format[i+1] == '{' {
				b.WriteByte('{')
				i += 2
				continue
			}
			// Field extends to the brace closing at depth 0, so specs may
			// contain nested fields ({x:>{w}}) without ending early.
			depth := 0
			end := -1
			for j := i + 1; j < len(format); j++ {
				switch format[j] {
				case '{':
					depth++
				case '}':
					if depth == 0 {
						end = j - i - 1
					} else {
						depth--
					}
				}
				if end >= 0 {
					break
				}
			}
			if end < 0 {
				return "", errors.NewValueError("single '{' in format string")
			}
			field := format[i+1 : i+1+end]
			i += end + 2

			name := field
			spec := ""
			conv := ""
			if colon := strings.IndexByte(field, ':'); colon >= 0 {
				name, spec = field[:colon], field[colon+1:]
			}
			if bang := strings.IndexByte(name, '!'); bang >= 0 {
				conv = name[bang+1:]
				name = name[:bang]
				if conv != "r" && conv != "s" && conv != "a" {
					return "", errors.NewValueError("unknown conversion '%s'", conv)
				}
			}

			// {0[key]} and {name.attr}: the argument part ends at the first
			// '.' or '['; the rest is an access chain applied to it.
			access := ""
			for k := 0; k < len(name); k++ {
				if name[k] == '.' || name[k] == '[' {
					name, access = name[:k], name[k:]
					break
				}
			}
			var val object.Object
			switch {
			case name == "":
				if auto >= len(args) {
					return "", &object.Exception{Message: fmt.Sprintf("Replacement index %d out of range for positional args tuple", auto), ExceptionType: object.ExceptionTypeIndexError, Raised: true}
				}
				val = args[auto]
				auto++
			case name[0] >= '0' && name[0] <= '9':
				idx, err := strconv.Atoi(name)
				if err != nil || idx < 0 || idx >= len(args) {
					return "", &object.Exception{Message: fmt.Sprintf("Replacement index %s out of range for positional args tuple", name), ExceptionType: object.ExceptionTypeIndexError, Raised: true}
				}
				val = args[idx]
			default:
				kw, ok := keywords.Lookup(name)
				if !ok {
					return "", object.NewKeyError(object.NewString(name), object.ReprString(name))
				}
				val = kw
			}
			if access != "" {
				var aerr object.Object
				if val, aerr = formatFieldAccess(ctx, val, access); aerr != nil {
					return "", aerr
				}
			}

			// Nested spec fields ({x:>{w}}) resolve against the same
			// argument sources as top-level fields.
			if strings.Contains(spec, "{") {
				expanded, serr := expandFormatSpecArgs(ctx, spec, args, keywords, env)
				if serr != nil {
					return "", serr
				}
				spec = expanded
			}
			rendered, rerr := renderFormatArg(ctx, val, spec, conv, env)
			if rerr != nil {
				return "", rerr
			}
			b.WriteString(rendered)
			continue
		}
		if c == '}' {
			if i+1 < len(format) && format[i+1] == '}' {
				b.WriteByte('}')
				i += 2
				continue
			}
			return "", errors.NewValueError("single '}' in format string")
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

// formatFieldAccess applies a str.format field's access chain (".attr",
// "[index]", "[key]", repeated) to val, as Python does: a bracketed
// all-digit index is an integer, anything else a string key.
func formatFieldAccess(ctx context.Context, val object.Object, access string) (object.Object, object.Object) {
	for access != "" {
		switch access[0] {
		case '.':
			k := strings.IndexAny(access[1:], ".[")
			attr := access[1:]
			if k >= 0 {
				attr, access = access[1:1+k], access[1+k:]
			} else {
				access = ""
			}
			if attr == "" {
				return nil, errors.NewValueError("Empty attribute in format string")
			}
			val = getAttributeFn(ctx, val, attr)
		case '[':
			k := strings.IndexByte(access, ']')
			if k < 0 {
				return nil, errors.NewValueError("Missing ']' in format string")
			}
			key := access[1:k]
			access = access[k+1:]
			if access != "" && access[0] != '.' && access[0] != '[' {
				return nil, errors.NewValueError("Only '.' or '[' may follow ']' in format field specifier")
			}
			var idx object.Object = object.NewString(key)
			if n, err := strconv.Atoi(key); err == nil && key[0] != '-' && key[0] != '+' {
				idx = object.NewInteger(int64(n))
			}
			val = evalIndexExpression(ctx, val, idx, false)
		default:
			return nil, errors.NewValueError("Only '.' or '[' may follow ']' in format field specifier")
		}
		if propagates(val) {
			return nil, val
		}
	}
	return val, nil
}

// renderFormatArg renders one format value: an optional !r/!s/!a conversion
// is applied first (repr or str semantics, dunder raises propagating), then
// an optional format spec. Without a conversion, exceptions use their message
// and instances dispatch __str__, while other types keep their typed value so
// numeric specs (.2f, >6d) still apply.
func renderFormatArg(ctx context.Context, val object.Object, spec string, conv string, env *object.Environment) (string, object.Object) {
	if conv != "" {
		rendered, rerr := renderConvertedValue(ctx, val, conv, env)
		if rerr != nil {
			return "", rerr
		}
		if spec == "" {
			return rendered, nil
		}
		return formatWithSpec(object.NewString(rendered), spec)
	}
	return formatValueChecked(ctx, val, spec, env)
}

// expandFormatSpecArgs resolves nested replacement fields inside a str.format
// spec (dynamic widths like "{x:>{w}}") against the positional and keyword
// arguments, mirroring the top-level field resolution.
func expandFormatSpecArgs(ctx context.Context, spec string, args []object.Object, keywords object.Kwargs, env *object.Environment) (string, object.Object) {
	var b strings.Builder
	for i := 0; i < len(spec); {
		c := spec[i]
		if c != '{' {
			b.WriteByte(c)
			i++
			continue
		}
		end := strings.IndexByte(spec[i:], '}')
		if end < 0 {
			return "", errors.NewValueError("unbalanced '{' in format spec")
		}
		name := spec[i+1 : i+end]
		i += end + 1
		var val object.Object
		switch {
		case name == "":
			return "", errors.NewValueError("empty nested format field")
		case name[0] >= '0' && name[0] <= '9':
			idx, err := strconv.Atoi(name)
			if err != nil || idx < 0 || idx >= len(args) {
				return "", formatIndexError(idx)
			}
			val = args[idx]
		default:
			kw, ok := keywords.Lookup(name)
			if !ok {
				return "", object.NewKeyError(object.NewString(name), object.ReprString(name))
			}
			val = kw
		}
		rendered, rerr := renderConvertedValue(ctx, val, "s", env)
		if rerr != nil {
			return "", rerr
		}
		b.WriteString(rendered)
	}
	return b.String(), nil
}

// rsplitSep splits s on sep from the right, performing at most maxsplit
// splits (negative: no limit), like Python's str.rsplit(sep, maxsplit).
func rsplitSep(s, sep string, maxsplit int64) []string {
	if maxsplit < 0 {
		return strings.Split(s, sep)
	}
	parts := strings.Split(s, sep)
	if int64(len(parts)) <= maxsplit+1 {
		return parts
	}
	keep := int64(len(parts)) - maxsplit
	out := make([]string, 0, maxsplit+1)
	out = append(out, strings.Join(parts[:keep], sep))
	return append(out, parts[keep:]...)
}

// rsplitFields splits s on whitespace runs from the right with at most
// maxsplit splits (negative: no limit), like Python's str.rsplit(None, n):
// the leftmost element keeps its interior and leading whitespace, and only
// the separator run consumed by a split (or trailing whitespace at the end
// of the string) is removed. isSpace says which characters are whitespace,
// nil meaning unicode.IsSpace.
func rsplitFields(s string, maxsplit int64, isSpace func(rune) bool) []string {
	if maxsplit < 0 {
		return fieldsFunc(s, isSpace)
	}
	if isSpace == nil {
		isSpace = unicode.IsSpace
	}
	var fields []string
	end := len(s)
	for maxsplit > 0 {
		trimmed := strings.TrimRightFunc(s[:end], isSpace)
		if trimmed == "" {
			break
		}
		// Scan back over the last field to find its start.
		start := len(trimmed)
		for start > 0 {
			r, size := utf8.DecodeLastRuneInString(trimmed[:start])
			if isSpace(r) {
				break
			}
			start -= size
		}
		fields = append([]string{trimmed[start:]}, fields...)
		end = start
		maxsplit--
	}
	if head := strings.TrimRightFunc(s[:end], isSpace); head != "" {
		fields = append([]string{head}, fields...)
	}
	return fields
}

// whitespaceSplit is split(None, maxsplit): whitespace-run fields, limited
// to maxsplit from the left, with the remainder keeping its original text
// ("a  b  c".split(None, 1) == ["a", "b  c"]). isSpace says which characters
// are whitespace, nil meaning unicode.IsSpace.
func whitespaceSplit(s string, maxsplit int64, isSpace func(rune) bool) []string {
	if maxsplit < 0 {
		return fieldsFunc(s, isSpace)
	}
	if isSpace == nil {
		isSpace = unicode.IsSpace
	}
	var fields []string
	i := 0
	for i < len(s) {
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if !isSpace(r) {
				break
			}
			i += size
		}
		if i >= len(s) {
			break
		}
		if int64(len(fields)) == maxsplit {
			fields = append(fields, s[i:])
			return fields
		}
		start := i
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if isSpace(r) {
				break
			}
			i += size
		}
		fields = append(fields, s[start:i])
	}
	return fields
}

// fieldsFunc splits s on runs of characters isSpace accepts; nil means
// unicode.IsSpace, through strings.Fields and its ASCII fast path.
func fieldsFunc(s string, isSpace func(rune) bool) []string {
	if isSpace == nil {
		return strings.Fields(s)
	}
	return strings.FieldsFunc(s, isSpace)
}

// isBytesSpace reports whether r is whitespace to bytes.split: ASCII space,
// tab, newline, carriage return, vertical tab or form feed.
func isBytesSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
}

// countBytesFields counts the fields bytesFields would return, without
// building them.
func countBytesFields(data []byte) int {
	n := 0
	inField := false
	for _, c := range data {
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			inField = false
		} else if !inField {
			inField = true
			n++
		}
	}
	return n
}

// bytesFields splits data on runs of ASCII whitespace, like Python's
// bytes.split() with no separator.
func bytesFields(data []byte) [][]byte {
	var out [][]byte
	start := -1
	for i, c := range data {
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			if start >= 0 {
				out = append(out, data[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		out = append(out, data[start:])
	}
	if out == nil {
		out = [][]byte{}
	}
	return out
}

// dictLastArg reads the optional `last` flag of popitem/move_to_end: the
// positional argument at index pos, or the last= keyword; default True.
func dictLastArg(args []object.Object, keywords object.Kwargs, pos int, method string) (bool, object.Object) {
	last := true
	given := false
	if len(args) > pos {
		last, given = isTruthy(args[pos]), true
	}
	for name, v := range keywords.All() {
		if name != "last" {
			return false, errors.NewTypeErrorTagged("%s() got an unexpected keyword argument '%s'", method, name)
		}
		if given {
			return false, errors.NewTypeErrorTagged("%s() got multiple values for argument 'last'", method)
		}
		last = isTruthy(v)
	}
	if method == "popitem" && len(args) > 1 {
		return false, errors.NewTypeErrorTagged("popitem() takes at most 1 argument (%d given)", len(args))
	}
	return last, nil
}

// formatIndexError is the IndexError str.format raises for a positional
// field with no matching argument.
func formatIndexError(idx int) object.Object {
	return &object.Exception{
		Message:       fmt.Sprintf("Replacement index %d out of range for positional args tuple", idx),
		ExceptionType: object.ExceptionTypeIndexError,
		Raised:        true,
	}
}

// otherLineBreak reports the byte length of a line boundary other than \n
// and \r starting at text[i] (\v, \f, \x1c, \x1d, \x1e, \x85, \u2028,
// \u2029), 0 when there is none.
func otherLineBreak(text string, i int) int {
	switch c := text[i]; {
	case c == '\v' || c == '\f' || c == 0x1c || c == 0x1d || c == 0x1e:
		return 1
	case c == 0xc2 && i+1 < len(text) && text[i+1] == 0x85:
		return 2
	case c == 0xe2 && i+2 < len(text) && text[i+1] == 0x80 && (text[i+2] == 0xa8 || text[i+2] == 0xa9):
		return 3
	}
	return 0
}

// storeTransKey adds a str.maketrans() dict entry: a one-character str key
// becomes its ordinal, an int key stays.
func storeTransKey(m *object.Dict, key, value object.Object) object.Object {
	switch k := key.(type) {
	case *object.String:
		r := []rune(k.StringValue())
		if len(r) != 1 {
			return errors.NewValueError("string keys in translate table must be of length 1")
		}
		key = object.NewInteger(int64(r[0]))
	case *object.Integer:
	default:
		return errors.NewTypeErrorTagged("keys in translate table must be strings or integers")
	}
	m.Store(object.DictKey(key), key, value)
	return nil
}
