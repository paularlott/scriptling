package stdlib

import (
	"context"
	"strings"
	"time"

	"github.com/paularlott/scriptling/errors"
	"github.com/paularlott/scriptling/object"
)

// The zoneinfo library: IANA time zones as tzinfo objects for datetime.
//
// Zone data comes from the host's time zone database, through Go's
// time.LoadLocation (the ZONEINFO environment variable, the system
// database such as /usr/share/zoneinfo, or Go's own zoneinfo.zip). The
// embedded time/tzdata package is deliberately not linked: it would add about
// 450 KB to every program embedding Scriptling. On a host with no database
// (Windows without Go installed, a minimal container) every key raises
// ZoneInfoNotFoundError unless the embedding program imports time/tzdata
// itself.
//
// A key is validated before it reaches the loader, so it can only ever name
// a zone inside the database: absolute paths, "." and ".." components,
// backslashes, NUL and characters no zone name uses are refused.
//
// An aware datetime holds the zone's *time.Location (see datetime_tz.go);
// its tzKey has zone set to the key, which is how datetime finds the
// ZoneInfo again.

// zoneInfoErrorType is the exception type ZoneInfoNotFoundError raises with.
const zoneInfoErrorType = "ZoneInfoNotFoundError"

// maxZoneKeyLen bounds a key; the longest real one is about 30 characters.
const maxZoneKeyLen = 255

func zoneNotFound(key string) object.Object {
	return &object.Exception{
		Message:       "No time zone found with key " + key,
		ExceptionType: zoneInfoErrorType,
		TypeChain:     []string{zoneInfoErrorType, object.ExceptionTypeKeyError},
		Args:          []object.Object{object.NewString("No time zone found with key " + key)},
		Raised:        true,
	}
}

// zoneInfoNotFoundClass is zoneinfo.ZoneInfoNotFoundError, a KeyError.
var zoneInfoNotFoundClass = object.RegisterExceptionClass(&object.Builtin{
	Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
		if err := errors.NoKwargs(zoneInfoErrorType, kwargs); err != nil {
			return err
		}
		msg := ""
		if len(args) > 0 {
			msg = args[0].Inspect()
			if s, ok := args[0].(*object.String); ok {
				msg = s.StringValue()
			}
		}
		return &object.Exception{Message: msg, ExceptionType: zoneInfoErrorType, TypeChain: []string{zoneInfoErrorType, object.ExceptionTypeKeyError}, Args: args}
	},
	HelpText: "ZoneInfoNotFoundError([message]) - No zone has the key (a KeyError)",
	Repr:     "<class 'zoneinfo.ZoneInfoNotFoundError'>",
}, zoneInfoErrorType)

// validateZoneKey refuses a key that is not a normalised relative path of
// the characters zone names use, so it can never reach outside the
// database.
func validateZoneKey(key string) object.Object {
	switch {
	case key == "":
		return errors.NewValueError("ZoneInfo keys must be normalized relative paths, got: ''")
	case len(key) > maxZoneKeyLen:
		return errors.NewValueError("ZoneInfo key is too long (%d characters)", len(key))
	case strings.IndexByte(key, 0) >= 0:
		return errors.NewValueError("embedded null byte")
	case strings.HasPrefix(key, "/"):
		return errors.NewValueError("ZoneInfo keys may not be absolute paths, got: %s", key)
	case strings.ContainsRune(key, '\\'):
		return errors.NewValueError("ZoneInfo keys may not contain backslashes, got: %s", key)
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.NewValueError("ZoneInfo keys must be normalized relative paths, got: %s", key)
		}
	}
	for _, r := range key {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '/' || r == '_' || r == '-' || r == '+' || r == '.'
		if !ok {
			return errors.NewValueError("ZoneInfo key contains an invalid character, got: %s", key)
		}
	}
	return nil
}

