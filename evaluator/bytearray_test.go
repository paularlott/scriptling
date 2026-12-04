package evaluator

import (
	"strings"
	"testing"
)

func TestBytearray(t *testing.T) {
	r, err := evalInEnv(t, `
b = bytearray(b"hello")
b[0] = 72
b += b" world"
b.append(33)
b.extend([10])
b.insert(0, 62)
x = b.pop()
out = [repr(b), str(len(b)), str(b[1]), repr(b[1:6]), str(isinstance(b, bytearray)), str(isinstance(b, bytes))]
out.append(str(b == b">Hello world!") + str(b">Hello world!" == b))
out.append(repr(bytes(b)) + " " + b.decode() + " " + b.hex()[:6] + " " + repr(b.upper()) + " " + repr(b.split(b" ")))
del b[0]
b[0:5] = b"HEY"
del b[-1:]
out.append(repr(b) + " " + str(list(b)[:3]) + " " + str(b"EY" in b) + " " + str(72 in b))
out.append(repr(bytearray(3)) + repr(bytearray("é", "utf-8")) + repr(bytearray([1, 2]) * 2) + repr(b"a" + bytearray(b"b")))
"|".join(out)
`)
	if err != nil {
		t.Fatal(err)
	}
	want := `bytearray(b'>Hello world!')|13|72|bytearray(b'Hello')|True|False|TrueTrue|b'>Hello world!' >Hello world! 3e4865 bytearray(b'>HELLO WORLD!') [bytearray(b'>Hello'), bytearray(b'world!')]|bytearray(b'HEY world') [72, 69, 89] True True|bytearray(b'\x00\x00\x00')bytearray(b'\xc3\xa9')bytearray(b'\x01\x02\x01\x02')b'ab'`
	if got, _ := r.AsString(); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	// Errors as in Python.
	for src, msg := range map[string]string{
		"bytearray(b'a')[0] = 256":        "byte must be in range(0, 256)",
		"bytearray(b'a')[5]":              "index out of range",
		"bytearray().pop()":               "pop from empty bytearray",
		"bytearray(b'ab').remove(99)":     "value not found",
		"bytearray(b'abc')[::2] = b'xyz'": "extended slice of size 2",
		"bytearray(b'a').extend('str')":   "expected iterable of integers",
		"{bytearray(b'a'): 1}":            "unhashable",
	} {
		if _, err := evalInEnv(t, src); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%s: got %v, want an error containing %q", src, err, msg)
		}
	}
}
