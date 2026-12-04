package stdlib

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
	"strconv"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// The struct library: Python's struct module, converting between values and
// packed binary data described by a format string.
//
// Scriptling ints are 64-bit, so the unsigned 64-bit codes (Q, and L, N, P
// where native size is 8 bytes) pack 0..2**63-1 and unpacking a value of
// 2**63 or more raises OverflowError rather than returning it.

// structErrorType is the exception type name struct.error raises with.
const structErrorType = "struct.error"

func structError(format string, args ...any) object.Object {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &object.Exception{Message: msg, ExceptionType: structErrorType, Raised: true}
}

// structErrorClass is struct.error.
var structErrorClass = object.RegisterExceptionClass(&object.Builtin{
	Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if err := errors.NoKwargs("error", kwargs); err != nil {
			return err
		}
		msg := ""
		if len(args) > 0 {
			msg = args[0].Inspect()
			if s, ok := args[0].(*object.String); ok {
				msg = s.StringValue()
			}
		}
		return &object.Exception{Message: msg, ExceptionType: structErrorType, Args: args}
	},
	HelpText: "error([message]) - The exception raised for a bad struct format or value",
	Repr:     "<class 'struct.error'>",
}, structErrorType)

// Native sizes. A C long is 4 bytes on Windows and on 32-bit platforms, 8
// elsewhere; size_t and pointers follow the word size.
var (
	structNativeLong = func() int {
		if runtime.GOOS == "windows" || strconv.IntSize == 32 {
			return 4
		}
		return 8
	}()
	structNativeWord = strconv.IntSize / 8
)

// structItem is one code of a compiled format: count items of size bytes
// each (or, for s and p, one item of count bytes) starting at offset.
type structItem struct {
	code   byte
	count  int
	size   int
	offset int
}

// structFmt is a compiled format.
type structFmt struct {
	format string
	order  binary.ByteOrder
	native bool // '@': native sizes and alignment
	items  []structItem
	size   int
	nvals  int // values packed or unpacked
}

// structCodeSize is the size of a code, and false for a code the mode does
// not have.
func structCodeSize(c byte, native bool) (int, bool) {
	switch c {
	case 'x', 'c', 'b', 'B', '?', 's', 'p':
		return 1, true
	case 'h', 'H', 'e':
		return 2, true
	case 'i', 'I', 'f':
		return 4, true
	case 'q', 'Q', 'd':
		return 8, true
	case 'l', 'L':
		if native {
			return structNativeLong, true
		}
		return 4, true
	case 'n', 'N', 'P':
		if native {
			return structNativeWord, true
		}
	}
	return 0, false
}

// structMaxSize bounds a format's total size before any allocation; the
// value limit is checked separately when a buffer is made.
const structMaxSize = math.MaxInt32

// compileStructFormat parses a format string.
func compileStructFormat(format string) (*structFmt, object.Object) {
	f := &structFmt{format: format, order: binary.NativeEndian, native: true}
	s := format
	if len(s) > 0 {
		switch s[0] {
		case '@':
			s = s[1:]
		case '=':
			f.native = false
			s = s[1:]
		case '<':
			f.native, f.order = false, binary.LittleEndian
			s = s[1:]
		case '>', '!':
			f.native, f.order = false, binary.BigEndian
			s = s[1:]
		}
	}
	size := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
			i++
			continue
		}
		count := 1
		if c >= '0' && c <= '9' {
			count = 0
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				count = count*10 + int(s[i]-'0')
				if count > structMaxSize {
					return nil, structError("total struct size too long")
				}
				i++
			}
			if i >= len(s) {
				return nil, structError("repeat count given without format specifier")
			}
			c = s[i]
		}
		i++
		itemSize, ok := structCodeSize(c, f.native)
		if !ok {
			return nil, structError("bad char in struct format")
		}
		if f.native {
			// Native mode aligns each code to its own size.
			if itemSize > 1 && size%itemSize != 0 {
				size += itemSize - size%itemSize
			}
		}
		total := int64(count) * int64(itemSize)
		if c == 's' || c == 'p' {
			total = int64(count)
		}
		if int64(size)+total > structMaxSize {
			return nil, structError("total struct size too long")
		}
		if c != 'x' {
			f.items = append(f.items, structItem{code: c, count: count, size: itemSize, offset: size})
			if c == 's' || c == 'p' {
				f.nvals++
			} else {
				f.nvals += count
			}
		}
		size += int(total)
		if len(f.items) > structMaxSize || f.nvals > structMaxSize {
			return nil, structError("total struct size too long")
		}
	}
	f.size = size
	return f, nil
}

