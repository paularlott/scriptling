package stdlib_test

import (
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/stdlib"
)

// Expected values were produced with CPython 3.
func TestStructPackUnpack(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import struct", []pyCase{
		{"integers", `struct.pack('<bBhHiIqQ?', -1, 255, -2, 65535, -3, 4294967295, -4, 9223372036854775807, True)`,
			`b'\xff\xff\xfe\xff\xff\xff\xfd\xff\xff\xff\xff\xff\xff\xff\xfc\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\x7f\x01'`},
		{"round trip", `struct.unpack('<bBhHiIqQ?', struct.pack('<bBhHiIqQ?', -1, 255, -2, 65535, -3, 4294967295, -4, 9223372036854775807, True))`,
			"(-1, 255, -2, 65535, -3, 4294967295, -4, 9223372036854775807, True)"},
		{"sign extension", `struct.unpack('<bhq', b'\xff\xfe\xff' + b'\xff' * 8)`, "(-1, -2, -1)"},
		{"big endian", `[struct.pack('!I', 1), struct.pack('>H', 258)]`, `[b'\x00\x00\x00\x01', b'\x01\x02']`},
		{"floats", `struct.pack('>fd', 1.5, -0.1)`, `b'?\xc0\x00\x00\xbf\xb9\x99\x99\x99\x99\x99\x9a'`},
		{"float int arg", `struct.unpack('<d', struct.pack('<d', 3))`, "(3.0,)"},
		{"half floats", `[struct.pack('>e', 0.1), struct.pack('<e', -2.5), struct.pack('>e', 6e-8), struct.pack('>e', 1e-10), struct.pack('>e', 65519.0)]`,
			`[b'.f', b'\x00\xc1', b'\x00\x01', b'\x00\x00', b'{\xff']`},
		{"half specials", `[struct.unpack('>e', b'\x00\x01')[0], struct.pack('>e', float('inf')), struct.unpack('>e', b'\x7c\x00')[0]]`,
			`[5.960464477539063e-08, b'|\x00', inf]`},
		{"strings", `[struct.pack('3s', b'a'), struct.pack('2s', b'abc'), struct.unpack('3s', b'xyz')]`, `[b'a\x00\x00', b'ab', (b'xyz',)]`},
		{"pascal", `[struct.pack('<3p', b'abcdef'), struct.unpack('<3p', b'\x09ab'), struct.pack('1p', b'x')]`, `[b'\x02ab', (b'ab',), b'\x00']`},
		{"pad and char", `struct.pack('<2x?c', 0, b'z')`, `b'\x00\x00\x00z'`},
		{"bool truthiness", `[struct.pack('?', [1]), struct.pack('?', ''), struct.unpack('??', b'\x00\x07')]`, `[b'\x01', b'\x00', (False, True)]`},
		{"bool as int", `struct.pack('<i', True)`, `b'\x01\x00\x00\x00'`},
		{"repeat counts", `struct.unpack('<3H', b'\x01\x00\x02\x00\x03\x00')`, "(1, 2, 3)"},
		{"whitespace", `struct.calcsize('< h  i ')`, "6"},
		{"bytes format", `struct.pack(b'<H', 1)`, `b'\x01\x00'`},
		{"zero count", `[struct.pack('0s', b'abc'), struct.unpack('0s', b''), struct.calcsize('0i')]`, `[b'', (b'',), 0]`},
	})
}

func TestStructCalcsize(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import struct", []pyCase{
		{"standard", `[struct.calcsize('=bhiq'), struct.calcsize('=3s2xH'), struct.calcsize('<l'), struct.calcsize('<q')]`, "[15, 7, 4, 8]"},
		// Native mode aligns each code to its size (64-bit, non-Windows).
		{"native alignment", `[struct.calcsize('@bhiq'), struct.calcsize('@ci'), struct.calcsize('@llh0l'), struct.calcsize('bhiq')]`, "[16, 8, 24, 16]"},
		{"native only codes", `[struct.calcsize('n'), struct.calcsize('N'), struct.calcsize('P')]`, "[8, 8, 8]"},
	})
}

func TestStructClass(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import struct\ns = struct.Struct('<2H')", []pyCase{
		{"attributes", `[s.format, s.size]`, "['<2H', 4]"},
		{"repr", `repr(s)`, "Struct('<2H')"},
		{"pack", `s.pack(1, 2)`, `b'\x01\x00\x02\x00'`},
		{"unpack", `s.unpack(b'\x01\x00\x02\x00')`, "(1, 2)"},
		{"unpack_from", `[s.unpack_from(b'xx\x01\x00\x02\x00', 2), s.unpack_from(b'xx\x01\x00\x02\x00', offset=2)]`, "[(1, 2), (1, 2)]"},
		{"iter_unpack", `list(s.iter_unpack(b'\x01\x00\x02\x00\x03\x00\x04\x00'))`, "[(1, 2), (3, 4)]"},
		{"isinstance", `isinstance(s, struct.Struct)`, "True"},
		{"bad format", pyErr(`struct.Struct('<Z')`), "struct.error: bad char in struct format"},
	})
}

