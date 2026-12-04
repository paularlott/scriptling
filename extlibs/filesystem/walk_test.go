package filesystem

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/object"
)

// walkTree builds:
//
//	root/
//	  a.txt
//	  sub/
//	    b.txt
//	    deep/
//	      c.txt
//	  .git/
//	    HEAD
func walkTree(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a.txt", "sub/b.txt", "sub/deep/c.txt", ".git/HEAD"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// evalWalk runs code with os registered for allowed and returns its last
// expression as a string.
func evalWalk(t *testing.T, allowed []string, code string) (string, error) {
	t.Helper()
	p := scriptling.New()
	RegisterOS(p, allowed)
	result, err := p.Eval("import os\n" + code)
	if err != nil {
		return "", err
	}
	if s, ok := result.(*object.String); ok {
		return s.StringValue(), nil
	}
	return result.Inspect(), nil
}

// walkListing is a script expression giving "dirpath:dirs:files" lines,
// paths relative to root, in the order os.walk yields them.
const walkListing = `
def listing(walk, root):
    out = []
    for dirpath, dirnames, filenames in walk:
        rel = os.path.relpath(dirpath, root)
        out.append(rel + ":" + ",".join(sorted(dirnames)) + ":" + ",".join(sorted(filenames)))
    return "\n".join(out)
`

func TestOSWalkTopDown(t *testing.T) {
	root := walkTree(t)
	got, err := evalWalk(t, []string{root}, walkListing+`listing(os.walk("`+root+`"), "`+root+`")`)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		".:.git,sub:a.txt",
		".git::HEAD",
		"sub:deep:b.txt",
		"sub/deep::c.txt",
	}, "\n")
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestOSWalkBottomUp(t *testing.T) {
	root := walkTree(t)
	got, err := evalWalk(t, []string{root}, walkListing+`listing(os.walk("`+root+`", topdown=False), "`+root+`")`)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		".git::HEAD",
		"sub/deep::c.txt",
		"sub:deep:b.txt",
		".:.git,sub:a.txt",
	}, "\n")
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestOSWalkPruning(t *testing.T) {
	root := walkTree(t)
	for name, prune := range map[string]string{
		"slice assignment": `dirnames[:] = [d for d in dirnames if not d.startswith(".")]`,
		"del":              `if ".git" in dirnames: del dirnames[dirnames.index(".git")]`,
		"remove":           `if ".git" in dirnames: dirnames.remove(".git")`,
	} {
		t.Run(name, func(t *testing.T) {
			code := `
seen = []
for dirpath, dirnames, filenames in os.walk("` + root + `"):
    ` + prune + `
    seen.append(os.path.relpath(dirpath, "` + root + `"))
",".join(seen)`
			got, err := evalWalk(t, []string{root}, code)
			if err != nil {
				t.Fatal(err)
			}
			if got != ".,sub,sub/deep" {
				t.Fatalf("got %q, want .,sub,sub/deep", got)
			}
		})
	}
}

func TestOSWalkArguments(t *testing.T) {
	root := walkTree(t)
	got, err := evalWalk(t, []string{root}, `len(list(os.walk("`+root+`", False, None, False))) == len(list(os.walk(top="`+root+`")))`)
	if err != nil || got != "True" {
		t.Fatalf("positional and keyword forms differ: %q %v", got, err)
	}
	if _, err := evalWalk(t, []string{root}, `os.walk("`+root+`", depth=1)`); err == nil || !strings.Contains(err.Error(), "unexpected keyword argument 'depth'") {
		t.Fatalf("expected unexpected-keyword TypeError, got %v", err)
	}
	// A missing top yields nothing, as in Python.
	got, err = evalWalk(t, []string{root}, `len(list(os.walk("`+filepath.Join(root, "missing")+`")))`)
	if err != nil || got != "0" {
		t.Fatalf("missing top: got %q %v, want 0", got, err)
	}
}

// --- Sandbox -----------------------------------------------------------------

func TestOSWalkTopOutsideAllowedRaises(t *testing.T) {
	allowed := walkTree(t)
	outside := walkTree(t)
	for name, top := range map[string]string{
		"absolute":      outside,
		"dot-dot":       filepath.Join(allowed, "..", filepath.Base(outside)),
		"parent of top": filepath.Dir(allowed),
	} {
		t.Run(name, func(t *testing.T) {
			// Like every file access outside the allowed paths, the
			// PermissionError unwinds the script: try/except cannot catch it.
			_, err := evalWalk(t, []string{allowed}, `
try:
    list(os.walk("`+top+`"))
except PermissionError:
    pass
"no error"`)
			if err == nil || !strings.Contains(err.Error(), "outside allowed directories") {
				t.Fatalf("walk(%q) outside allowed paths: got %v, want access denied", top, err)
			}
		})
	}
}

