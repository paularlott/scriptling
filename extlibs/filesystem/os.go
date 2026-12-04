package filesystem

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/paularlott/scriptling/conversion"
	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/extlibs/fssecurity"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

// osLibraryInstance holds the configured OS library instance
type osLibraryInstance struct {
	config fssecurity.Config
}

// checkPathSecurity validates a path and returns an error if access is denied
func (o *osLibraryInstance) checkPathSecurity(path string) object.Object {
	return checkPathSecurity(o.config, path)
}

// RegisterOS registers the os and os.path libraries with a Scriptling instance.
// If allowedPaths is empty or nil, all paths are allowed (no restrictions).
// If allowedPaths contains paths, all file operations are restricted to those directories.
//
// SECURITY: When running untrusted scripts, ALWAYS provide allowedPaths to restrict
// file system access. The security checks prevent:
// - Reading/writing files outside allowed directories
// - Path traversal attacks (../../../etc/passwd)
// - Symlink attacks (symlinks pointing outside allowed dirs)
//
// Example:
//
//	No restrictions - full filesystem access (DANGEROUS for untrusted code)
//	filesystem.RegisterOS(s, nil)
//
//	Restricted to specific directories (SECURE)
//	filesystem.RegisterOS(s, []string{"/tmp/sandbox", "/home/user/data"})
func RegisterOS(registrar object.LibraryRegistrar, allowedPaths []string) {
	config := fssecurity.Config{
		AllowedPaths: allowedPaths,
	}
	osLib, osPathLib := NewOSLibrary(config)
	registrar.RegisterLibrary(osLib)
	registrar.RegisterLibrary(osPathLib)
}

// NewOSLibrary creates a new OS library with the given configuration.
// The returned libraries are for "os" and "os.path".
// Prefer using RegisterOS which handles registration automatically.
func NewOSLibrary(config fssecurity.Config) (*object.Library, *object.Library) {
	// Normalize and validate allowed paths
	// IMPORTANT: nil means no restrictions, empty slice means deny all
	config = normalizeFileIOAllowedPaths(config)

	instance := &osLibraryInstance{config: config}

	osPathLib := instance.createOSPathLibrary()
	osLib := instance.createOSLibrary(osPathLib)

	return osLib, osPathLib
}

// pathModuleDict builds the module-namespace dict for os.path: imports bind
// libraries as dicts of their functions and constants, so the os.path
// attribute must match that shape for os.path.exists(...) to resolve.
func pathModuleDict(osPathLib *object.Library) *object.Dict {
	d := &object.Dict{Module: "os.path"}
	for name, fn := range osPathLib.Functions() {
		d.SetByString(name, fn)
	}
	for name, c := range osPathLib.Constants() {
		d.SetByString(name, c)
	}
	return d
}

