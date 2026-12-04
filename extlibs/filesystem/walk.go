package filesystem

import (
	"context"
	"os"
	"path/filepath"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/evaliface"
	"github.com/paularlott/scriptling/extlibs/fssecurity"
	"github.com/paularlott/scriptling/libutil"
	"github.com/paularlott/scriptling/object"
)

const walkHelp = `walk(top, topdown=True, onerror=None, followlinks=False) - Walk a directory tree

Yields a (dirpath, dirnames, filenames) tuple for each directory in the tree
rooted at top, as Python's os.walk does. With topdown=True (the default) a
directory is yielded before its subdirectories, and removing names from
dirnames in place (del dirnames[i], dirnames[:] = [...]) stops the walk
descending into them. With topdown=False subdirectories are yielded first.

Every directory is held to the allowed paths: one outside them raises
PermissionError, as any other file access there does. A directory that
cannot be read (missing, no permission) is skipped, as in Python, or passed
to onerror(exc) when onerror is given. A symbolic link to a directory is
listed in dirnames and only descended into with followlinks=True; a link
whose target is outside the allowed paths is listed in filenames and never
entered.

Example:
  import os
  for dirpath, dirnames, filenames in os.walk("src"):
      dirnames[:] = [d for d in dirnames if not d.startswith(".")]
      for name in filenames:
          if name.endswith(".py"):
              print(os.path.join(dirpath, name))`

// walkDir is one directory read by os.walk: its path as yielded, the dirnames
// list handed to the script (which may prune it), and which names are links.
type walkDir struct {
	path  string
	dirs  *object.List
	files *object.List
	links map[string]bool
	next  int // bottom-up: index of the next dirnames entry to descend into
}

type walker struct {
	ctx         context.Context
	config      fssecurity.Config
	onerror     object.Object
	followlinks bool
	visited     map[string]bool // real paths entered, when following links
}

// osWalk implements os.walk.
func osWalk(ctx context.Context, config fssecurity.Config, kwargs object.Kwargs, args ...object.Object) object.Object {
	if errObj := errors.CheckKwargs("walk", kwargs, "top", "topdown", "onerror", "followlinks"); errObj != nil {
		return errObj
	}
	if len(args) > 4 {
		return errors.NewTypeErrorTagged("walk() takes at most 4 arguments (%d given)", len(args))
	}
	arg := func(i int, name string) object.Object {
		if i < len(args) {
			return args[i]
		}
		if v, ok := kwargs.Lookup(name); ok {
			return v
		}
		return nil
	}

	topObj := arg(0, "top")
	if topObj == nil {
		return errors.NewTypeErrorTagged("walk() missing required argument: 'top'")
	}
	top, errObj := topObj.AsString()
	if errObj != nil {
		return errObj
	}
	topdown, followlinks := true, false
	if v := arg(1, "topdown"); v != nil {
		if topdown, errObj = v.AsBool(); errObj != nil {
			return errObj
		}
	}
	if v := arg(3, "followlinks"); v != nil {
		if followlinks, errObj = v.AsBool(); errObj != nil {
			return errObj
		}
	}
	w := &walker{ctx: ctx, config: config, followlinks: followlinks}
	if v := arg(2, "onerror"); v != nil && v.Type() != object.NULL_OBJ {
		w.onerror = v
	}
	if followlinks {
		w.visited = map[string]bool{}
	}

	if errObj := checkPathSecurity(config, top); errObj != nil {
		return errObj
	}

	first, errObj := w.read(top)
	if errObj != nil {
		return errObj
	}
	if topdown {
		return w.topDown(first)
	}
	return w.bottomUp(first)
}

