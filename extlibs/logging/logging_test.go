package logging_test

import (
	"bytes"
	"strings"
	"testing"

	logslog "github.com/paularlott/logger/slog"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/logging"
	"github.com/paularlott/scriptling/internal/scripttest"
)

// newLogged returns an interpreter whose logging library writes JSON lines to
// the returned buffer, with the host logger at debug so only the script's own
// levels filter.
func newLogged(t *testing.T) (*scriptling.Scriptling, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	p := scriptling.New()
	logging.Register(p, logslog.New(logslog.Config{Level: "debug", Format: "json", Writer: &buf}))
	return p, &buf
}

func assertLogged(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("log output lacks %q:\n%s", w, out)
		}
	}
}

func assertNotLogged(t *testing.T, out string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(out, w) {
			t.Errorf("log output should not contain %q:\n%s", w, out)
		}
	}
}

func TestLoggingPercentArgs(t *testing.T) {
	p, buf := newLogged(t)
	scripttest.Eval(t, p, `import logging
log = logging.getLogger(__name__)
log.info("x=%s y=%d", "a", 3)
log.info("d=%(k)s", {"k": 1})
log.info("pct %d")
logging.warning("w=%r", "q")
log.info("bad %d", "s")
log.info({"a": 1})`)
	assertLogged(t, buf.String(), `"x=a y=3"`, `"d=1"`, `"pct %d"`, `"w='q'"`, `"bad %d (arguments: ('s',); logging error:`, `"{'a': 1}"`)
}

func TestLoggingBasicConfigLevel(t *testing.T) {
	p, buf := newLogged(t)
	scripttest.Eval(t, p, `import logging
logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s", datefmt="%H:%M", style="%", stream="stderr")
logging.debug("root-debug-hidden")
logging.info("root-info-shown")
log = logging.getLogger("app")
log.debug("app-debug-hidden")
log.info("app-info-shown")
logging.basicConfig(level=logging.DEBUG)   # ignored: already configured
logging.debug("still-hidden")
logging.basicConfig(level="DEBUG", force=True)
logging.debug("now-shown")`)
	out := buf.String()
	assertLogged(t, out, "root-info-shown", "app-info-shown", "now-shown")
	assertNotLogged(t, out, "root-debug-hidden", "app-debug-hidden", "still-hidden")
}

func TestLoggingLevelsAndHierarchy(t *testing.T) {
	p, buf := newLogged(t)
	got := scripttest.EvalString(t, p, `import logging
root = logging.getLogger()
a = logging.getLogger("a")
ab = logging.getLogger("a.b")
out = [root.name, root is logging.getLogger("root"), a is logging.getLogger("a"),
       root.getEffectiveLevel(), ab.getEffectiveLevel(), ab.isEnabledFor(logging.DEBUG)]
a.setLevel("WARNING")
out += [a.level, ab.level, ab.getEffectiveLevel(), ab.isEnabledFor(logging.INFO), ab.isEnabledFor(logging.ERROR)]
ab.info("ab-info-hidden")
ab.log(logging.ERROR, "ab-log-%s", "shown")
ab.setLevel(logging.DEBUG)
ab.debug("ab-debug-shown")
out += [logging.getLevelName(20), logging.getLevelName("INFO"), logging.getLevelName(15), logging.getLevelName("FOO"),
        logging.NOTSET, logging.FATAL]
str(out)`)
	want := "['root', True, True, 0, 0, True, 30, 0, 30, False, True, 'INFO', 20, 'Level 15', 'Level FOO', 0, 50]"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	assertLogged(t, buf.String(), "ab-log-shown", "ab-debug-shown")
	assertNotLogged(t, buf.String(), "ab-info-hidden")
}

func TestLoggingException(t *testing.T) {
	p, buf := newLogged(t)
	scripttest.Eval(t, p, `import logging
log = logging.getLogger("svc")
try:
    raise ValueError("bad input")
except ValueError:
    log.exception("failed %s", "op1")
try:
    raise KeyError()
except Exception:
    log.error("err2", exc_info=True)
try:
    1 / 0
except Exception as e:
    logging.exception("module-level")
    logging.error("passed", exc_info=e)
    log.error("suppressed", exc_info=False)
log.exception("no-current")
log.info("with-extra", extra={"user": "bob"})`)
	out := buf.String()
	assertLogged(t, out, `"failed op1","_group":"svc","exception":"ValueError: bad input"}`, `"err2","_group":"svc","exception":"KeyError"}`,
		`"module-level","exception":"ZeroDivisionError`, `"passed","exception":"ZeroDivisionError`,
		`"suppressed","_group":"svc"}`, `"no-current","_group":"svc"}`, `"user":"bob"`, `"level":"ERROR"`)
}

func TestLoggingErrors(t *testing.T) {
	p, _ := newLogged(t)
	for _, c := range []struct{ src, typ, msg string }{
		{`logging.basicConfig(filename="app.log")`, "ValueError", "basicConfig(filename=...) is not supported"},
		{`logging.basicConfig(handlers=[1])`, "ValueError", "basicConfig(handlers=...) is not supported"},
		{`logging.basicConfig(bogus=1)`, "ValueError", "Unrecognised argument(s): bogus"},
		{`logging.basicConfig(style="x")`, "ValueError", "Style must be one of"},
		{`logging.getLogger().setLevel("FOO")`, "ValueError", `Unknown level: "FOO"`},
		{`logging.getLogger().setLevel(1.5)`, "TypeError", "Level not an integer or a valid string"},
		{`logging.log("INFO", "x")`, "TypeError", "level must be an integer"},
		{`logging.getLogger(5)`, "TypeError", "A logger name must be a string"},
		{`logging.info("x", bogus=1)`, "TypeError", "unexpected keyword argument 'bogus'"},
	} {
		typ, msg := scripttest.Raises(t, p, "import logging\n"+c.src)
		if typ != c.typ || !strings.Contains(msg, c.msg) {
			t.Errorf("%s: got %s: %s, want %s containing %q", c.src, typ, msg, c.typ, c.msg)
		}
	}
	// filename=None (and stream) are accepted.
	scripttest.Eval(t, p, "import logging\nlogging.basicConfig(filename=None, handlers=None, stream=None, filemode='w', encoding='utf-8')")
}

// Levels set by a script stay in its interpreter: a clone sharing the
// registration starts with its own loggers.
func TestLoggingStatePerInterpreter(t *testing.T) {
	p, buf := newLogged(t)
	c := p.Clone()
	scripttest.Eval(t, p, "import logging\nlogging.basicConfig(level=logging.ERROR)\nlogging.getLogger('x').setLevel(50)\nlogging.info('parent-hidden')")
	scripttest.Eval(t, c, "import logging\nlogging.info('clone-shown')\nlogging.getLogger('x').info('clone-x-shown')")
	assertLogged(t, buf.String(), "clone-shown", "clone-x-shown")
	assertNotLogged(t, buf.String(), "parent-hidden")
}