func (o *osLibraryInstance) createOSLibrary(osPathLib *object.Library) *object.Library {
	// Build environ dict - this happens when the library is registered/imported
	// Environment variables are captured at that time
	environDict := object.NewDict()
	for _, env := range os.Environ() {
		parts := strings.SplitN(env, "=", 2)
		if len(parts) == 2 {
			environDict.SetByString(parts[0], object.NewString(parts[1]))
		}
	}

	return object.NewLibrary(OSLibraryName, map[string]*object.Builtin{
		"getenv": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.RangeArgs(args, 1, 2); err != nil {
					return err
				}
				key, err := args[0].AsString()
				if err != nil {
					return err
				}
				value, found := os.LookupEnv(key)
				if !found {
					if len(args) == 2 {
						return args[1]
					}
					return &object.Null{}
				}
				return object.NewString(value)
			},
			HelpText: `getenv(key[, default]) - Get environment variable

Returns the value of the environment variable key if it exists, None if not set (or default if provided).`,
		},
		"getcwd": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 0); err != nil {
					return err
				}
				cwd, err := os.Getwd()
				if err != nil {
					return errors.NewError("cannot get current directory: %s", err.Error())
				}
				return object.NewString(cwd)
			},
			HelpText: `getcwd() - Get current working directory`,
		},
		"getpid": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 0); err != nil {
					return err
				}
				return object.NewInteger(int64(os.Getpid()))
			},
			HelpText: `getpid() - Get the current process id`,
		},
		"listdir": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.MaxArgs(args, 1); err != nil {
					return err
				}
				path := "."
				if len(args) == 1 {
					var err object.Object
					path, err = args[0].AsString()
					if err != nil {
						return err
					}
				}

				// Security check
				if err := o.checkPathSecurity(path); err != nil {
					return err
				}

				var entries []os.DirEntry
				var readErr error
				object.RunBlocking(ctx, func() {
					entries, readErr = os.ReadDir(path)
				})
				if readErr != nil {
					return pathErrorException("cannot read directory", readErr)
				}

				out, errObj := libutil.NewResultList(ctx, len(entries))
				if errObj != nil {
					return errObj
				}
				for _, entry := range entries {
					if errObj := out.Add(object.NewString(entry.Name())); errObj != nil {
						return errObj
					}
				}
				return out.List()
			},
			HelpText: `listdir(path=".") - List directory contents

Returns a list of the names of the entries in the given directory.`,
		},
		"walk": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				return osWalk(ctx, o.config, kwargs, args...)
			},
			HelpText: walkHelp,
		},
		"read_file": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				content, errObj := readFileBytes(ctx, o.config, path)
				if errObj != nil {
					return errObj
				}
				return object.NewString(string(content))
			},
			HelpText: `read_file(path) - Read entire file contents as string

Returns the contents of the file as a string. Use read_bytes() for binary
files (msgpack, images, etc.) — read_file() will corrupt non-UTF-8 data.`,
		},
		"read_bytes": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				content, errObj := readFileBytes(ctx, o.config, path)
				if errObj != nil {
					return errObj
				}
				return object.NewBytes(content)
			},
			HelpText: `read_bytes(path) - Read entire file contents as bytes

Returns the raw contents of the file as a Bytes value. Scriptling convenience
matching read_file(); the Python-canonical API is pathlib.Path.read_bytes().`,
		},
		"read_lines": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				if errObj := checkPathSecurity(o.config, path); errObj != nil {
					return errObj
				}

				var f *os.File
				var openErr error
				object.RunBlocking(ctx, func() { f, openErr = os.Open(path) })
				if openErr != nil {
					return pathErrorException("cannot open file", openErr)
				}

				scanner := bufio.NewScanner(f)
				// Allow lines up to 1 MB (default 64 KB is too small for
				// minified JSON / log lines).
				scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

				return object.NewIterator(func() (object.Object, bool) {
					if scanner.Scan() {
						return object.NewString(scanner.Text()), true
					}
					// EOF or scan error — close the file handle. Go's os.File
					// finalizer is the safety net if the iterator is abandoned
					// before reaching EOF (e.g. script breaks out of the loop).
					f.Close()
					return nil, false
				})
			},
			HelpText: `read_lines(path) - Iterate over lines in a file lazily

Returns an iterator that yields one line (str, without the trailing newline)
per call. The file is read on-demand, so memory usage is proportional to the
longest line, not the file size. The file handle is closed when the iterator
reaches EOF; if the loop exits early (e.g. via break) the handle is closed
when the iterator is garbage-collected.

Use this for large files where read_file().splitlines() would use too much
memory. For small files, read_file().splitlines() is simpler and faster.

Example:
  import os
  for line in os.read_lines("/var/log/app.log"):
      if "ERROR" in line:
          print(line)`,
		},
		"write_file": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.RangeArgs(args, 2, 3); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				content, errObj := conversion.ToBytes(args[1])
				if errObj != nil {
					return errObj
				}
				mode, errObj := parseFileMode(args, kwargs, 2, 0644)
				if errObj != nil {
					return errObj
				}

				return writeFileBytes(ctx, o.config, path, content, mode)
			},
			HelpText: `write_file(path, content[, mode]) - Write content to file

Writes content (a String or Bytes value) to the file, creating or
overwriting it.`,
		},
		"append_file": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 2); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				content, errObj := conversion.ToBytes(args[1])
				if errObj != nil {
					return errObj
				}

				return appendFileBytes(ctx, o.config, path, content, 0644)
			},
			HelpText: `append_file(path, content) - Append content to file

Appends content (a String or Bytes value) to the file, creating it if it
doesn't exist.`,
		},
		"remove": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				return removePath(o.config, path, "file", false)
			},
			HelpText: `remove(path) - Remove a file

Removes the specified file.`,
		},
		"chmod": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.RangeArgs(args, 1, 2); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				if len(args) == 1 && !kwargs.Has("mode") {
					return errors.NewError("chmod() missing required argument: mode")
				}
				mode, errObj := parseFileMode(args, kwargs, 1, 0)
				if errObj != nil {
					return errObj
				}

				return chmodPath(o.config, path, mode)
			},
			HelpText: `chmod(path, mode) - Change file or directory mode

Changes the permissions of the specified file or directory.`,
		},
		"mkdir": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.RangeArgs(args, 1, 2); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				mode, errObj := parseFileMode(args, kwargs, 1, 0777)
				if errObj != nil {
					return errObj
				}

				return mkdirPath(o.config, path, mode, false, false)
			},
			HelpText: `mkdir(path[, mode]) - Create a directory

Creates a new directory with the specified path.`,
		},
		"makedirs": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.RangeArgs(args, 1, 2); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				mode, errObj := parseFileMode(args, kwargs, 1, 0777)
				if errObj != nil {
					return errObj
				}
				existOk, errObj := kwargs.GetBool("exist_ok", false)
				if errObj != nil {
					return errObj
				}

				return mkdirPath(o.config, path, mode, true, existOk)
			},
			HelpText: `makedirs(path[, mode], exist_ok=False) - Create directories recursively

Creates a directory and all parent directories as needed.`,
		},
		"symlink": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 2); err != nil {
					return err
				}
				src, err := args[0].AsString()
				if err != nil {
					return err
				}
				dst, err := args[1].AsString()
				if err != nil {
					return err
				}
				if errObj := checkPathSecurity(o.config, dst); errObj != nil {
					return errObj
				}
				// A link whose target lands outside the allowed set is denied
				// at creation, so an escaping link cannot be planted even
				// though a later write through it would also be caught. The
				// target of a RELATIVE src is resolved from the link's own
				// directory, exactly as the kernel resolves it when the link
				// is followed: the uncleaned "dir/src" is walked component by
				// component, so "x/s/.." with x/s -> .. is the parent of the
				// jail, not a lexical "x". dst is passed to the OS exactly as
				// it was checked.
				if o.config.AllowedPaths != nil {
					target := src
					if !filepath.IsAbs(target) {
						target = fssecurity.RawDir(dst) + string(os.PathSeparator) + src
					}
					if !o.config.IsPathAllowed(target) {
						return errors.NewPermissionError("access denied: symlink target '%s' is outside allowed directories", src)
					}
				}
				if err := os.Symlink(src, dst); err != nil {
					return errors.NewError("symlink: %s", err.Error())
				}
				return &object.Null{}
			},
			HelpText: `symlink(src, dst) - Create a symbolic link

Creates a symbolic link named dst that points to src. If dst already exists,
an error is raised.`,
		},
		"rmdir": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				return removePath(o.config, path, "directory", false)
			},
			HelpText: `rmdir(path) - Remove a directory

Removes the specified empty directory.`,
		},
		"removedirs": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				return removeDirs(o.config, path)
			},
			HelpText: `removedirs(name) - Remove empty directory and empty parent directories

Removes the leaf directory, then removes empty parent directories until a parent cannot be removed.`,
		},
		"rename": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 2); err != nil {
					return err
				}
				oldPath, err := args[0].AsString()
				if err != nil {
					return err
				}
				newPath, err := args[1].AsString()
				if err != nil {
					return err
				}

				return renamePath(o.config, oldPath, newPath)
			},
			HelpText: `rename(old, new) - Rename a file or directory

Renames the file or directory from old to new.`,
		},
	}, map[string]object.Object{
		"sep":      object.NewString(string(os.PathSeparator)),
		"linesep":  object.NewString(getLineSep()),
		"name":     object.NewString(getOSName()),
		"platform": object.NewString(runtime.GOOS),
		"environ":  environDict,
		// os.path resolves as an attribute of os, like Python's os.path,
		// while remaining importable on its own (import os.path).
		"path": pathModuleDict(osPathLib),
	}, "Operating system interface")
}