// structFormatArg reads a format given as str or bytes.
func structFormatArg(o object.Object) (*structFmt, object.Object) {
	switch v := o.(type) {
	case *object.String:
		return compileStructFormat(v.StringValue())
	case *object.Bytes:
		return compileStructFormat(string(v.BytesValue()))
	}
	return nil, errors.NewTypeErrorTagged("Struct() argument 1 must be a str or bytes object, not %s", object.PythonTypeName(o))
}

// structBuffer reads a bytes argument to unpack.
func structBuffer(o object.Object) ([]byte, object.Object) {
	if b, ok := o.(*object.Bytes); ok {
		return b.BytesValue(), nil
	}
	return nil, errors.NewTypeErrorTagged("a bytes-like object is required, not '%s'", object.PythonTypeName(o))
}

// structIntArg reads an integer to pack (bool counts, as in Python).
func structIntArg(o object.Object) (int64, object.Object) {
	switch v := o.(type) {
	case *object.Integer:
		return v.IntValue(), nil
	case *object.Boolean:
		if v.BoolValue() {
			return 1, nil
		}
		return 0, nil
	}
	return 0, structError("required argument is not an integer")
}

func structFloatArg(o object.Object) (float64, object.Object) {
	switch v := o.(type) {
	case *object.Float:
		return v.FloatValue(), nil
	case *object.Integer:
		return float64(v.IntValue()), nil
	case *object.Boolean:
		if v.BoolValue() {
			return 1, nil
		}
		return 0, nil
	}
	return 0, structError("required argument is not a float")
}

// structIntRange returns the range of an integer code of the given size.
func structIntRange(c byte, size int) (lo, hi int64) {
	signed := c == 'b' || c == 'h' || c == 'i' || c == 'l' || c == 'q' || c == 'n'
	bits := uint(size * 8)
	if signed {
		if bits >= 64 {
			return math.MinInt64, math.MaxInt64
		}
		return -(1 << (bits - 1)), 1<<(bits-1) - 1
	}
	if bits >= 64 {
		return 0, math.MaxInt64
	}
	return 0, 1<<bits - 1
}

func structRangeError(c byte, lo, hi int64) object.Object {
	return structError("'%c' format requires %d <= number <= %d", c, lo, hi)
}

func (f *structFmt) putUint(dst []byte, size int, v uint64) {
	switch size {
	case 1:
		dst[0] = byte(v)
	case 2:
		f.order.PutUint16(dst, uint16(v))
	case 4:
		f.order.PutUint32(dst, uint32(v))
	case 8:
		f.order.PutUint64(dst, v)
	}
}

func (f *structFmt) getUint(src []byte, size int) uint64 {
	switch size {
	case 1:
		return uint64(src[0])
	case 2:
		return uint64(f.order.Uint16(src))
	case 4:
		return uint64(f.order.Uint32(src))
	}
	return f.order.Uint64(src)
}

// pack packs vals into a new buffer.
func (f *structFmt) pack(vals []object.Object) object.Object {
	if len(vals) != f.nvals {
		return structError("pack expected %d items for packing (got %d)", f.nvals, len(vals))
	}
	if errObj := object.CheckAllocFor("packed struct", int64(f.size)); errObj != nil {
		return errObj
	}
	buf := make([]byte, f.size)
	if errObj := f.packInto(buf, vals); errObj != nil {
		return errObj
	}
	return object.NewBytes(buf)
}