// loadZone returns the shared location for a key, loading it on first use.
func loadZone(key string) (*time.Location, object.Object) {
	if errObj := validateZoneKey(key); errObj != nil {
		return nil, errObj
	}
	k := tzKey{zone: key}
	tzMu.Lock()
	loc, ok := tzLocations[k]
	tzMu.Unlock()
	if ok {
		return loc, nil
	}
	// "Local" is Go's name for the process's zone, not a database key.
	if key == "Local" {
		return nil, zoneNotFound(key)
	}
	loaded, err := time.LoadLocation(key)
	if err != nil || loaded == nil {
		return nil, zoneNotFound(key)
	}
	if loaded == time.UTC {
		// Naive datetimes are held in time.UTC, so the UTC zone needs a
		// location of its own.
		loaded = time.FixedZone("UTC", 0)
	}
	tzMu.Lock()
	defer tzMu.Unlock()
	if loc, ok := tzLocations[k]; ok {
		return loc, nil
	}
	registerLocation(k, loaded)
	return loaded, nil
}

// zoneInfoClassRef is ZoneInfoClass, set in init() so datetime can make
// ZoneInfo instances without an initialization cycle.
var zoneInfoClassRef *object.Class

func init() { zoneInfoClassRef = ZoneInfoClass }

// zoneInfoInstance returns a ZoneInfo for a loaded key: the tzinfo of a
// datetime in that zone. A new instance each time, as instances are mutable
// and must not be shared between interpreters; equal keys compare equal.
func zoneInfoInstance(key string) *object.Instance {
	inst := object.NewInstance(zoneInfoClassRef)
	setZoneInfoFields(inst, key)
	return inst
}

const zoneKeyField = "_zonekey"

func setZoneInfoFields(inst *object.Instance, key string) {
	inst.SetField(zoneKeyField, object.NewString(key))
	inst.SetField("key", object.NewString(key))
}

// zoneInfoKey reads the key of a ZoneInfo instance (or one of a subclass);
// ok is false for anything else.
func zoneInfoKey(o object.Object) (string, bool) {
	inst, ok := o.(*object.Instance)
	if !ok || !classIs(inst.Class, zoneInfoClassRef) {
		return "", false
	}
	s, ok := inst.Field(zoneKeyField).(*object.String)
	if !ok {
		return "", false
	}
	return s.StringValue(), true
}

// zoneResolve is the instant of wall clock w (held in UTC) in zone loc, as
// Python resolves it with fold=0: the earlier instant of a repeated hour, and
// for a skipped hour the offset in force before the change.
func zoneResolve(w time.Time, loc *time.Location) time.Time {
	wall := w.Unix()
	offAt := func(u int64) int64 {
		_, o := time.Unix(u, 0).In(loc).Zone()
		return int64(o)
	}
	before := offAt(wall - 86400)
	best, found := int64(0), false
	for _, o := range [...]int64{before, offAt(wall), offAt(wall + 86400)} {
		u := wall - o
		if offAt(u) == o && (!found || u < best) {
			best, found = u, true
		}
	}
	if !found {
		best = wall - before
	}
	return time.Unix(best, int64(w.Nanosecond())).In(loc)
}

// isZoneLocation reports whether loc is a ZoneInfo's location. It takes no
// lock (see zoneLocs).
func isZoneLocation(loc *time.Location) bool {
	m := zoneLocs.Load()
	if m == nil {
		return false
	}
	_, ok := (*m)[loc]
	return ok
}

// dateIn is time.Date, resolving a wall clock in a ZoneInfo's zone as
// Python does (see zoneResolve).
func dateIn(year int, month time.Month, day, hour, min, sec, nsec int, loc *time.Location) time.Time {
	if isZoneLocation(loc) {
		return zoneResolve(time.Date(year, month, day, hour, min, sec, nsec, time.UTC), loc)
	}
	return time.Date(year, month, day, hour, min, sec, nsec, loc)
}

// zoneDST is the daylight saving adjustment in force at t in a zone, in
// seconds: the offset less the zone's standard offset nearest in time.
func zoneDST(t time.Time) int {
	if !t.IsDST() {
		return 0
	}
	_, off := t.Zone()
	probe := t
	for range 8 {
		start, _ := probe.ZoneBounds()
		if start.IsZero() {
			break
		}
		probe = start.Add(-time.Second)
		if !probe.IsDST() {
			_, std := probe.Zone()
			return off - std
		}
	}
	probe = t
	for range 8 {
		_, end := probe.ZoneBounds()
		if end.IsZero() {
			break
		}
		probe = end
		if !probe.IsDST() {
			_, std := probe.Zone()
			return off - std
		}
	}
	return 3600
}

