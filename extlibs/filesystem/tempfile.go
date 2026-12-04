package filesystem

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/extlibs/fssecurity"
	"github.com/paularlott/scriptling/object"
)

// tempfileLibraryInstance holds the configured tempfile library instance.
type tempfileLibraryInstance struct {
	config fssecurity.Config
}

// RegisterTempfile registers the tempfile library with a Scriptling instance.
func RegisterTempfile(registrar object.LibraryRegistrar, allowedPaths []string) {
	registrar.RegisterLibrary(NewTempfileLibrary(fssecurity.Config{AllowedPaths: allowedPaths}))
}

// NewTempfileLibrary creates a new tempfile library with the given configuration.
func NewTempfileLibrary(config fssecurity.Config) *object.Library {
	if config.AllowedPaths != nil {
		normalized := make([]string, 0, len(config.AllowedPaths))
		for _, p := range config.AllowedPaths {
			abs, err := filepath.Abs(p)
			if err != nil {
				continue
			}
			normalized = append(normalized, filepath.Clean(abs))
		}
		config.AllowedPaths = normalized
	}
	inst := &tempfileLibraryInstance{config: config}
	return inst.createLibrary()
}

func (t *tempfileLibraryInstance) createLibrary() *object.Library {
	return object.NewLibrary(TempfileLibraryName, map[string]*object.Builtin{
		"mkstemp": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				suffix, prefix, dir, oErr := parseTempfileKwargs(kwargs)
				if oErr != nil {
					return oErr
				}
				path, oErr := t.makeTempFile(ctx, suffix, prefix, dir)
				if oErr != nil {
					return oErr
				}
				return object.NewString(path)
			},
			HelpText: `mkstemp(suffix="", prefix="tmp", dir=None) - Create a temporary file

Creates and returns the path to a new temporary file. The file is created with
restrictive permissions (0600) and is readable/writable only by the owner.
Unlike Python's mkstemp, which returns (fd, path), this returns just the path
(the file is created and immediately closed).

Parameters:
  suffix  Suffix for the temporary file name (default "")
  prefix  Prefix for the temporary file name (default "tmp")
  dir     Directory to create the file in (default: system temp directory)`,
		},
		"mkdtemp": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				suffix, prefix, dir, oErr := parseTempfileKwargs(kwargs)
				if oErr != nil {
					return oErr
				}
				path, oErr := t.makeTempDir(ctx, suffix, prefix, dir)
				if oErr != nil {
					return oErr
				}
				return object.NewString(path)
			},
			HelpText: `mkdtemp(suffix="", prefix="tmp", dir=None) - Create a temporary directory

Creates and returns the path to a new temporary directory. The directory is
created with restrictive permissions (0700).

Parameters:
  suffix  Suffix for the temporary directory name (default "")
  prefix  Prefix for the temporary directory name (default "tmp")
  dir     Parent directory (default: system temp directory)`,
		},
		"TemporaryDirectory": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				return t.temporaryDirectory(ctx, kwargs, args)
			},
			HelpText: temporaryDirectoryHelp,
		},
		"gettempdir": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 0); err != nil {
					return err
				}
				return object.NewString(t.resolvedTempDir())
			},
			HelpText: `gettempdir() - Return the default temporary directory`,
		},
		"gettempprefix": {
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.ExactArgs(args, 0); err != nil {
					return err
				}
				return object.NewString("tmp")
			},
			HelpText: `gettempprefix() - Return the default temporary file name prefix ("tmp")`,
		},
	}, nil, "Temporary file and directory creation")
}

// resolvedTempDir returns the system temp dir if it is within the allowed
// paths, otherwise the first allowed path (or "." as a last resort).
func (t *tempfileLibraryInstance) resolvedTempDir() string {
	sys := os.TempDir()
	if t.config.IsPathAllowed(sys) {
		return sys
	}
	if t.config.AllowedPaths != nil && len(t.config.AllowedPaths) > 0 {
		return t.config.AllowedPaths[0]
	}
	return "."
}