func (f *structFmt) packInto(buf []byte, vals []object.Object) object.Object {
	vi := 0
	for _, it := range f.items {
		switch it.code {
		case 's', 'p':
			b, ok := vals[vi].(*object.Bytes)
			if !ok {
				return structError("argument for '%c' must be a bytes object", it.code)
			}
			vi++
			data := b.BytesValue()
			dst := buf[it.offset : it.offset+it.count]
			if it.code == 's' {
				copy(dst, data)
				continue
			}
			if it.count == 0 {
				continue
			}
			n := min(len(data), it.count-1)
			copy(dst[1:], data[:n])
			dst[0] = byte(min(n, 255))
			continue
		}
		for k := 0; k < it.count; k++ {
			v := vals[vi]
			vi++
			dst := buf[it.offset+k*it.size:]
			switch it.code {
			case 'c':
				b, ok := v.(*object.Bytes)
				if !ok || b.Len() != 1 {
					return structError("char format requires a bytes object of length 1")
				}
				dst[0] = b.BytesValue()[0]
			case '?':
				if isTruthy(v) {
					dst[0] = 1
				} else {
					dst[0] = 0
				}
			case 'e', 'f', 'd':
				x, errObj := structFloatArg(v)
				if errObj != nil {
					return errObj
				}
				switch it.code {
				case 'd':
					f.order.PutUint64(dst, math.Float64bits(x))
				case 'f':
					y := float32(x)
					if math.IsInf(float64(y), 0) && !math.IsInf(x, 0) {
						return errors.NewOverflowError("float too large to pack with f format")
					}
					f.order.PutUint32(dst, math.Float32bits(y))
				case 'e':
					h, ok := float64ToHalf(x)
					if !ok {
						return errors.NewOverflowError("float too large to pack with e format")
					}
					f.order.PutUint16(dst, h)
				}
			default:
				n, errObj := structIntArg(v)
				if errObj != nil {
					return errObj
				}
				lo, hi := structIntRange(it.code, it.size)
				if n < lo || n > hi {
					return structRangeError(it.code, lo, hi)
				}
				f.putUint(dst, it.size, uint64(n))
			}
		}
	}
	return nil
}

// unpack unpacks buf, which must be exactly f.size bytes, into a tuple.
func (f *structFmt) unpack(buf []byte) object.Object {
	if errObj := object.CheckElements(int64(f.nvals)); errObj != nil {
		return errObj
	}
	out := make([]object.Object, 0, f.nvals)
	object.TrackSlice(out)
	for _, it := range f.items {
		switch it.code {
		case 's':
			b := make([]byte, it.count)
			copy(b, buf[it.offset:])
			out = append(out, object.NewBytes(b))
			continue
		case 'p':
			if it.count == 0 {
				out = append(out, object.NewBytes(nil))
				continue
			}
			n := min(int(buf[it.offset]), it.count-1)
			b := make([]byte, n)
			copy(b, buf[it.offset+1:])
			out = append(out, object.NewBytes(b))
			continue
		}
		for k := 0; k < it.count; k++ {
			src := buf[it.offset+k*it.size:]
			switch it.code {
			case 'c':
				out = append(out, object.NewBytes([]byte{src[0]}))
			case '?':
				out = append(out, object.NewBoolean(src[0] != 0))
			case 'd':
				out = append(out, object.NewFloat(math.Float64frombits(f.order.Uint64(src))))
			case 'f':
				out = append(out, object.NewFloat(float64(math.Float32frombits(f.order.Uint32(src)))))
			case 'e':
				out = append(out, object.NewFloat(halfToFloat64(f.order.Uint16(src))))
			default:
				u := f.getUint(src, it.size)
				lo, _ := structIntRange(it.code, it.size)
				if lo < 0 {
					// Sign-extend.
					shift := uint(64 - 8*it.size)
					out = append(out, object.NewInteger(int64(u<<shift)>>shift))
				} else {
					if u > math.MaxInt64 {
						return errors.NewOverflowError("'%c' value %d is too large for a 64-bit Scriptling int", it.code, u)
					}
					out = append(out, object.NewInteger(int64(u)))
				}
			}
		}
	}
	return &object.Tuple{Elements: out}
}

func (f *structFmt) unpackExact(bufObj object.Object) object.Object {
	buf, errObj := structBuffer(bufObj)
	if errObj != nil {
		return errObj
	}
	if len(buf) != f.size {
		return structError("unpack requires a buffer of %d bytes", f.size)
	}
	return f.unpack(buf)
}