// zoneInfoSelf reads a ZoneInfo method's receiver.
func zoneInfoSelf(name string, args []object.Object, kwargs object.Kwargs, nargs int) (string, *time.Location, object.Object) {
	if err := errors.NoKwargs(name, kwargs); err != nil {
		return "", nil, err
	}
	if len(args) < 1 {
		return "", nil, errors.NewTypeErrorTagged("%s() needs a ZoneInfo", name)
	}
	key, ok := zoneInfoKey(args[0])
	if !ok {
		return "", nil, errors.NewTypeErrorTagged("descriptor '%s' requires a 'zoneinfo.ZoneInfo' object", name)
	}
	if len(args)-1 != nargs {
		return "", nil, errors.NewTypeErrorTagged("%s() takes exactly %d argument(s) (%d given)", name, nargs, len(args)-1)
	}
	loc, errObj := loadZone(key)
	if errObj != nil {
		return "", nil, errObj
	}
	return key, loc, nil
}

// zoneInfoAt resolves a tzinfo method's dt argument to an instant in loc:
// dt's wall clock read in the zone, as Python's ZoneInfo does whatever dt's
// own tzinfo is. ok is false for None.
func zoneInfoAt(name string, dt object.Object, loc *time.Location) (time.Time, bool, object.Object) {
	if dt.Type() == object.NULL_OBJ {
		return time.Time{}, false, nil
	}
	inst, ok := dt.(*object.Instance)
	if !ok || !classIs(inst.Class, DatetimeClass) {
		return time.Time{}, false, errors.NewTypeErrorTagged("%s() argument must be a datetime or None, not %s", name, object.PythonTypeName(dt))
	}
	t, errObj := getTimeFromInstance(inst)
	if errObj != nil {
		return time.Time{}, false, errObj
	}
	return zoneResolve(wallClock(t), loc), true, nil
}