// read lists one directory. A directory that cannot be read gives (nil, nil)
// after onerror has seen it; a path outside the allowed paths, a raised
// onerror, a limit or a cancellation is returned as an error.
func (w *walker) read(path string) (*walkDir, object.Object) {
	if errObj := libutil.CancelledError(w.ctx); errObj != nil {
		return nil, errObj
	}
	// A sandbox violation unwinds like every other file access outside the
	// allowed paths; it is never skipped or handed to onerror.
	if errObj := checkPathSecurity(w.config, path); errObj != nil {
		return nil, errObj
	}
	if w.visited != nil {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, w.report(pathErrorException("cannot read directory", err))
		}
		if w.visited[real] {
			return nil, nil // a link back to a directory already walked
		}
		w.visited[real] = true
	}

	var entries []os.DirEntry
	var readErr error
	object.RunBlocking(w.ctx, func() { entries, readErr = os.ReadDir(path) })
	if readErr != nil {
		return nil, w.report(pathErrorException("cannot read directory", readErr))
	}

	dirs, errObj := libutil.NewResultList(w.ctx, 0)
	if errObj != nil {
		return nil, errObj
	}
	files, errObj := libutil.NewResultList(w.ctx, 0)
	if errObj != nil {
		return nil, errObj
	}
	d := &walkDir{path: path}
	for _, entry := range entries {
		name := entry.Name()
		isDir := entry.IsDir()
		if entry.Type()&os.ModeSymlink != 0 {
			// Like Python, a link to a directory counts as a directory, but
			// its target is only looked at when it is inside the allowed
			// paths, so a link cannot reveal anything about the outside.
			full := filepath.Join(path, name)
			if w.config.IsPathAllowed(full) {
				var info os.FileInfo
				var statErr error
				object.RunBlocking(w.ctx, func() { info, statErr = os.Stat(full) })
				isDir = statErr == nil && info.IsDir()
			}
			if isDir {
				if d.links == nil {
					d.links = map[string]bool{}
				}
				d.links[name] = true
			}
		}
		target := files
		if isDir {
			target = dirs
		}
		if errObj := target.Add(object.NewString(name)); errObj != nil {
			return nil, errObj
		}
	}
	d.dirs, d.files = dirs.List(), files.List()
	return d, nil
}

// report hands a skipped directory's error to onerror, returning what onerror
// raised (nil when there is no onerror or it returned normally).
func (w *walker) report(exc object.Object) object.Object {
	if w.onerror == nil {
		return nil
	}
	// onerror receives the exception as a value, not as one being raised.
	if ex, ok := exc.(*object.Exception); ok {
		value := *ex
		value.Raised = false
		exc = &value
	}
	var result object.Object
	if builtin, ok := w.onerror.(*object.Builtin); ok {
		result = builtin.Fn(w.ctx, object.NewKwargs(nil), exc)
	} else if eval := evaliface.FromContext(w.ctx); eval != nil {
		result = eval.CallObjectFunction(w.ctx, w.onerror, []object.Object{exc}, nil, nil)
	} else {
		return errors.NewError("evaluator not available in context")
	}
	if object.IsError(result) {
		return result
	}
	if ex, ok := result.(*object.Exception); ok && ex.Raised {
		return result
	}
	return nil
}

// children returns the subdirectories of d to descend into, read from its
// dirnames list now, so the script's pruning is honoured.
func (w *walker) children(d *walkDir) ([]string, object.Object) {
	names, errObj := d.dirs.AsList()
	if errObj != nil {
		return nil, errObj
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		name, errObj := n.AsString()
		if errObj != nil {
			return nil, errObj
		}
		if d.links[name] && !w.followlinks {
			continue
		}
		out = append(out, filepath.Join(d.path, name))
	}
	return out, nil
}

func (d *walkDir) tuple() object.Object {
	return &object.Tuple{Elements: []object.Object{object.NewString(d.path), d.dirs, d.files}}
}

// topDown yields each directory before its subdirectories, descending only
// into the names left in dirnames once the script has had the tuple.
func (w *walker) topDown(first *walkDir) object.Object {
	var pending []string // directories still to read, next at the end
	var last *walkDir    // the directory yielded last, not yet descended into
	started := false
	return object.NewIterator(func() (object.Object, bool) {
		if !started {
			started = true
			if first == nil {
				return nil, false
			}
			last = first
			return first.tuple(), true
		}
		for {
			if last != nil {
				kids, errObj := w.children(last)
				last = nil
				if errObj != nil {
					return errObj, true
				}
				for i := len(kids) - 1; i >= 0; i-- {
					pending = append(pending, kids[i])
				}
			}
			if len(pending) == 0 {
				return nil, false
			}
			path := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			d, errObj := w.read(path)
			if errObj != nil {
				return errObj, true
			}
			if d != nil {
				last = d
				return d.tuple(), true
			}
		}
	})
}

// bottomUp yields each directory after all of its subdirectories.
func (w *walker) bottomUp(first *walkDir) object.Object {
	var stack []*walkDir
	if first != nil {
		stack = append(stack, first)
	}
	return object.NewIterator(func() (object.Object, bool) {
		for len(stack) > 0 {
			d := stack[len(stack)-1]
			kids, errObj := w.children(d)
			if errObj != nil {
				return errObj, true
			}
			if d.next < len(kids) {
				child := kids[d.next]
				d.next++
				c, errObj := w.read(child)
				if errObj != nil {
					return errObj, true
				}
				if c != nil {
					stack = append(stack, c)
				}
				continue
			}
			stack = stack[:len(stack)-1]
			return d.tuple(), true
		}
		return nil, false
	})
}