func TestStructModuleIterAndOffsets(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import struct", []pyCase{
		{"iter_unpack", `[x for x in struct.iter_unpack('<B', b'\x01\x02\x03')]`, "[(1,), (2,), (3,)]"},
		{"negative offset", `struct.unpack_from('<H', b'abcdef', -2)`, "(26213,)"},
		{"offset too short", pyErr(`struct.unpack_from('<I', b'abc', 1)`),
			"struct.error: unpack_from requires a buffer of at least 5 bytes for unpacking 4 bytes at offset 1 (actual buffer size is 3)"},
		{"offset out of range", pyErr(`struct.unpack_from('<B', b'ab', -3)`), "struct.error: offset -3 out of range for 2-byte buffer"},
		{"offset past end", pyErr(`struct.unpack_from('<B', b'ab', 5)`), "struct.error: offset 5 out of range for 2-byte buffer"},
		{"iter wrong size", pyErr(`struct.iter_unpack('<H', b'abc')`), "struct.error: iterative unpacking requires a buffer of a multiple of 2 bytes"},
		{"iter zero size", pyErr(`struct.iter_unpack('', b'')`), "struct.error: cannot iteratively unpack with a struct of length 0"},
	})
}

// struct.error messages follow CPython's, and struct.error is catchable as
// such (and as Exception) but not as an unrelated error.
func TestStructErrors(t *testing.T) {
	runPyCases(t, newStdlibOnly, "import struct", []pyCase{
		{"byte range", pyErr(`struct.pack('b', 200)`), "struct.error: 'b' format requires -128 <= number <= 127"},
		{"ubyte range", pyErr(`struct.pack('B', -1)`), "struct.error: 'B' format requires 0 <= number <= 255"},
		{"int range", pyErr(`struct.pack('<i', 2**40)`), "struct.error: 'i' format requires -2147483648 <= number <= 2147483647"},
		{"uint range", pyErr(`struct.pack('<I', -1)`), "struct.error: 'I' format requires 0 <= number <= 4294967295"},
		{"bad char", pyErr(`struct.pack('z', 1)`), "struct.error: bad char in struct format"},
		{"native only", pyErr(`struct.calcsize('<P')`), "struct.error: bad char in struct format"},
		{"repeat without code", pyErr(`struct.calcsize('4')`), "struct.error: repeat count given without format specifier"},
		{"too many items", pyErr(`struct.pack('i', 1, 2)`), "struct.error: pack expected 1 items for packing (got 2)"},
		{"too few items", pyErr(`struct.pack('2i', 1)`), "struct.error: pack expected 2 items for packing (got 1)"},
		{"unpack size", pyErr(`struct.unpack('i', b'ab')`), "struct.error: unpack requires a buffer of 4 bytes"},
		{"not an int", pyErr(`struct.pack('i', 1.5)`), "struct.error: required argument is not an integer"},
		{"not a float", pyErr(`struct.pack('d', 'x')`), "struct.error: required argument is not a float"},
		{"char", pyErr(`struct.pack('c', b'ab')`), "struct.error: char format requires a bytes object of length 1"},
		{"s needs bytes", pyErr(`struct.pack('3s', 'abc')`), "struct.error: argument for 's' must be a bytes object"},
		{"half overflow", pyErr(`struct.pack('e', 1e6)`), "OverflowError: float too large to pack with e format"},
		{"float overflow", pyErr(`struct.pack('f', 1e300)`), "OverflowError: float too large to pack with f format"},
		{"unsigned 64-bit", pyErr(`struct.unpack('<Q', b'\xff' * 8)`) + ".startswith('OverflowError')", "True"},
		{"str buffer", pyErr(`struct.unpack('b', 'a')`), "TypeError: a bytes-like object is required, not 'str'"},
		{"catch struct.error", "try:\n    struct.pack('z')\n    r = 'none'\nexcept struct.error:\n    r = 'struct.error'\nr", "struct.error"},
		{"not caught as ValueError", "try:\n    try:\n        struct.pack('z')\n    except ValueError:\n        r = 'ValueError'\nexcept struct.error:\n    r = 'struct.error'\nr", "struct.error"},
		{"re.error is not struct.error", "import re\ntry:\n    try:\n        re.compile('(')\n    except struct.error:\n        r = 'wrong'\nexcept re.error:\n    r = 're.error'\nr", "re.error"},
		{"isinstance", "try:\n    struct.pack('z')\nexcept Exception as e:\n    r = isinstance(e, struct.error)\nr", "True"},
	})
}

// Repeat counts cannot be used to allocate past the interpreter's limits.
func TestStructLimits(t *testing.T) {
	newLimited := func() *scriptling.Scriptling {
		p := scriptling.New(scriptling.WithMaxValueBytes(1 << 16))
		stdlib.RegisterAll(p)
		return p
	}
	runPyCases(t, newLimited, "import struct", []pyCase{
		{"huge pad", pyErr(`struct.pack('2000000000x')`) + ".startswith('MemoryError')", "True"},
		{"huge string", pyErr(`struct.pack('100000s', b'')`) + ".startswith('MemoryError')", "True"},
		{"within limit", `len(struct.pack('60000x'))`, "60000"},
		{"size overflow", pyErr(`struct.calcsize('99999999999999999999q')`), "struct.error: total struct size too long"},
		{"size too long", pyErr(`struct.calcsize('2000000000q')`), "struct.error: total struct size too long"},
		{"many codes", pyErr(`struct.calcsize('1000000000i1000000000i1000000000i')`), "struct.error: total struct size too long"},
	})
	// A huge repeat count of values is refused before anything is built.
	p := newLimited()
	result, err := p.Eval("import struct\n" + pyErr("struct.unpack('500000000c', b'')"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := result.AsString(); !strings.HasPrefix(got, "struct.error: unpack requires a buffer") {
		t.Fatalf("got %s", got)
	}
}