func (f *structFmt) unpackFrom(bufObj, offObj object.Object) object.Object {
	buf, errObj := structBuffer(bufObj)
	if errObj != nil {
		return errObj
	}
	offset := int64(0)
	if offObj != nil {
		o, ok := offObj.(*object.Integer)
		if !ok {
			return errors.NewTypeErrorTagged("'%s' object cannot be interpreted as an integer", object.PythonTypeName(offObj))
		}
		offset = o.IntValue()
	}
	n := int64(len(buf))
	if offset < 0 {
		if offset+n < 0 {
			return structError("offset %d out of range for %d-byte buffer", offset, n)
		}
		offset += n
	}
	if n-offset < int64(f.size) {
		if offset > n {
			return structError("offset %d out of range for %d-byte buffer", offset, n)
		}
		return structError("unpack_from requires a buffer of at least %d bytes for unpacking %d bytes at offset %d (actual buffer size is %d)", int64(f.size)+offset, f.size, offset, n)
	}
	return f.unpack(buf[offset : offset+int64(f.size)])
}

// iterUnpack returns an iterator over the f.size chunks of the buffer.
func (f *structFmt) iterUnpack(ctx context.Context, bufObj object.Object) object.Object {
	buf, errObj := structBuffer(bufObj)
	if errObj != nil {
		return errObj
	}
	if f.size == 0 {
		return structError("cannot iteratively unpack with a struct of length 0")
	}
	if len(buf)%f.size != 0 {
		return structError("iterative unpacking requires a buffer of a multiple of %d bytes", f.size)
	}
	pos := 0
	return object.NewIterator(func() (object.Object, bool) {
		if pos+f.size > len(buf) {
			return nil, false
		}
		if errObj := libutil.CancelledError(ctx); errObj != nil {
			pos = len(buf)
			return errObj, true
		}
		chunk := buf[pos : pos+f.size]
		pos += f.size
		return f.unpack(chunk), true
	})
}

// float64ToHalf converts to IEEE 754 binary16 with round-half-to-even, as
// Python's PyFloat_Pack2 does; ok is false when x is finite but too large.
func float64ToHalf(x float64) (uint16, bool) {
	bits := math.Float64bits(x)
	sign := uint16(bits>>48) & 0x8000
	if math.IsNaN(x) {
		return sign | 0x7e00, true
	}
	ax := math.Abs(x)
	if math.IsInf(x, 0) {
		return sign | 0x7c00, true
	}
	if ax == 0 {
		return sign, true
	}
	// Work in units of the smallest subnormal, 2**-24.
	const minSub = 1.0 / (1 << 24)
	if ax < 1.0/(1<<14) {
		// Subnormal (or rounds up to the smallest normal).
		m := math.RoundToEven(ax / minSub)
		return sign | uint16(m), true
	}
	frac, exp := math.Frexp(ax) // ax = frac * 2**exp, frac in [0.5, 1)
	e := exp - 1                // ax = (2*frac) * 2**e
	m := math.RoundToEven((2*frac - 1) * 1024)
	if m == 1024 {
		m = 0
		e++
	}
	if e > 15 {
		return 0, false
	}
	return sign | uint16(e+15)<<10 | uint16(m), true
}

func halfToFloat64(h uint16) float64 {
	sign := 1.0
	if h&0x8000 != 0 {
		sign = -1
	}
	e := int(h>>10) & 0x1f
	m := float64(h & 0x3ff)
	switch e {
	case 0:
		return sign * math.Ldexp(m, -24)
	case 0x1f:
		if m == 0 {
			return math.Inf(int(sign))
		}
		return math.NaN()
	}
	return sign * math.Ldexp(1+m/1024, e-15)
}

// structFuncFmt reads the format argument of a module-level function.
func structFuncFmt(name string, args []object.Object, min int) (*structFmt, object.Object) {
	if len(args) < min {
		return nil, errors.NewTypeErrorTagged("%s() missing required argument 'format' (pos 1)", name)
	}
	return structFormatArg(args[0])
}

// ---------------------------------------------------------------------------
// Struct class

const structField = "_struct"

func structOf(obj object.Object) (*structFmt, object.Object) {
	inst, ok := obj.(*object.Instance)
	if ok {
		if w, ok := inst.Field(structField).(*object.ClientWrapper); ok {
			if f, ok := w.Client.(*structFmt); ok {
				return f, nil
			}
		}
	}
	return nil, errors.NewTypeErrorTagged("descriptor requires a 'struct.Struct' object")
}