func (o *osLibraryInstance) createOSPathLibrary() *object.Library {
	return object.NewLibrary(OSPathLibraryName, map[string]*object.Builtin{
		"join": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) == 0 {
					return object.NewString("")
				}
				parts := make([]string, len(args))
				for i, arg := range args {
					s, err := arg.AsString()
					if err != nil {
						return err
					}
					parts[i] = s
				}
				return object.NewString(filepath.Join(parts...))
			},
			HelpText: `join(*paths) - Join path components

Joins path components using the appropriate separator for the OS.`,
		},
		"exists": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				info, errObj := statPath(o.config, path, "")
				if errObj != nil {
					return errObj
				}
				return object.NewBoolean(info != nil)
			},
			HelpText: `exists(path) - Check if path exists

Returns True if the path exists, False otherwise.`,
		},
		"isfile": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				info, errObj := statPath(o.config, path, "")
				if errObj != nil {
					return errObj
				}
				if info == nil {
					return object.NewBoolean(false)
				}
				return object.NewBoolean(!info.IsDir())
			},
			HelpText: `isfile(path) - Check if path is a file

Returns True if the path is a regular file, False otherwise.`,
		},
		"isdir": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				info, errObj := statPath(o.config, path, "")
				if errObj != nil {
					return errObj
				}
				if info == nil {
					return object.NewBoolean(false)
				}
				return object.NewBoolean(info.IsDir())
			},
			HelpText: `isdir(path) - Check if path is a directory

Returns True if the path is a directory, False otherwise.`,
		},
		"islink": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				if errObj := checkPathSecurity(o.config, path); errObj != nil {
					return errObj
				}
				absPath, _ := filepath.Abs(path)
				li, lerr := os.Lstat(absPath)
				if lerr != nil {
					return object.NewBoolean(false)
				}
				return object.NewBoolean(li.Mode()&os.ModeSymlink != 0)
			},
			HelpText: `islink(path) - Check if path is a symbolic link

Returns True if the path is a symbolic link, False otherwise. Uses Lstat so
the link itself is checked, not the target it points to.`,
		},
		"basename": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				// Python's posixpath.basename: everything after the last
				// slash, so a trailing slash yields "" (filepath.Base
				// returns the last component instead).
				return object.NewString(path[strings.LastIndex(path, "/")+1:])
			},
			HelpText: `basename(path) - Get the base name of a path

Returns the final component of a pathname. A trailing slash yields "".`,
		},
		"dirname": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				// Python's posixpath.dirname: everything up to and including
				// the last slash, with trailing slashes stripped unless the
				// whole head is slashes; no slash at all yields "".
				head := path[:strings.LastIndex(path, "/")+1]
				if head != "" && head != strings.Repeat("/", len(head)) {
					head = strings.TrimRight(head, "/")
				}
				return object.NewString(head)
			},
			HelpText: `dirname(path) - Get the directory name of a path

Returns the directory component of a pathname.`,
		},
		"split": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				dir, file := filepath.Split(path)
				// Remove trailing slash from dir (Python behavior) unless it's the root
				if len(dir) > 1 && (dir[len(dir)-1] == '/' || dir[len(dir)-1] == '\\') {
					dir = dir[:len(dir)-1]
				}
				return &object.Tuple{Elements: []object.Object{
					object.NewString(dir),
					object.NewString(file),
				}}
			},
			HelpText: `split(path) - Split path into (directory, filename) tuple`,
		},
		"commonprefix": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				list, errObj := args[0].AsList()
				if errObj != nil {
					return errObj
				}
				if len(list) == 0 {
					return object.NewString("")
				}
				prefix := list[0].Inspect()
				for _, item := range list[1:] {
					s := item.Inspect()
					for !strings.HasPrefix(s, prefix) {
						prefix = prefix[:len(prefix)-1]
						if prefix == "" {
							return object.NewString("")
						}
					}
				}
				return object.NewString(prefix)
			},
			HelpText: `commonprefix(list) - Longest common leading path component

Returns the longest prefix common to all paths in the list, character-wise as in Python.`,
		},
		"splitext": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				// Python's posixpath.splitext: the extension starts at the
				// last dot of the final component, but only when the stem
				// has a non-dot character — ".bashrc" is all extension,
				// "a/.hidden" has none.
				sepIndex := strings.LastIndex(path, "/")
				dotIndex := strings.LastIndex(path, ".")
				root, ext := path, ""
				if dotIndex > sepIndex {
					i := sepIndex + 1
					for i < dotIndex {
						if path[i] != '.' {
							root, ext = path[:dotIndex], path[dotIndex:]
							break
						}
						i++
					}
				}
				return &object.Tuple{Elements: []object.Object{
					object.NewString(root),
					object.NewString(ext),
				}}
			},
			HelpText: `splitext(path) - Split path into (root, extension) tuple`,
		},
		"abspath": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				absPath, fsErr := filepath.Abs(path)
				if fsErr != nil {
					return errors.NewError("cannot get absolute path: %s", fsErr.Error())
				}
				return object.NewString(absPath)
			},
			HelpText: `abspath(path) - Get absolute path`,
		},
		"normpath": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				return object.NewString(filepath.Clean(path))
			},
			HelpText: `normpath(path) - Normalize path

Normalizes path by collapsing redundant separators and up-level references.`,
		},
		"relpath": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if len(args) < 1 || len(args) > 2 {
					return errors.NewError("relpath() takes 1-2 arguments (%d given)", len(args))
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				if path == "" {
					return errors.NewError("relpath(): no path specified")
				}
				base := "."
				if len(args) == 2 {
					base, err = args[1].AsString()
					if err != nil {
						return err
					}
				}
				// As in Python, both sides are made absolute against the current
				// directory first, so an absolute path and a relative start (the
				// default ".") can be compared; filepath.Rel refuses to mix them.
				absPath, fsErr := filepath.Abs(path)
				if fsErr != nil {
					return errors.NewError("cannot get relative path: %s", fsErr.Error())
				}
				absBase, fsErr := filepath.Abs(base)
				if fsErr != nil {
					return errors.NewError("cannot get relative path: %s", fsErr.Error())
				}
				relPath, fsErr := filepath.Rel(absBase, absPath)
				if fsErr != nil {
					return errors.NewError("cannot get relative path: %s", fsErr.Error())
				}
				return object.NewString(relPath)
			},
			HelpText: `relpath(path[, start]) - Get relative path

Returns a relative filepath to path either from the current directory or from an optional start directory.`,
		},
		"isabs": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}
				return object.NewBoolean(filepath.IsAbs(path))
			},
			HelpText: `isabs(path) - Check if path is absolute

Returns True if the path is an absolute pathname.`,
		},
		"getsize": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				info, errObj := statPath(o.config, path, "cannot get file size")
				if errObj != nil {
					return errObj
				}
				return object.NewInteger(info.Size())
			},
			HelpText: `getsize(path) - Get file size in bytes

Returns the size in bytes of the specified file.`,
		},
		"getmtime": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 1); err != nil {
					return err
				}
				path, err := args[0].AsString()
				if err != nil {
					return err
				}

				info, errObj := statPath(o.config, path, "cannot get file mtime")
				if errObj != nil {
					return errObj
				}
				return object.NewFloat(float64(info.ModTime().Unix()))
			},
			HelpText: `getmtime(path) - Get file modification time

Returns the time of last modification of path as a Unix timestamp (seconds since epoch).`,
		},
	}, nil, "Common pathname manipulations")
}

func getLineSep() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}

func getOSName() string {
	switch runtime.GOOS {
	case "windows":
		return "nt"
	default:
		return "posix"
	}
}
