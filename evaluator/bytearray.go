package evaluator

import (
	"context"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
)

// bytearray: a mutable sequence of bytes. An instance of bytearrayClass keeps
// its bytes in a *byteArray (its native data). The read-only methods (find,
// decode, hex, split, ...) are the bytes methods run on a copy; those that
// give back bytes give back a bytearray, as in Python.

type byteArray struct {
	b []byte
}

var bytearrayClass *object.Class

func init() {
	bytearrayClass = newBytearrayClass()
	builtins["bytearray"] = &object.Builtin{
		Fn: bytearrayConstructor,
		HelpText: `bytearray([source[, encoding[, errors]]]) - A mutable sequence of bytes

bytearray() is empty; bytearray(n) is n zero bytes; bytearray(b"...") or
bytearray(iterable of ints 0-255) copies them; bytearray("text", "utf-8")
encodes a string. Supports indexing, slicing, item and slice assignment,
del, +=, append, extend, insert, pop, remove, clear, reverse, copy and the
read-only bytes methods (decode, hex, find, split, ...). Use bytes(ba) to
pass it to a function that needs bytes.`,
	}
	// isinstance(x, bytearray); this runs after the init that builds the map.
	typeBuiltins[builtins["bytearray"]] = "bytearray"
}

// CloneNative gives a copy of the bytes, for copy.copy and copy.deepcopy.
func (ba *byteArray) CloneNative() any {
	return &byteArray{b: append([]byte(nil), ba.b...)}
}

// newBytearray returns a bytearray holding b (not copied).
func newBytearray(b []byte) *object.Instance {
	inst := object.NewInstance(bytearrayClass)
	inst.NativeData = &byteArray{b: b}
	return inst
}

// bytearrayOf returns the byteArray of a bytearray, or nil.
func bytearrayOf(obj object.Object) *byteArray {
	if inst, ok := obj.(*object.Instance); ok {
		if ba, ok := inst.NativeData.(*byteArray); ok {
			return ba
		}
	}
	return nil
}

// bytesLike returns the bytes of a bytes or bytearray value.
func bytesLike(obj object.Object) ([]byte, bool) {
	if b, ok := obj.(*object.Bytes); ok {
		return b.BytesValue(), true
	}
	if ba := bytearrayOf(obj); ba != nil {
		return ba.b, true
	}
	return nil, false
}

// toByteSlice converts what bytes() accepts (bytes, bytearray, an iterable of
// ints, a str with an encoding) into a new []byte.
func toByteSlice(ctx context.Context, kwargs object.Kwargs, args ...object.Object) ([]byte, object.Object) {
	if len(args) == 1 && kwargs.Len() == 0 {
		if b, ok := bytesLike(args[0]); ok {
			return append([]byte(nil), b...), nil
		}
	}
	r := bytesConstructorFn(ctx, kwargs, args...)
	if b, ok := r.(*object.Bytes); ok {
		return append([]byte(nil), b.BytesValue()...), nil
	}
	return nil, r
}

func bytearrayConstructor(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
	if len(args) == 0 && kwargs.Len() == 0 {
		return newBytearray(nil)
	}
	b, errObj := toByteSlice(ctx, kwargs, args...)
	if errObj != nil {
		return errObj
	}
	return newBytearray(b)
}

// grow checks that a bytearray may hold n bytes.
func (ba *byteArray) grow(n int) object.Object {
	return checkSize("bytearray", int64(n))
}

// byteValue reads an int 0-255 for item assignment, append and insert.
func byteValue(obj object.Object) (byte, object.Object) {
	v, errObj := boolAsInt(obj).AsInt()
	if errObj != nil {
		return 0, errors.NewTypeErrorTagged("'%s' object cannot be interpreted as an integer", getTypeName(obj))
	}
	if v < 0 || v > 255 {
		return 0, errors.NewValueError("byte must be in range(0, 256)")
	}
	return byte(v), nil
}

// normIndex resolves a possibly negative index into [0, n).
func normIndex(i int64, n int) (int, bool) {
	if i < 0 {
		i += int64(n)
	}
	if i < 0 || i >= int64(n) {
		return 0, false
	}
	return int(i), true
}

