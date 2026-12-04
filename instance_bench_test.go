package scriptling

import "testing"

// Instance creation, the path class-instance memory accounting sits on.
// Memory accounting is off here; BenchmarkLimits_Instances is the same
// script with it on.
const instanceBenchScript = `
class Node:
    def __init__(self, value, nxt):
        self.value = value
        self.next = nxt

head = None
for i in range(3000):
    head = Node(i, head)
total = 0
n = head
while n is not None:
    total = total + n.value
    n = n.next
`

func BenchmarkInstance_Create(b *testing.B) {
	benchScript(b, instanceBenchScript)
}

// Building lists and tuples from other values in Go code, the paths that
// report their backing arrays to memory accounting.
const containerBenchScript = `
import itertools
src = [i for i in range(64)]
total = 0
for n in range(400):
    a = list(src)
    b = tuple(a)
    c = list(itertools.chain(a, a))
    d = list(zip(a, b))
    total = total + len(a) + len(b) + len(c) + len(d)
`

func BenchmarkContainer_Builtins(b *testing.B) {
	benchScript(b, containerBenchScript)
}

// exceptionBenchScript raises and catches across nested calls in a loop,
// the error path that recording an exception's location adds work to.
const exceptionBenchScript = `
def leaf(i):
    if i % 2:
        raise ValueError("odd")
    return 1 / 0

def mid(i):
    return leaf(i)

total = 0
for i in range(400):
    try:
        mid(i)
    except (ValueError, ZeroDivisionError) as e:
        total += 1
`

func BenchmarkException_RaiseCatch(b *testing.B) {
	benchScript(b, exceptionBenchScript)
}

// exceptionSameScopeBenchScript raises and catches in one scope, and catches
// an internal error from a builtin: no function exit names these, the try
// statement does.
const exceptionSameScopeBenchScript = `
total = 0
for i in range(400):
    try:
        if i % 2:
            raise KeyError("k")
        int("x")
    except (KeyError, ValueError) as e:
        total += 1
`

func BenchmarkException_SameScope(b *testing.B) {
	benchScript(b, exceptionSameScopeBenchScript)
}
