package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/object"
)

// evalTempdir runs code with tempfile and os registered for allowed and
// returns its last expression as a string.
func evalTempdir(t *testing.T, allowed []string, code string) (string, error) {
	t.Helper()
	p := scriptling.New()
	RegisterTempfile(p, allowed)
	RegisterOS(p, allowed)
	result, err := p.Eval("import tempfile, os\n" + code)
	if err != nil {
		return "", err
	}
	if s, ok := result.(*object.String); ok {
		return s.StringValue(), nil
	}
	return result.Inspect(), nil
}

func allowedDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTemporaryDirectoryWith(t *testing.T) {
	root := allowedDir(t)
	got, err := evalTempdir(t, []string{root}, `
with tempfile.TemporaryDirectory(prefix="td_", dir="`+root+`") as tmp:
    os.makedirs(os.path.join(tmp, "a", "b"))
    os.write_file(os.path.join(tmp, "a", "b", "f.txt"), "x")
    inside = os.path.isdir(tmp)
tmp + "|" + str(inside) + "|" + str(os.path.exists(tmp))`)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(got, "|")
	if len(parts) != 3 || !strings.HasPrefix(filepath.Base(parts[0]), "td_") || parts[1] != "True" || parts[2] != "False" {
		t.Fatalf("got %q, want <root>/td_*|True|False", got)
	}
}

func TestTemporaryDirectoryRemovedOnException(t *testing.T) {
	root := allowedDir(t)
	got, err := evalTempdir(t, []string{root}, `
path = None
try:
    with tempfile.TemporaryDirectory(dir="`+root+`") as tmp:
        path = tmp
        raise ValueError("boom")
except ValueError as e:
    msg = str(e)
msg + "|" + str(os.path.exists(path))`)
	if err != nil || got != "boom|False" {
		t.Fatalf("got %q %v, want boom|False", got, err)
	}
}

func TestTemporaryDirectoryObject(t *testing.T) {
	root := allowedDir(t)
	got, err := evalTempdir(t, []string{root}, `
td = tempfile.TemporaryDirectory(dir="`+root+`")
before = os.path.isdir(td.name)
td.cleanup()
td.cleanup()  # a second cleanup is harmless
str(before) + "|" + str(os.path.exists(td.name))`)
	if err != nil || got != "True|False" {
		t.Fatalf("got %q %v, want True|False", got, err)
	}

	// delete=False keeps it after the with block.
	got, err = evalTempdir(t, []string{root}, `
with tempfile.TemporaryDirectory(dir="`+root+`", delete=False) as tmp:
    pass
str(os.path.isdir(tmp))`)
	if err != nil || got != "True" {
		t.Fatalf("delete=False: got %q %v, want True", got, err)
	}

	if _, err := evalTempdir(t, []string{root}, `tempfile.TemporaryDirectory(mode=1)`); err == nil || !strings.Contains(err.Error(), "unexpected keyword argument 'mode'") {
		t.Fatalf("want unexpected-keyword error, got %v", err)
	}
}

// --- Sandbox -----------------------------------------------------------------

func TestTemporaryDirectoryDirOutsideAllowed(t *testing.T) {
	allowed := allowedDir(t)
	outside := allowedDir(t)
	_, err := evalTempdir(t, []string{allowed}, `
try:
    tempfile.TemporaryDirectory(dir="`+outside+`")
except PermissionError:
    pass
"no error"`)
	if err == nil || !strings.Contains(err.Error(), "outside allowed directories") {
		t.Fatalf("dir outside allowed paths: got %v, want an uncatchable access denied", err)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatalf("a directory was created outside the allowed paths: %v", entries)
	}
}

func TestTemporaryDirectoryDefaultStaysInsideAllowed(t *testing.T) {
	// The system temp dir is not allowed, so the default parent must be an
	// allowed path, not os.TempDir().
	allowed := allowedDir(t)
	got, err := evalTempdir(t, []string{allowed}, `
with tempfile.TemporaryDirectory() as tmp:
    p = tmp
p`)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(got) != allowed {
		t.Fatalf("default TemporaryDirectory created at %q, want inside %q", got, allowed)
	}
}

func TestTemporaryDirectoryCleanupDoesNotFollowLinks(t *testing.T) {
	allowed := allowedDir(t)
	outside := allowedDir(t)
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The script cannot make a link pointing outside (os.symlink checks
	// both ends), so plant them from Go, as another process might.
	p := scriptling.New()
	RegisterTempfile(p, []string{allowed})
	p.RegisterFunc("plant", func(ctx context.Context, kw object.Kwargs, args ...object.Object) object.Object {
		dir, _ := args[0].AsString()
		if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		os.Symlink(keep, filepath.Join(dir, "escape.txt"))
		return &object.Null{}
	})
	if _, err := p.Eval(`import tempfile
with tempfile.TemporaryDirectory(dir="` + allowed + `") as tmp:
    plant(tmp)
`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("cleanup followed a link and removed a file outside the allowed paths: %v", err)
	}
	entries, _ := os.ReadDir(allowed)
	if len(entries) != 0 {
		t.Fatalf("temporary directory not removed: %v", entries)
	}
}