// structMethod adapts a Struct method body; nargs < 0 skips the count check.
func structMethod(name string, nargs int, fn func(ctx context.Context, f *structFmt, args []object.Object) object.Object) *object.Builtin {
	return &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if err := errors.NoKwargs(name, kwargs); err != nil {
			return err
		}
		if len(args) < 1 {
			return errors.NewTypeErrorTagged("%s() needs a Struct", name)
		}
		if nargs >= 0 && len(args)-1 != nargs {
			return errors.NewTypeErrorTagged("%s() takes exactly %d argument(s) (%d given)", name, nargs, len(args)-1)
		}
		f, errObj := structOf(args[0])
		if errObj != nil {
			return errObj
		}
		return fn(ctx, f, args[1:])
	}}
}

// StructClass is struct.Struct: a compiled format.
var StructClass = &object.Class{
	Name: "Struct",
	Methods: map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if kwargs.Len() > 0 {
					if err := errors.CheckKwargs("Struct", kwargs, "format"); err != nil {
						return err
					}
				}
				if len(args) < 1 {
					return errors.NewTypeErrorTagged("Struct.__init__ needs a Struct")
				}
				self, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("Struct.__init__ needs a Struct")
				}
				var fmtObj object.Object
				switch {
				case len(args) == 2 && !kwargs.Has("format"):
					fmtObj = args[1]
				case len(args) == 1 && kwargs.Has("format"):
					fmtObj = kwargs.Get("format")
				default:
					return errors.NewTypeErrorTagged("Struct() takes exactly 1 argument (%d given)", len(args)-1+kwargs.Len())
				}
				f, errObj := structFormatArg(fmtObj)
				if errObj != nil {
					return errObj
				}
				self.SetField(structField, &object.ClientWrapper{TypeName: "Struct", Client: f})
				self.SetField("format", object.NewString(f.format))
				self.SetField("size", object.NewInteger(int64(f.size)))
				return &object.Null{}
			},
			HelpText: `Struct(format) - A compiled struct format

Has the attributes format and size, and the methods pack, unpack,
unpack_from and iter_unpack, which work as the module functions of the same
name do with this format.`,
		},
		"pack": structMethod("pack", -1, func(ctx context.Context, f *structFmt, args []object.Object) object.Object {
			return f.pack(args)
		}),
		"unpack": structMethod("unpack", 1, func(ctx context.Context, f *structFmt, args []object.Object) object.Object {
			return f.unpackExact(args[0])
		}),
		"unpack_from": &object.Builtin{Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if kwargs.Len() > 0 {
				if err := errors.CheckKwargs("unpack_from", kwargs, "buffer", "offset"); err != nil {
					return err
				}
			}
			if len(args) < 1 {
				return errors.NewTypeErrorTagged("unpack_from() needs a Struct")
			}
			f, errObj := structOf(args[0])
			if errObj != nil {
				return errObj
			}
			buf, off, errObj := structBufferOffsetArgs("unpack_from", args[1:], kwargs)
			if errObj != nil {
				return errObj
			}
			return f.unpackFrom(buf, off)
		}},
		"iter_unpack": structMethod("iter_unpack", 1, func(ctx context.Context, f *structFmt, args []object.Object) object.Object {
			return f.iterUnpack(ctx, args[0])
		}),
		"__repr__": structMethod("__repr__", 0, func(ctx context.Context, f *structFmt, args []object.Object) object.Object {
			return object.NewString("Struct(" + object.ReprString(f.format) + ")")
		}),
	},
}

// structBufferOffsetArgs binds unpack_from's (buffer, offset=0).
func structBufferOffsetArgs(name string, args []object.Object, kwargs object.Kwargs) (object.Object, object.Object, object.Object) {
	if len(args) > 2 {
		return nil, nil, errors.NewTypeErrorTagged("%s() takes at most 2 arguments (%d given)", name, len(args))
	}
	var buf, off object.Object
	if len(args) >= 1 {
		buf = args[0]
		if kwargs.Has("buffer") {
			return nil, nil, newArgTypeError("argument for %s() given by name ('buffer') and position (1)", name)
		}
	} else {
		buf = kwargs.Get("buffer")
	}
	if len(args) == 2 {
		off = args[1]
		if kwargs.Has("offset") {
			return nil, nil, newArgTypeError("argument for %s() given by name ('offset') and position (2)", name)
		}
	} else {
		off = kwargs.Get("offset")
	}
	if buf == nil {
		return nil, nil, errors.NewTypeErrorTagged("%s() missing required argument 'buffer'", name)
	}
	return buf, off, nil
}

