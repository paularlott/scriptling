package evaluator

import (
	"context"

	"github.com/paularlott/scriptling/ast"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
)

// Subclassing dict and list: class Config(dict) gets one of these classes as
// its base. An instance keeps its items in a real *object.Dict or
// *object.List (object.BuiltinBase, its native data), and the base class's
// methods and operators work on that, so the subclass can override any of
// them and reach the original through super(), as in Python. As in Python,
// the dict and list methods do not call the subclass's overrides: update()
// does not go through an overridden __setitem__.

// Set in init(): their methods reach the evaluator, which refers back to
// them, so they cannot be initialized in their declarations.
var dictBaseClass, listBaseClass *object.Class

func init() {
	dictBaseClass = newBuiltinBaseClass("dict", object.DICT_OBJ)
	listBaseClass = newBuiltinBaseClass("list", object.LIST_OBJ)
}

// builtinBaseClassFor returns the class a script class derives from when its
// base is the dict or list builtin, or nil.
func builtinBaseClassFor(b *object.Builtin) *object.Class {
	switch b {
	case builtins["dict"]:
		return dictBaseClass
	case builtins["list"]:
		return listBaseClass
	}
	return nil
}

// builtinBaseOf reports which of dictBaseClass and listBaseClass class
// derives from, or nil.
func builtinBaseOf(class *object.Class) *object.Class {
	for c := class; c != nil; c = c.BaseClass {
		if c == dictBaseClass || c == listBaseClass {
			return c
		}
	}
	return nil
}

// initBuiltinBase gives a new instance of a dict or list subclass its empty
// dict or list, before __init__ runs (Python's __new__).
func initBuiltinBase(inst *object.Instance) {
	switch builtinBaseOf(inst.Class) {
	case dictBaseClass:
		inst.NativeData = &object.BuiltinBase{Value: object.NewDict()}
	case listBaseClass:
		inst.NativeData = &object.BuiltinBase{Value: &object.List{}}
	}
}

// builtinValueOf returns the dict or list of self, creating it if the
// instance was made without createInstance.
func builtinValueOf(self object.Object) (object.Object, object.Object) {
	inst, ok := self.(*object.Instance)
	if !ok {
		return nil, errors.NewTypeErrorTagged("descriptor requires a dict or list subclass instance, not %s", getTypeName(self))
	}
	if v := inst.BuiltinValue(); v != nil {
		return v, nil
	}
	initBuiltinBase(inst)
	if v := inst.BuiltinValue(); v != nil {
		return v, nil
	}
	return nil, errors.NewTypeErrorTagged("descriptor requires a dict or list subclass instance, not %s", getTypeName(self))
}

// baseMethod makes a method of the base class: fn gets the dict or list.
func baseMethod(name string, fn func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object, kwargs object.Kwargs) object.Object) *object.Builtin {
	return &object.Builtin{
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if len(args) == 0 {
				return errors.NewTypeErrorTagged("%s() needs self", name)
			}
			value, errObj := builtinValueOf(args[0])
			if errObj != nil {
				return errObj
			}
			return fn(ctx, args[0].(*object.Instance), value, args[1:], kwargs)
		},
		HelpText: name,
	}
}

func baseMethodArgs(name string, n int, fn func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object) object.Object) *object.Builtin {
	return baseMethod(name, func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object, kwargs object.Kwargs) object.Object {
		if err := errors.NoKwargs(name, kwargs); err != nil {
			return err
		}
		if len(args) != n {
			return errors.NewTypeErrorTagged("%s() takes exactly %d argument (%d given)", name, n, len(args))
		}
		return fn(ctx, self, value, args)
	})
}

// baseInfix is a binary operator applied to the dict or list.
func baseInfix(name string, op ast.Op) *object.Builtin {
	return baseMethodArgs(name, 1, func(ctx context.Context, _ *object.Instance, value object.Object, args []object.Object) object.Object {
		return evalInfixExpression(ctx, op, value, object.UnwrapBuiltin(args[0]), GetEnvFromContext(ctx))
	})
}