func (t *tempfileLibraryInstance) makeTempFile(ctx context.Context, suffix, prefix, dir string) (string, object.Object) {
	if dir == "" {
		dir = t.resolvedTempDir()
	}
	if err := checkPathSecurity(t.config, dir); err != nil {
		return "", err
	}

	pattern := sanitizeTempPattern(prefix) + "*" + sanitizeTempPattern(suffix)
	var path string
	var createErr error
	object.RunBlocking(ctx, func() {
		f, err := os.CreateTemp(dir, pattern)
		if err != nil {
			createErr = err
			return
		}
		path = f.Name()
		f.Close()
	})
	if createErr != nil {
		return "", errors.NewError("cannot create temporary file: %s", createErr.Error())
	}
	if !t.config.IsPathAllowed(path) {
		os.Remove(path)
		return "", errors.NewPermissionError("access denied: temporary file '%s' is outside allowed directories", path)
	}
	return path, nil
}

func (t *tempfileLibraryInstance) makeTempDir(ctx context.Context, suffix, prefix, dir string) (string, object.Object) {
	if dir == "" {
		dir = t.resolvedTempDir()
	}
	if err := checkPathSecurity(t.config, dir); err != nil {
		return "", err
	}

	pattern := sanitizeTempPattern(prefix) + "*" + sanitizeTempPattern(suffix)
	var path string
	var mkdirErr error
	object.RunBlocking(ctx, func() {
		p, err := os.MkdirTemp(dir, pattern)
		if err != nil {
			mkdirErr = err
			return
		}
		path = p
	})
	if mkdirErr != nil {
		return "", errors.NewError("cannot create temporary directory: %s", mkdirErr.Error())
	}
	if !t.config.IsPathAllowed(path) {
		os.RemoveAll(path)
		return "", errors.NewPermissionError("access denied: temporary directory '%s' is outside allowed directories", path)
	}
	return path, nil
}

// parseTempfileKwargs reads the suffix/prefix/dir keyword arguments shared by
// mkstemp and mkdtemp.
func parseTempfileKwargs(kwargs object.Kwargs) (suffix, prefix, dir string, errObj object.Object) {
	if v := kwargs.Get("suffix"); v != nil {
		s, err := v.AsString()
		if err != nil {
			return "", "", "", err
		}
		suffix = s
	}
	if v := kwargs.Get("prefix"); v != nil {
		s, err := v.AsString()
		if err != nil {
			return "", "", "", err
		}
		prefix = s
	}
	if v := kwargs.Get("dir"); v != nil {
		if _, isNull := v.(*object.Null); isNull {
			return suffix, prefix, "", nil
		}
		s, err := v.AsString()
		if err != nil {
			return "", "", "", err
		}
		dir = s
	}
	if prefix == "" {
		prefix = "tmp"
	}
	return suffix, prefix, dir, nil
}

// sanitizeTempPattern removes "*" from prefix/suffix so os.CreateTemp/MkdirTemp
// use the * we insert as the sole random placeholder.
func sanitizeTempPattern(s string) string {
	return strings.ReplaceAll(s, "*", "")
}

const temporaryDirectoryHelp = `TemporaryDirectory(suffix="", prefix="tmp", dir=None, ignore_cleanup_errors=False, delete=True) - A temporary directory removed when done

Creates a new temporary directory, as mkdtemp does, and returns an object
whose name attribute is its path. Used with "with", the path is bound by "as"
and the directory and everything in it are removed when the block ends, even
if it raised. Without "with", call cleanup() to remove it: unlike Python it is
not removed when the object is garbage collected.

The directory is created and removed under the same allowed paths as the
rest of tempfile. Removal does not follow symbolic links: a link inside the
directory is removed, never what it points to.

Parameters:
  suffix                 Suffix for the directory name (default "")
  prefix                 Prefix for the directory name (default "tmp")
  dir                    Parent directory (default: gettempdir())
  ignore_cleanup_errors  Ignore errors while removing the directory
  delete                 Remove the directory when the with block ends (default True)

Example:
  import tempfile, os
  with tempfile.TemporaryDirectory() as tmp:
      os.write_file(os.path.join(tmp, "data.txt"), "hello")
  # tmp and its contents are gone here`