// StructLibrary is Python's struct module.
var StructLibrary = object.NewLibrary(StructLibraryName, map[string]*object.Builtin{
	"pack": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs("pack", kwargs); err != nil {
				return err
			}
			f, errObj := structFuncFmt("pack", args, 1)
			if errObj != nil {
				return errObj
			}
			return f.pack(args[1:])
		},
		HelpText: `pack(format, v1, v2, ...) - Pack values into bytes

Packs the values as the format describes and returns the bytes.

Parameters:
  format  The struct format, e.g. "<HHI" or ">4sd"
  v1...   One value per format item (none for x pad bytes)

Returns:
  bytes

Raises:
  struct.error  Bad format, wrong number of values or a value out of range

Example:
  import struct
  struct.pack("<hI", -2, 7)   # b'\xfe\xff\x07\x00\x00\x00'`,
	},
	"unpack": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs("unpack", kwargs); err != nil {
				return err
			}
			if err := errors.ExactArgs(args, 2); err != nil {
				return err
			}
			f, errObj := structFormatArg(args[0])
			if errObj != nil {
				return errObj
			}
			return f.unpackExact(args[1])
		},
		HelpText: `unpack(format, buffer) - Unpack bytes into a tuple

The buffer must be exactly calcsize(format) bytes long.

Parameters:
  format  The struct format
  buffer  bytes to unpack

Returns:
  tuple - One value per format item

Raises:
  struct.error  Bad format or a buffer of the wrong size

Example:
  import struct
  struct.unpack("<hI", b"\xfe\xff\x07\x00\x00\x00")   # (-2, 7)`,
	},
	"unpack_from": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if kwargs.Len() > 0 {
				if err := errors.CheckKwargs("unpack_from", kwargs, "buffer", "offset"); err != nil {
					return err
				}
			}
			f, errObj := structFuncFmt("unpack_from", args, 1)
			if errObj != nil {
				return errObj
			}
			buf, off, errObj := structBufferOffsetArgs("unpack_from", args[1:], kwargs)
			if errObj != nil {
				return errObj
			}
			return f.unpackFrom(buf, off)
		},
		HelpText: `unpack_from(format, buffer, offset=0) - Unpack from a position in a buffer

Unpacks calcsize(format) bytes starting at offset (negative counts from the
end). The buffer may be longer than that.

Parameters:
  format  The struct format
  buffer  bytes to unpack from
  offset  Where to start (default 0)

Returns:
  tuple

Raises:
  struct.error  Bad format, or too few bytes after offset`,
	},
	"iter_unpack": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs("iter_unpack", kwargs); err != nil {
				return err
			}
			if err := errors.ExactArgs(args, 2); err != nil {
				return err
			}
			f, errObj := structFormatArg(args[0])
			if errObj != nil {
				return errObj
			}
			return f.iterUnpack(ctx, args[1])
		},
		HelpText: `iter_unpack(format, buffer) - Iterate over equal-sized records

Returns an iterator yielding one tuple per calcsize(format) bytes of buffer,
whose length must be a multiple of that size.

Parameters:
  format  The struct format of one record
  buffer  bytes holding the records

Returns:
  iterator of tuples

Raises:
  struct.error  Bad format, or a buffer that is not a whole number of records`,
	},
	"calcsize": {
		Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
			if err := errors.NoKwargs("calcsize", kwargs); err != nil {
				return err
			}
			if err := errors.ExactArgs(args, 1); err != nil {
				return err
			}
			f, errObj := structFormatArg(args[0])
			if errObj != nil {
				return errObj
			}
			return object.NewInteger(int64(f.size))
		},
		HelpText: `calcsize(format) - The size in bytes of the struct a format describes

Parameters:
  format  The struct format

Returns:
  int

Raises:
  struct.error  Bad format

Example:
  import struct
  struct.calcsize("<hI")   # 6
  struct.calcsize("@hI")   # 8 (native alignment)`,
	},
}, map[string]object.Object{
	"Struct": StructClass,
	"error":  structErrorClass,
}, "Pack and unpack binary data (Python's struct module)")