// sliceRange gives the indices a slice selects in a sequence of length n.
func sliceRange(sl *object.Slice, n int) ([]int, object.Object) {
	length := int64(n)
	step := int64(1)
	if sl.Step != nil {
		step = sl.Step.IntValue()
		if step == 0 {
			return nil, errors.NewValueError("slice step cannot be zero")
		}
	}
	var start, stop int64
	clamp := func(v *object.Integer, def int64) int64 {
		if v == nil {
			return def
		}
		x := v.IntValue()
		if x < 0 {
			x += length
		}
		if step > 0 {
			return max(0, min(x, length))
		}
		return max(-1, min(x, length-1))
	}
	if step > 0 {
		start, stop = clamp(sl.Start, 0), clamp(sl.End, length)
	} else {
		start, stop = clamp(sl.Start, length-1), clamp(sl.End, -1)
	}
	var out []int
	for i := start; (step > 0 && i < stop) || (step < 0 && i > stop); i += step {
		out = append(out, int(i))
	}
	return out, nil
}

func bytearrayMethod(name string, fn func(ctx context.Context, self *object.Instance, ba *byteArray, args []object.Object, kwargs object.Kwargs) object.Object) *object.Builtin {
	return &object.Builtin{
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if len(args) == 0 {
				return errors.NewTypeErrorTagged("descriptor '%s' of 'bytearray' object needs an argument", name)
			}
			ba := bytearrayOf(args[0])
			if ba == nil {
				return errors.NewTypeErrorTagged("descriptor '%s' requires a 'bytearray' object but received a '%s'", name, getTypeName(args[0]))
			}
			return fn(ctx, args[0].(*object.Instance), ba, args[1:], kwargs)
		},
		HelpText: "bytearray." + name,
	}
}

func bytearrayArgs(name string, minArgs, maxArgs int, fn func(ctx context.Context, self *object.Instance, ba *byteArray, args []object.Object) object.Object) *object.Builtin {
	return bytearrayMethod(name, func(ctx context.Context, self *object.Instance, ba *byteArray, args []object.Object, kwargs object.Kwargs) object.Object {
		if err := errors.NoKwargs(name, kwargs); err != nil {
			return err
		}
		if len(args) < minArgs || len(args) > maxArgs {
			if minArgs == maxArgs {
				return errors.NewTypeErrorTagged("%s() takes exactly %d argument(s) (%d given)", name, minArgs, len(args))
			}
			return errors.NewTypeErrorTagged("%s() takes from %d to %d arguments (%d given)", name, minArgs, maxArgs, len(args))
		}
		return fn(ctx, self, ba, args)
	})
}

// asBytearrayResult turns bytes in a bytes method's result into bytearrays,
// one level into a list or tuple (split, partition).
func asBytearrayResult(r object.Object) object.Object {
	switch v := r.(type) {
	case *object.Bytes:
		return newBytearray(append([]byte(nil), v.BytesValue()...))
	case *object.List:
		for i, e := range v.Elements {
			if b, ok := e.(*object.Bytes); ok {
				v.Elements[i] = newBytearray(append([]byte(nil), b.BytesValue()...))
			}
		}
	case *object.Tuple:
		elems := make([]object.Object, len(v.Elements))
		for i, e := range v.Elements {
			elems[i] = e
			if b, ok := e.(*object.Bytes); ok {
				elems[i] = newBytearray(append([]byte(nil), b.BytesValue()...))
			}
		}
		return &object.Tuple{Elements: elems}
	}
	return r
}

// bytesForCompare gives the other operand of a comparison or concatenation
// as bytes, unwrapping a bytearray.
func bytesOperand(obj object.Object) object.Object {
	if ba := bytearrayOf(obj); ba != nil {
		return object.NewBytes(ba.b)
	}
	return obj
}

