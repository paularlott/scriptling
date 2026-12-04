package lexer

import (
	"testing"

	"github.com/paularlott/scriptling/token"
)

// FuzzStringEscapes lexes arbitrary string bodies, \N{...} escapes
// included: the lexer must not panic and must reach EOF.
func FuzzStringEscapes(f *testing.F) {
	for _, s := range []string{`\N{BULLET}`, `\N{cjk unified ideograph-4e00}`, `\N{`, `\N{}`, `\x4`, `\u12`, `\U0010ffff`, `\777`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		for _, src := range []string{`"` + body + `"`, `b"` + body + `"`, `f"` + body + `"`, `"""` + body + `"""`} {
			l := New(src)
			for i := 0; ; i++ {
				if l.NextToken().Type == token.EOF {
					break
				}
				if i > len(src)+10 {
					t.Fatalf("lexer did not reach EOF for %q", src)
				}
			}
		}
	})
}
