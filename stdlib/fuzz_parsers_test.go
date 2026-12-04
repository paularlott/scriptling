package stdlib

import (
	"context"
	"testing"
	"time"

	"github.com/paularlott/scriptling/object"
)

// The fuzz targets below cover the stdlib parsers that read text a script
// may have taken from anywhere: none of them may panic, hang or loop, and
// struct must round-trip what it unpacks. Run one with, for example,
// go test ./stdlib -run '^$' -fuzz FuzzLiteralEval -fuzztime 60s

func fuzzCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func FuzzLiteralEval(f *testing.F) {
	for _, s := range []string{
		"1", "-1", "-9223372036854775808", "0x_ff", "1.5e3", "'a'", "b'\\x00'", "None", "True",
		"...", "[1, (2, {3: {4}})]", "{'a': [1, 2]}", "set()", "-(1)", "+1.0", "(1,)",
		"{(1, [2]): 3}", "f'x'", "x", "1 + 2", "[" + "[" + "]" + "]", "'\\N{BULLET}'",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		_ = literalEval(fuzzCtx(t), text)
	})
}

func FuzzStructFormat(f *testing.F) {
	for _, s := range []string{"<i", ">hHlLqQ", "@bB?x", "=e f d", "3s2p", "!4xc", "0s", "nN", "<10i", "P"} {
		f.Add(s, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 0xff})
	}
	f.Fuzz(func(t *testing.T, format string, data []byte) {
		sf, errObj := compileStructFormat(format)
		if errObj != nil || sf.size > 1<<16 || sf.nvals > 1<<12 {
			return
		}
		buf := make([]byte, sf.size)
		for i := range buf {
			if len(data) > 0 {
				buf[i] = data[i%len(data)]
			}
		}
		first := sf.unpack(buf)
		tuple, ok := first.(*object.Tuple)
		if !ok {
			return
		}
		packed := sf.pack(tuple.Elements)
		b, ok := packed.(*object.Bytes)
		if !ok {
			t.Fatalf("pack(unpack(b)) failed for %q: %s", format, packed.Inspect())
		}
		if again := sf.unpack(b.BytesValue()); again.Inspect() != first.Inspect() {
			t.Fatalf("round trip for %q: %s then %s", format, first.Inspect(), again.Inspect())
		}
	})
}

func FuzzElementTree(f *testing.F) {
	for _, c := range [][2]string{
		{"<r><a x='1'/><b><a/></b></r>", ".//a[@x='1']"},
		{"<r><a/><a/><a/></r>", "a[last()-1]"},
		{"<?xml version='1.0'?><!DOCTYPE r [<!ENTITY e 'x'>]><r>&e;</r>", "*"},
		{"<p:r xmlns:p='u'><p:a/></p:r>", "{u}a"},
		{"<r><a><b/></a></r>", "a/..[b]"},
		{"<r>t<!-- c --><?pi x?></r>", ".//*[.='t']"},
	} {
		f.Add(c[0], c[1])
	}
	f.Fuzz(func(t *testing.T, doc, path string) {
		ctx := fuzzCtx(t)
		root, errObj := etParse(ctx, doc, true)
		if errObj != nil || root == nil {
			return
		}
		_, _ = etFindAll(ctx, root, path, nil)
	})
}
