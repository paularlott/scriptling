package evaluator

import "testing"

// The shared exhausted StopIteration must never be given a position: it is
// one object for every generator in the process.
func TestGenExhaustedNeverPositioned(t *testing.T) {
	testEval(`
def g():
    yield 1
it = g()
list(it)
try:
    next(it)
except StopIteration:
    pass
for x in g():
    pass
`)
	if genExhausted.Line != 0 || genExhausted.Where != nil {
		file, line, fn := genExhausted.Position()
		t.Fatalf("genExhausted positioned: %s:%d in %q", file, line, fn)
	}
}