func TestOSWalkSymlinkOutsideAllowed(t *testing.T) {
	allowed := walkTree(t)
	outside := walkTree(t) // has a.txt, sub/, .git/
	if err := os.Symlink(outside, filepath.Join(allowed, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, follow := range []string{"False", "True"} {
		t.Run("followlinks="+follow, func(t *testing.T) {
			code := `
dirs_seen = []
files_seen = []
for dirpath, dirnames, filenames in os.walk("` + allowed + `", followlinks=` + follow + `):
    dirs_seen.append(dirpath)
    files_seen.extend(filenames)
    for d in dirnames:
        if d == "escape":
            files_seen.append("ESCAPE-AS-DIR")
"|".join(dirs_seen) + "#" + ",".join(sorted(files_seen))`
			got, err := evalWalk(t, []string{allowed}, code)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(got, outside) || strings.Contains(got, "escape/") {
				t.Fatalf("walk entered the directory outside the allowed paths: %s", got)
			}
			if strings.Contains(got, "ESCAPE-AS-DIR") {
				t.Fatalf("a link outside the allowed paths was classified as a directory, revealing its target: %s", got)
			}
			if !strings.Contains(got, "escape") {
				t.Fatalf("the link itself should still be listed in filenames: %s", got)
			}
		})
	}

	// Without restrictions the same link is an ordinary link to a directory.
	got, err := evalWalk(t, nil, `
r = ""
for dirpath, dirnames, filenames in os.walk("`+allowed+`"):
    if dirpath == "`+allowed+`":
        r = ",".join(sorted(dirnames))
r`)
	if err != nil {
		t.Fatal(err)
	}
	if got != ".git,escape,sub" {
		t.Fatalf("unrestricted: dirnames = %q, want .git,escape,sub", got)
	}
}

func TestOSWalkSymlinkInsideAllowed(t *testing.T) {
	root := walkTree(t)
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	count := func(follow string) string {
		got, err := evalWalk(t, []string{root}, `
n = 0
for dirpath, dirnames, filenames in os.walk("`+root+`", followlinks=`+follow+`):
    n += 1
str(n)`)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// root, .git, sub, sub/deep; with links followed also link, link/deep.
	if got := count("False"); got != "4" {
		t.Fatalf("followlinks=False walked %s directories, want 4", got)
	}
	if got := count("True"); got != "4" {
		// link resolves to sub, already walked, so it is not walked twice.
		t.Fatalf("followlinks=True walked %s directories, want 4 (link to sub not repeated)", got)
	}
}

func TestOSWalkSymlinkLoopTerminates(t *testing.T) {
	root := walkTree(t)
	if err := os.Symlink(root, filepath.Join(root, "sub", "loop")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := evalWalk(t, []string{root}, `str(len(list(os.walk("`+root+`", followlinks=True))))`)
	if err != nil {
		t.Fatal(err)
	}
	if got != "4" {
		t.Fatalf("walk with a link loop yielded %s directories, want 4", got)
	}
}

func TestOSWalkUnreadableDirAndOnerror(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	root := walkTree(t)
	locked := filepath.Join(root, "sub")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	// Skipped silently by default, as in Python.
	got, err := evalWalk(t, []string{root}, `str(len(list(os.walk("`+root+`"))))`)
	if err != nil || got != "2" {
		t.Fatalf("default: got %q %v, want 2 directories (root, .git)", got, err)
	}

	// onerror sees an OSError for the directory and the walk carries on.
	got, err = evalWalk(t, []string{root}, `
errs = []
def on(e):
    errs.append(isinstance(e, OSError))
n = len(list(os.walk("`+root+`", onerror=on)))
str(n) + ":" + str(errs)`)
	if err != nil || got != "2:[True]" {
		t.Fatalf("onerror: got %q %v, want 2:[True]", got, err)
	}

	// An exception raised by onerror stops the walk.
	got, err = evalWalk(t, []string{root}, `
def on(e):
    raise ValueError("stop")
try:
    list(os.walk("`+root+`", onerror=on))
    r = "no error"
except ValueError as e:
    r = str(e)
r`)
	if err != nil || got != "stop" {
		t.Fatalf("raising onerror: got %q %v, want stop", got, err)
	}
}

func TestOSWalkRelativeTop(t *testing.T) {
	root := walkTree(t)
	t.Chdir(root)
	got, err := evalWalk(t, []string{root}, `",".join(d for d, _, _ in os.walk("sub"))`)
	if err != nil {
		t.Fatal(err)
	}
	if got != "sub,"+filepath.Join("sub", "deep") {
		t.Fatalf("got %q, want sub,sub/deep", got)
	}
	// A relative top that climbs out of the allowed paths is refused.
	if _, err := evalWalk(t, []string{filepath.Join(root, "sub")}, `list(os.walk(".."))`); err == nil {
		t.Fatalf("relative walk out of the allowed paths should raise")
	}
}