func newBytearrayClass() *object.Class {
	m := map[string]object.Object{}

	// Read-only bytes methods, run on a copy of the bytes.
	for _, name := range builtinMethodNames[object.BYTES_OBJ] {
		methodName := name
		m[methodName] = bytearrayMethod(methodName, func(ctx context.Context, _ *object.Instance, ba *byteArray, args []object.Object, kwargs object.Kwargs) object.Object {
			for i, a := range args {
				args[i] = bytesOperand(a)
			}
			r := callStringMethodWithKeywords(ctx, object.NewBytes(append([]byte(nil), ba.b...)), methodName, args, kwargs, GetEnvFromContext(ctx))
			return asBytearrayResult(r)
		})
	}

	m["append"] = bytearrayArgs("append", 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		v, errObj := byteValue(args[0])
		if errObj != nil {
			return errObj
		}
		if errObj := ba.grow(len(ba.b) + 1); errObj != nil {
			return errObj
		}
		ba.b = append(ba.b, v)
		return NULL
	})
	m["extend"] = bytearrayArgs("extend", 1, 1, func(ctx context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		if _, isStr := args[0].(*object.String); isStr {
			return errors.NewTypeErrorTagged("expected iterable of integers; got: 'str'")
		}
		more, errObj := toByteSlice(ctx, object.NewKwargs(nil), args[0])
		if errObj != nil {
			return errObj
		}
		if errObj := ba.grow(len(ba.b) + len(more)); errObj != nil {
			return errObj
		}
		ba.b = append(ba.b, more...)
		return NULL
	})
	m["insert"] = bytearrayArgs("insert", 2, 2, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		i, errObj := args[0].AsInt()
		if errObj != nil {
			return errObj
		}
		v, errObj := byteValue(args[1])
		if errObj != nil {
			return errObj
		}
		if errObj := ba.grow(len(ba.b) + 1); errObj != nil {
			return errObj
		}
		n := int64(len(ba.b))
		if i < 0 {
			i = max(0, i+n)
		}
		i = min(i, n)
		ba.b = append(ba.b, 0)
		copy(ba.b[i+1:], ba.b[i:])
		ba.b[i] = v
		return NULL
	})
	m["pop"] = bytearrayArgs("pop", 0, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		if len(ba.b) == 0 {
			return errors.NewIndexError("pop from empty bytearray")
		}
		idx := int64(-1)
		if len(args) == 1 {
			v, errObj := args[0].AsInt()
			if errObj != nil {
				return errObj
			}
			idx = v
		}
		i, ok := normIndex(idx, len(ba.b))
		if !ok {
			return errors.NewIndexError("pop index out of range")
		}
		v := ba.b[i]
		ba.b = append(ba.b[:i], ba.b[i+1:]...)
		return object.NewInteger(int64(v))
	})
	m["remove"] = bytearrayArgs("remove", 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		v, errObj := byteValue(args[0])
		if errObj != nil {
			return errObj
		}
		for i, c := range ba.b {
			if c == v {
				ba.b = append(ba.b[:i], ba.b[i+1:]...)
				return NULL
			}
		}
		return errors.NewValueError("value not found in bytearray")
	})
	m["clear"] = bytearrayArgs("clear", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		ba.b = ba.b[:0]
		return NULL
	})
	m["reverse"] = bytearrayArgs("reverse", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		for i, j := 0, len(ba.b)-1; i < j; i, j = i+1, j-1 {
			ba.b[i], ba.b[j] = ba.b[j], ba.b[i]
		}
		return NULL
	})
	m["copy"] = bytearrayArgs("copy", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		return newBytearray(append([]byte(nil), ba.b...))
	})

	m["__len__"] = bytearrayArgs("__len__", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		return object.NewInteger(int64(len(ba.b)))
	})
	m["__bool__"] = bytearrayArgs("__bool__", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		return object.NewBoolean(len(ba.b) > 0)
	})
	m["__getitem__"] = bytearrayArgs("__getitem__", 1, 1, func(ctx context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		if sl, ok := args[0].(*object.Slice); ok {
			idx, errObj := sliceRange(sl, len(ba.b))
			if errObj != nil {
				return errObj
			}
			out := make([]byte, len(idx))
			for k, i := range idx {
				out[k] = ba.b[i]
			}
			return newBytearray(out)
		}
		i, errObj := boolAsInt(args[0]).AsInt()
		if errObj != nil {
			return errors.NewTypeErrorTagged("bytearray indices must be integers or slices, not %s", getTypeName(args[0]))
		}
		n, ok := normIndex(i, len(ba.b))
		if !ok {
			return errors.NewIndexError("bytearray index out of range")
		}
		return object.NewInteger(int64(ba.b[n]))
	})
	m["__setitem__"] = bytearrayArgs("__setitem__", 2, 2, func(ctx context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		if sl, ok := args[0].(*object.Slice); ok {
			if _, isInt := boolAsInt(args[1]).(*object.Integer); isInt {
				return errors.NewTypeErrorTagged("can assign only bytes, buffers, or iterables of ints in range(0, 256)")
			}
			vals, errObj := toByteSlice(ctx, object.NewKwargs(nil), args[1])
			if errObj != nil {
				return errObj
			}
			step := int64(1)
			if sl.Step != nil {
				step = sl.Step.IntValue()
			}
			if step == 1 {
				n := int64(len(ba.b))
				norm := func(v *object.Integer, def int64) int64 {
					if v == nil {
						return def
					}
					x := v.IntValue()
					if x < 0 {
						x += n
					}
					return max(0, min(x, n))
				}
				start, stop := norm(sl.Start, 0), norm(sl.End, n)
				stop = max(stop, start)
				if errObj := ba.grow(len(ba.b) - int(stop-start) + len(vals)); errObj != nil {
					return errObj
				}
				out := make([]byte, 0, len(ba.b)-int(stop-start)+len(vals))
				out = append(out, ba.b[:start]...)
				out = append(out, vals...)
				out = append(out, ba.b[stop:]...)
				ba.b = out
				return NULL
			}
			idx, errObj := sliceRange(sl, len(ba.b))
			if errObj != nil {
				return errObj
			}
			if len(idx) != len(vals) {
				return errors.NewValueError("attempt to assign bytes of size %d to extended slice of size %d", len(vals), len(idx))
			}
			for k, i := range idx {
				ba.b[i] = vals[k]
			}
			return NULL
		}
		i, errObj := boolAsInt(args[0]).AsInt()
		if errObj != nil {
			return errors.NewTypeErrorTagged("bytearray indices must be integers or slices, not %s", getTypeName(args[0]))
		}
		n, ok := normIndex(i, len(ba.b))
		if !ok {
			return errors.NewIndexError("bytearray index out of range")
		}
		v, errObj := byteValue(args[1])
		if errObj != nil {
			return errObj
		}
		ba.b[n] = v
		return NULL
	})
	m["__delitem__"] = bytearrayArgs("__delitem__", 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		if sl, ok := args[0].(*object.Slice); ok {
			idx, errObj := sliceRange(sl, len(ba.b))
			if errObj != nil {
				return errObj
			}
			drop := make(map[int]bool, len(idx))
			for _, i := range idx {
				drop[i] = true
			}
			out := ba.b[:0]
			for i, c := range ba.b {
				if !drop[i] {
					out = append(out, c)
				}
			}
			ba.b = out
			return NULL
		}
		i, errObj := boolAsInt(args[0]).AsInt()
		if errObj != nil {
			return errors.NewTypeErrorTagged("bytearray indices must be integers or slices, not %s", getTypeName(args[0]))
		}
		n, ok := normIndex(i, len(ba.b))
		if !ok {
			return errors.NewIndexError("bytearray index out of range")
		}
		ba.b = append(ba.b[:n], ba.b[n+1:]...)
		return NULL
	})
	m["__iter__"] = bytearrayArgs("__iter__", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		i := 0
		return object.NewIterator(func() (object.Object, bool) {
			if i >= len(ba.b) {
				return nil, false
			}
			v := ba.b[i]
			i++
			return object.NewInteger(int64(v)), true
		})
	})
	m["__contains__"] = bytearrayArgs("__contains__", 1, 1, func(ctx context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		return evalInOperator(ctx, bytesOperand(args[0]), object.NewBytes(ba.b), GetEnvFromContext(ctx))
	})
	compare := func(name string, test func(c int) bool) *object.Builtin {
		return bytearrayArgs(name, 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
			other, ok := bytesLike(args[0])
			if !ok {
				if name == "__eq__" {
					return FALSE
				}
				if name == "__ne__" {
					return TRUE
				}
				return notImplementedValue
			}
			c := 0
			switch {
			case string(ba.b) < string(other):
				c = -1
			case string(ba.b) > string(other):
				c = 1
			}
			return object.NewBoolean(test(c))
		})
	}
	m["__eq__"] = compare("__eq__", func(c int) bool { return c == 0 })
	m["__ne__"] = compare("__ne__", func(c int) bool { return c != 0 })
	m["__lt__"] = compare("__lt__", func(c int) bool { return c < 0 })
	m["__le__"] = compare("__le__", func(c int) bool { return c <= 0 })
	m["__gt__"] = compare("__gt__", func(c int) bool { return c > 0 })
	m["__ge__"] = compare("__ge__", func(c int) bool { return c >= 0 })
	m["__add__"] = bytearrayArgs("__add__", 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		other, ok := bytesLike(args[0])
		if !ok {
			return errors.NewTypeErrorTagged("can't concat %s to bytearray", getTypeName(args[0]))
		}
		if errObj := ba.grow(len(ba.b) + len(other)); errObj != nil {
			return errObj
		}
		out := make([]byte, 0, len(ba.b)+len(other))
		return newBytearray(append(append(out, ba.b...), other...))
	})
	m["__radd__"] = bytearrayArgs("__radd__", 1, 1, func(_ context.Context, _ *object.Instance, ba *byteArray, args []object.Object) object.Object {
		// b"..." + bytearray(...) is bytes, the left operand's type.
		other, ok := bytesLike(args[0])
		if !ok {
			return notImplementedValue
		}
		if errObj := ba.grow(len(ba.b) + len(other)); errObj != nil {
			return errObj
		}
		out := make([]byte, 0, len(ba.b)+len(other))
		return object.NewBytes(append(append(out, other...), ba.b...))
	})
	m["__iadd__"] = bytearrayArgs("__iadd__", 1, 1, func(_ context.Context, self *object.Instance, ba *byteArray, args []object.Object) object.Object {
		other, ok := bytesLike(args[0])
		if !ok {
			return errors.NewTypeErrorTagged("can't concat %s to bytearray", getTypeName(args[0]))
		}
		if errObj := ba.grow(len(ba.b) + len(other)); errObj != nil {
			return errObj
		}
		ba.b = append(ba.b, other...)
		return self
	})
	repeat := func(name string, inPlace bool) *object.Builtin {
		return bytearrayArgs(name, 1, 1, func(_ context.Context, self *object.Instance, ba *byteArray, args []object.Object) object.Object {
			k, errObj := boolAsInt(args[0]).AsInt()
			if errObj != nil {
				return errors.NewTypeErrorTagged("can't multiply sequence by non-int of type '%s'", getTypeName(args[0]))
			}
			k = max(k, 0)
			if len(ba.b) > 0 && k > int64(absoluteMaxBytes)/int64(len(ba.b)) {
				return object.NewMemoryError("bytearray too large")
			}
			if errObj := ba.grow(len(ba.b) * int(k)); errObj != nil {
				return errObj
			}
			out := make([]byte, 0, len(ba.b)*int(k))
			for ; k > 0; k-- {
				out = append(out, ba.b...)
			}
			if inPlace {
				ba.b = out
				return self
			}
			return newBytearray(out)
		})
	}
	m["__mul__"] = repeat("__mul__", false)
	m["__rmul__"] = repeat("__rmul__", false)
	m["__imul__"] = repeat("__imul__", true)
	repr := bytearrayArgs("__repr__", 0, 0, func(_ context.Context, _ *object.Instance, ba *byteArray, _ []object.Object) object.Object {
		return object.NewString("bytearray(" + object.NewBytes(ba.b).Inspect() + ")")
	})
	m["__repr__"] = repr
	m["__str__"] = repr
	return &object.Class{Name: "bytearray", Methods: m}
}