// tempDirData is the state behind a TemporaryDirectory instance.
type tempDirData struct {
	path         string
	ignoreErrors bool
	delete       bool
	config       fssecurity.Config
}

var temporaryDirectoryClass = &object.Class{
	Name: "TemporaryDirectory",
	Methods: map[string]object.Object{
		"cleanup": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				d, errObj := tempDirFrom(args)
				if errObj != nil {
					return errObj
				}
				if errObj := d.cleanup(ctx); errObj != nil {
					return errObj
				}
				return &object.Null{}
			},
			HelpText: `cleanup() - Remove the directory and everything in it`,
		},
		"__enter__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				d, errObj := tempDirFrom(args)
				if errObj != nil {
					return errObj
				}
				return object.NewString(d.path)
			},
		},
		"__exit__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				d, errObj := tempDirFrom(args)
				if errObj != nil {
					return errObj
				}
				if d.delete {
					if errObj := d.cleanup(ctx); errObj != nil {
						return errObj
					}
				}
				return object.NewBoolean(false)
			},
		},
	},
}

func tempDirFrom(args []object.Object) (*tempDirData, object.Object) {
	if len(args) < 1 {
		return nil, errors.NewError("missing self")
	}
	if inst, ok := args[0].(*object.Instance); ok {
		if d, ok := inst.NativeData.(*tempDirData); ok {
			return d, nil
		}
	}
	return nil, errors.NewTypeErrorTagged("expected a TemporaryDirectory")
}

// cleanup removes the directory tree. A directory already gone is not an
// error, so cleanup() followed by the end of a with block is fine.
func (d *tempDirData) cleanup(ctx context.Context) object.Object {
	if errObj := checkPathSecurity(d.config, d.path); errObj != nil {
		return errObj
	}
	var rmErr error
	object.RunBlocking(ctx, func() { rmErr = os.RemoveAll(d.path) })
	if rmErr != nil && !d.ignoreErrors {
		return pathErrorException("cannot remove temporary directory", rmErr)
	}
	return nil
}

func (t *tempfileLibraryInstance) temporaryDirectory(ctx context.Context, kwargs object.Kwargs, args []object.Object) object.Object {
	if errObj := errors.CheckKwargs("TemporaryDirectory", kwargs, "suffix", "prefix", "dir", "ignore_cleanup_errors", "delete"); errObj != nil {
		return errObj
	}
	if len(args) > 4 {
		return errors.NewTypeErrorTagged("TemporaryDirectory() takes at most 4 positional arguments (%d given)", len(args))
	}
	names := []string{"suffix", "prefix", "dir", "ignore_cleanup_errors"}
	arg := func(name string) object.Object {
		for i, n := range names {
			if n == name && i < len(args) {
				return args[i]
			}
		}
		if v, ok := kwargs.Lookup(name); ok {
			return v
		}
		return nil
	}
	str := func(name string) (string, object.Object) {
		v := arg(name)
		if v == nil || v.Type() == object.NULL_OBJ {
			return "", nil
		}
		return v.AsString()
	}
	suffix, errObj := str("suffix")
	if errObj != nil {
		return errObj
	}
	prefix, errObj := str("prefix")
	if errObj != nil {
		return errObj
	}
	if prefix == "" {
		prefix = "tmp"
	}
	dir, errObj := str("dir")
	if errObj != nil {
		return errObj
	}
	d := &tempDirData{delete: true, config: t.config}
	if v := arg("ignore_cleanup_errors"); v != nil {
		if d.ignoreErrors, errObj = v.AsBool(); errObj != nil {
			return errObj
		}
	}
	if v := arg("delete"); v != nil {
		if d.delete, errObj = v.AsBool(); errObj != nil {
			return errObj
		}
	}
	path, errObj := t.makeTempDir(ctx, suffix, prefix, dir)
	if errObj != nil {
		return errObj
	}
	d.path = path
	return object.NewInstanceWithData(temporaryDirectoryClass, map[string]object.Object{"name": object.NewString(path)}, d)
}
