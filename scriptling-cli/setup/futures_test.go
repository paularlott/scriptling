package setup

import (
	"slices"
	"strings"
	"testing"

	logslog "github.com/paularlott/logger/slog"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/runtime"
)

func cliInterp(disabled []string) *scriptling.Scriptling {
	p := scriptling.New()
	Scriptling(p, nil, false, nil, disabled, nil, logslog.New(logslog.Config{Level: "error"}), "", "", false)
	return p
}

// The CLI registers concurrent.futures with the runtime libraries, and
// --disable-lib turns it off by name, or with scriptling.runtime.
func TestCLIRegistersConcurrentFutures(t *testing.T) {
	if !slices.Contains(AllLibraryNames(), runtime.FuturesLibraryName) {
		t.Errorf("AllLibraryNames (--list-libs) omits %s", runtime.FuturesLibraryName)
	}
	p := cliInterp(nil)
	got, err := p.Eval(`
from concurrent.futures import ThreadPoolExecutor
with ThreadPoolExecutor(2) as ex:
    r = list(ex.map(lambda x: x * 2, [1, 2, 3]))
r`)
	if err != nil {
		t.Fatalf("concurrent.futures in the CLI: %v", err)
	}
	if got.Inspect() != "[2, 4, 6]" {
		t.Fatalf("got %s", got.Inspect())
	}
	runtime.WaitBackgroundTasks()

	for _, disabled := range [][]string{{runtime.FuturesLibraryName}, {runtime.RuntimeLibraryName}} {
		p := cliInterp(disabled)
		if _, err := p.Eval("import concurrent.futures"); err == nil || !strings.Contains(err.Error(), "concurrent.futures") {
			t.Errorf("--disable-lib %v: import concurrent.futures gave %v, want an unknown-library error", disabled, err)
		}
	}
	// Disabling it leaves the rest of the runtime alone.
	p = cliInterp([]string{runtime.FuturesLibraryName})
	if _, err := p.Eval("import scriptling.runtime.sync"); err != nil {
		t.Errorf("disabling concurrent.futures dropped scriptling.runtime.sync: %v", err)
	}
}