// ZoneInfoClass is zoneinfo.ZoneInfo.
var ZoneInfoClass = &object.Class{
	Name: "ZoneInfo",
	Methods: map[string]object.Object{
		"__init__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if kwargs.Len() > 0 {
					if err := errors.CheckKwargs("ZoneInfo", kwargs, "key"); err != nil {
						return err
					}
				}
				if len(args) < 1 {
					return errors.NewTypeErrorTagged("ZoneInfo.__init__ needs a ZoneInfo")
				}
				self, ok := args[0].(*object.Instance)
				if !ok {
					return errors.NewTypeErrorTagged("ZoneInfo.__init__ needs a ZoneInfo")
				}
				var keyObj object.Object
				switch {
				case len(args) == 2 && !kwargs.Has("key"):
					keyObj = args[1]
				case len(args) == 1 && kwargs.Has("key"):
					keyObj = kwargs.Get("key")
				case len(args) == 1:
					return errors.NewTypeErrorTagged("ZoneInfo() missing required argument 'key' (pos 1)")
				default:
					return errors.NewTypeErrorTagged("ZoneInfo() takes exactly 1 argument (%d given)", len(args)-1+kwargs.Len())
				}
				ks, ok := keyObj.(*object.String)
				if !ok {
					return errors.NewTypeErrorTagged("ZoneInfo key must be a str, not %s", object.PythonTypeName(keyObj))
				}
				key := ks.StringValue()
				if _, errObj := loadZone(key); errObj != nil {
					return errObj
				}
				setZoneInfoFields(self, key)
				return &object.Null{}
			},
			HelpText: `ZoneInfo(key) - The IANA time zone with the given key

key is a zone name such as "Europe/London" or "America/New_York". Use the
result as a datetime tzinfo: datetime(..., tzinfo=ZoneInfo(key)),
datetime.now(ZoneInfo(key)) or dt.astimezone(ZoneInfo(key)). Offsets,
abbreviations and daylight saving follow the zone's rules for each instant.

Raises:
  ZoneInfoNotFoundError  No zone has the key (a KeyError)
  ValueError             The key is not a valid zone name (an absolute
                         path, a ".." component, a backslash, ...)`,
		},
		"utcoffset": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				_, loc, errObj := zoneInfoSelf("utcoffset", args, kwargs, 1)
				if errObj != nil {
					return errObj
				}
				t, ok, errObj := zoneInfoAt("utcoffset", args[1], loc)
				if errObj != nil || !ok {
					return orNull(errObj)
				}
				_, off := t.Zone()
				return createTimedeltaInstance(float64(off))
			},
			HelpText: "utcoffset(dt) - The zone's offset from UTC at dt's wall time, as a timedelta (None for None)",
		},
		"dst": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				_, loc, errObj := zoneInfoSelf("dst", args, kwargs, 1)
				if errObj != nil {
					return errObj
				}
				t, ok, errObj := zoneInfoAt("dst", args[1], loc)
				if errObj != nil || !ok {
					return orNull(errObj)
				}
				return createTimedeltaInstance(float64(zoneDST(t)))
			},
			HelpText: "dst(dt) - The daylight saving adjustment at dt's wall time, as a timedelta (None for None)",
		},
		"tzname": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				_, loc, errObj := zoneInfoSelf("tzname", args, kwargs, 1)
				if errObj != nil {
					return errObj
				}
				t, ok, errObj := zoneInfoAt("tzname", args[1], loc)
				if errObj != nil || !ok {
					return orNull(errObj)
				}
				name, _ := t.Zone()
				return object.NewString(name)
			},
			HelpText: "tzname(dt) - The zone's abbreviation at dt's wall time, e.g. 'BST' (None for None)",
		},
		"fromutc": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				_, loc, errObj := zoneInfoSelf("fromutc", args, kwargs, 1)
				if errObj != nil {
					return errObj
				}
				inst, ok := args[1].(*object.Instance)
				if !ok || !classIs(inst.Class, DatetimeClass) {
					return errors.NewTypeErrorTagged("fromutc: argument must be a datetime")
				}
				t, errObj := getTimeFromInstance(inst)
				if errObj != nil {
					return errObj
				}
				// dt's wall clock is UTC; the result is that instant here.
				return createDatetimeInstance(wallClock(t).In(loc))
			},
			HelpText: "fromutc(dt) - The datetime in this zone of the instant whose UTC wall time dt holds",
		},
		"__str__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				key, _, errObj := zoneInfoSelf("__str__", args, kwargs, 0)
				if errObj != nil {
					return errObj
				}
				return object.NewString(key)
			},
			HelpText: "__str__() - The key",
		},
		"__repr__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				key, _, errObj := zoneInfoSelf("__repr__", args, kwargs, 0)
				if errObj != nil {
					return errObj
				}
				return object.NewString(zoneInfoRepr(key))
			},
			HelpText: "__repr__() - zoneinfo.ZoneInfo(key='...')",
		},
		"__eq__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				if err := errors.NoKwargs("__eq__", kwargs); err != nil {
					return err
				}
				if len(args) != 2 {
					return object.NewBoolean(false)
				}
				a, ok1 := zoneInfoKey(args[0])
				b, ok2 := zoneInfoKey(args[1])
				return object.NewBoolean(ok1 && ok2 && a == b)
			},
			HelpText: "__eq__(other) - ZoneInfos with the same key are equal",
		},
		"__hash__": &object.Builtin{
			Fn: func(ctx context.Context, kwargs object.Kwargs, args ...object.Object) object.Object {
				key, _, errObj := zoneInfoSelf("__hash__", args, kwargs, 0)
				if errObj != nil {
					return errObj
				}
				var h int64 = 1469598103934665603
				for i := 0; i < len(key); i++ {
					h = (h ^ int64(key[i])) * 1099511628211
				}
				return object.NewInteger(h)
			},
			HelpText: "__hash__() - Hash of the key",
		},
	},
}

func zoneInfoRepr(key string) string {
	return "zoneinfo.ZoneInfo(key=" + object.ReprString(key) + ")"
}

// classIs reports whether c is base or derives from it.
func classIs(c, base *object.Class) bool {
	for ; c != nil; c = c.BaseClass {
		if c == base {
			return true
		}
	}
	return false
}

func orNull(errObj object.Object) object.Object {
	if errObj != nil {
		return errObj
	}
	return &object.Null{}
}

// ZoneinfoLibrary is Python's zoneinfo module.
var ZoneinfoLibrary = object.NewLibrary(ZoneinfoLibraryName, nil, map[string]object.Object{
	"ZoneInfo":              ZoneInfoClass,
	"ZoneInfoNotFoundError": zoneInfoNotFoundClass,
}, "IANA time zones for datetime (zone data from the host's time zone database)")