// baseInPlace is an augmented assignment applied to the dict or list in
// place, returning the instance itself.
func baseInPlace(name string, op ast.Op) *object.Builtin {
	return baseMethodArgs(name, 1, func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object) object.Object {
		result, done, errObj := applyAugmentedOp(ctx, op, value, object.UnwrapBuiltin(args[0]), GetEnvFromContext(ctx))
		if errObj != nil {
			return errObj
		}
		if !done {
			// Not done in place (list *= n): keep the new items.
			if object.IsError(result) {
				return result
			}
			if ex, ok := result.(*object.Exception); ok && ex.Raised {
				return result
			}
			self.NativeData = &object.BuiltinBase{Value: result}
		}
		return self
	})
}

// callBuiltin calls a builtin function by name.
func callBuiltin(ctx context.Context, name string, args ...object.Object) object.Object {
	return builtins[name].Fn(ctx, object.NewKwargs(nil), args...)
}

func newBuiltinBaseClass(name string, t object.ObjectType) *object.Class {
	methods := map[string]object.Object{}
	// The named methods: keys(), append(), ...
	for _, m := range builtinMethodNames[t] {
		methodName := m
		methods[methodName] = baseMethod(methodName, func(ctx context.Context, _ *object.Instance, value object.Object, args []object.Object, kwargs object.Kwargs) object.Object {
			return callStringMethodWithKeywords(ctx, value, methodName, args, kwargs, GetEnvFromContext(ctx))
		})
	}

	methods["__init__"] = baseMethod("__init__", func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object, kwargs object.Kwargs) object.Object {
		if len(args) > 1 {
			return errors.NewTypeErrorTagged("%s expected at most 1 argument, got %d", name, len(args))
		}
		if t == object.DICT_OBJ {
			// dict(mapping or pairs, **kw) into the existing dict.
			made := builtins["dict"].Fn(ctx, kwargs, unwrapAll(args)...)
			if d, ok := made.(*object.Dict); ok {
				value.(*object.Dict).StoreFrom(d)
				return NULL
			}
			return made
		}
		if kwargs.Len() > 0 {
			return errors.NewTypeErrorTagged("list() takes no keyword arguments")
		}
		made := builtins["list"].Fn(ctx, kwargs, unwrapAll(args)...)
		if l, ok := made.(*object.List); ok {
			list := value.(*object.List)
			list.Elements = append(list.Elements[:0], l.Elements...)
			return NULL
		}
		return made
	})
	methods["__getitem__"] = baseMethodArgs("__getitem__", 1, func(ctx context.Context, self *object.Instance, value object.Object, args []object.Object) object.Object {
		r := evalIndexExpression(ctx, value, args[0], false)
		// dict subclasses: a missing key goes to __missing__ when defined.
		if t == object.DICT_OBJ {
			if ex, ok := r.(*object.Exception); ok && ex.ExceptionType == object.ExceptionTypeKeyError {
				if _, has := self.Class.LookupMember("__missing__"); has {
					if m := callDunderMethod(ctx, self, "__missing__", []object.Object{args[0]}, GetEnvFromContext(ctx)); m != nil {
						return m
					}
				}
			}
		}
		return r
	})
	methods["__setitem__"] = baseMethodArgs("__setitem__", 2, func(ctx context.Context, _ *object.Instance, value object.Object, args []object.Object) object.Object {
		if list, ok := value.(*object.List); ok {
			if sl, ok := args[0].(*object.Slice); ok {
				// l[a:b] = iterable: splice in its items.
				items := builtins["list"].Fn(ctx, object.NewKwargs(nil), object.UnwrapBuiltin(args[1]))
				vals, isList := items.(*object.List)
				if !isList {
					return items
				}
				if err := assignListSlice(list, sl, vals.Elements); err != nil {
					return assignErrorToObject(err)
				}
				return NULL
			}
		}
		if err := assignIndexValue(ctx, false, value, args[0], args[1]); err != nil {
			return assignErrorToObject(err)
		}
		return NULL
	})
	methods["__delitem__"] = baseMethodArgs("__delitem__", 1, func(ctx context.Context, _ *object.Instance, value object.Object, args []object.Object) object.Object {
		if list, ok := value.(*object.List); ok {
			if sl, ok := args[0].(*object.Slice); ok {
				var start, end, step int64
				if sl.Start != nil {
					start = sl.Start.IntValue()
				}
				if sl.End != nil {
					end = sl.End.IntValue()
				}
				if sl.Step != nil {
					step = sl.Step.IntValue()
					if step == 0 {
						return errors.NewValueError("slice step cannot be zero")
					}
				}
				deleteListIndices(list, sliceDeleteIndices(int64(len(list.Elements)), start, end, step, sl.Start != nil, sl.End != nil, sl.Step != nil))
				return NULL
			}
		}
		return evalAdapter{}.DelItem(ctx, value, args[0])
	})
	methods["__len__"] = baseMethodArgs("__len__", 0, func(ctx context.Context, _ *object.Instance, value object.Object, _ []object.Object) object.Object {
		return callBuiltin(ctx, "len", value)
	})
	methods["__iter__"] = baseMethodArgs("__iter__", 0, func(ctx context.Context, _ *object.Instance, value object.Object, _ []object.Object) object.Object {
		return callBuiltin(ctx, "iter", value)
	})
	methods["__reversed__"] = baseMethodArgs("__reversed__", 0, func(ctx context.Context, _ *object.Instance, value object.Object, _ []object.Object) object.Object {
		return callBuiltin(ctx, "reversed", value)
	})
	methods["__contains__"] = baseMethodArgs("__contains__", 1, func(ctx context.Context, _ *object.Instance, value object.Object, args []object.Object) object.Object {
		return evalInOperator(ctx, args[0], value, GetEnvFromContext(ctx))
	})
	methods["__bool__"] = baseMethodArgs("__bool__", 0, func(ctx context.Context, _ *object.Instance, value object.Object, _ []object.Object) object.Object {
		b, errObj := evalTruthy(ctx, value, GetEnvFromContext(ctx))
		if errObj != nil {
			return errObj
		}
		return object.NewBoolean(b)
	})
	repr := baseMethodArgs("__repr__", 0, func(ctx context.Context, _ *object.Instance, value object.Object, _ []object.Object) object.Object {
		return callBuiltin(ctx, "repr", value)
	})
	methods["__repr__"] = repr
	// str() falls back to the instance's __repr__, which a subclass may
	// override, as object.__str__ does in Python.
	methods["__str__"] = baseMethodArgs("__str__", 0, func(ctx context.Context, self *object.Instance, _ object.Object, _ []object.Object) object.Object {
		return callBuiltin(ctx, "repr", self)
	})
	methods["__eq__"] = baseInfix("__eq__", ast.OpEq)
	methods["__ne__"] = baseInfix("__ne__", ast.OpNeq)

	if t == object.DICT_OBJ {
		methods["__or__"] = baseInfix("__or__", ast.OpBitOr)
		methods["__ior__"] = baseInPlace("__ior__", ast.OpBitOrEq)
	} else {
		methods["__lt__"] = baseInfix("__lt__", ast.OpLt)
		methods["__le__"] = baseInfix("__le__", ast.OpLte)
		methods["__gt__"] = baseInfix("__gt__", ast.OpGt)
		methods["__ge__"] = baseInfix("__ge__", ast.OpGte)
		methods["__add__"] = baseInfix("__add__", ast.OpAdd)
		methods["__mul__"] = baseInfix("__mul__", ast.OpMul)
		methods["__rmul__"] = baseInfix("__rmul__", ast.OpMul)
		methods["__iadd__"] = baseInPlace("__iadd__", ast.OpAddEq)
		methods["__imul__"] = baseInPlace("__imul__", ast.OpMulEq)
	}
	return &object.Class{Name: name, Methods: methods}
}

func unwrapAll(args []object.Object) []object.Object {
	out := make([]object.Object, len(args))
	for i, a := range args {
		out[i] = object.UnwrapBuiltin(a)
	}
	return out
}
