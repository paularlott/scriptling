package stdlib_test

import (
	"testing"
	"time"
)

// zoneinfo reads the host's time zone database; skip where there is none.
func needTZData(t *testing.T) {
	t.Helper()
	for _, k := range []string{"Europe/London", "America/New_York", "Asia/Tokyo", "Australia/Sydney", "Asia/Kolkata"} {
		if _, err := time.LoadLocation(k); err != nil {
			t.Skipf("no time zone database on this host (%v)", err)
		}
	}
}

const zonePrelude = `from datetime import datetime, date, time, timedelta, timezone
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError
lon = ZoneInfo("Europe/London")
ny = ZoneInfo("America/New_York")`

// Expected values were produced with CPython 3.
func TestZoneInfoBasics(t *testing.T) {
	needTZData(t)
	runPyCases(t, newStdlibOnly, zonePrelude, []pyCase{
		{"str", `str(lon)`, "Europe/London"},
		{"repr", `repr(lon)`, "zoneinfo.ZoneInfo(key='Europe/London')"},
		{"key", `lon.key`, "Europe/London"},
		{"key keyword", `ZoneInfo(key="Asia/Tokyo").key`, "Asia/Tokyo"},
		{"isinstance", `isinstance(lon, ZoneInfo)`, "True"},
		{"equality", `[lon == ZoneInfo("Europe/London"), lon == ny, hash(lon) == hash(ZoneInfo("Europe/London"))]`, "[True, False, True]"},
		{"dict key", `{lon: 1}[ZoneInfo("Europe/London")]`, "1"},
		{"utc key", `str(datetime(2026, 1, 1, tzinfo=ZoneInfo("UTC")))`, "2026-01-01 00:00:00+00:00"},
		{"tzinfo methods", `[str(lon.utcoffset(datetime(2026, 7, 1))), lon.tzname(datetime(2026, 1, 1)), str(lon.dst(datetime(2026, 7, 1))), lon.utcoffset(None)]`,
			"['1:00:00', 'GMT', '1:00:00', None]"},
		{"fromutc", `str(lon.fromutc(datetime(2026, 7, 1, 11)))`, "2026-07-01 12:00:00+01:00"},
	})
}

func TestZoneInfoWithDatetime(t *testing.T) {
	needTZData(t)
	runPyCases(t, newStdlibOnly, zonePrelude+`
summer = datetime(2026, 7, 1, 12, tzinfo=lon)
winter = datetime(2026, 1, 1, 12, tzinfo=lon)`, []pyCase{
		{"summer str", `str(summer)`, "2026-07-01 12:00:00+01:00"},
		{"summer isoformat", `summer.isoformat()`, "2026-07-01T12:00:00+01:00"},
		{"winter str", `str(winter)`, "2026-01-01 12:00:00+00:00"},
		{"utcoffset", `[str(summer.utcoffset()), str(winter.utcoffset())]`, "['1:00:00', '0:00:00']"},
		{"tzname", `[summer.tzname(), winter.tzname()]`, "['BST', 'GMT']"},
		{"dst", `[str(summer.dst()), str(winter.dst())]`, "['1:00:00', '0:00:00']"},
		{"tzinfo", `[summer.tzinfo == lon, str(summer.tzinfo)]`, "[True, 'Europe/London']"},
		{"repr", `repr(summer)`, "datetime.datetime(2026, 7, 1, 12, 0, tzinfo=zoneinfo.ZoneInfo(key='Europe/London'))"},
		{"strftime", `summer.strftime("%H:%M %Z %z")`, "12:00 BST +0100"},
		{"timetuple isdst", `[summer.timetuple()[8], winter.timetuple()[8]]`, "[1, 0]"},
		{"astimezone zone", `str(summer.astimezone(ny))`, "2026-07-01 07:00:00-04:00"},
		{"astimezone tzname", `summer.astimezone(ny).tzname()`, "EDT"},
		{"astimezone utc", `str(summer.astimezone(timezone.utc))`, "2026-07-01 11:00:00+00:00"},
		{"from fixed offset", `str(datetime(2026, 7, 1, 11, tzinfo=timezone.utc).astimezone(lon))`, "2026-07-01 12:00:00+01:00"},
		{"cross-zone equality", `summer == summer.astimezone(ny)`, "True"},
		{"cross-zone difference", `str(summer.astimezone(ny) - summer)`, "0:00:00"},
		{"cross-zone ordering", `[summer < datetime(2026, 7, 1, 12, tzinfo=ny), summer > datetime(2026, 7, 1, 6, tzinfo=ny)]`, "[True, True]"},
		{"fixed vs zone equality", `summer == datetime(2026, 7, 1, 11, tzinfo=timezone.utc)`, "True"},
		{"difference across zones", `str(datetime(2026, 7, 1, 12, tzinfo=ny) - summer)`, "5:00:00"},
		{"now", `n = datetime.now(ZoneInfo("Asia/Tokyo"))
[str(n.utcoffset()), n.tzname()]`, "['9:00:00', 'JST']"},
		{"fromtimestamp", `str(datetime.fromtimestamp(0, ZoneInfo("Australia/Sydney")))`, "1970-01-01 10:00:00+10:00"},
		{"replace tzinfo", `str(summer.replace(tzinfo=ZoneInfo("Asia/Kolkata")))`, "2026-07-01 12:00:00+05:30"},
		{"replace keeps zone", `str(summer.replace(month=12))`, "2026-12-01 12:00:00+00:00"},
		{"combine", `str(datetime.combine(date(2026, 7, 1), time(9, 30), tzinfo=lon))`, "2026-07-01 09:30:00+01:00"},
		{"timetz has no offset", `[str(summer.timetz()), summer.timetz().tzinfo == lon]`, "['12:00:00', True]"},
		{"timestamp", `summer.timestamp()`, "1782903600.0"},
	})
}

// Python adds a timedelta to an aware datetime's wall clock and keeps its
// tzinfo; two datetimes in the same zone subtract on the wall clock too.
func TestZoneInfoArithmeticAcrossDST(t *testing.T) {
	needTZData(t)
	runPyCases(t, newStdlibOnly, zonePrelude+`
before = datetime(2026, 3, 28, 12, tzinfo=lon)`, []pyCase{
		{"add a day", `str(before + timedelta(days=1))`, "2026-03-29 12:00:00+01:00"},
		{"same zone difference", `str((before + timedelta(days=1)) - before)`, "1 day, 0:00:00"},
		{"utc difference", `str((before + timedelta(days=1)).astimezone(timezone.utc) - before.astimezone(timezone.utc))`, "23:00:00"},
		{"subtract hours", `str(datetime(2026, 10, 25, 12, tzinfo=lon) - timedelta(hours=24))`, "2026-10-24 12:00:00+01:00"},
		// fold=0: the first of a repeated hour.
		{"ambiguous hour", `str(datetime(2026, 10, 25, 1, 30, tzinfo=lon))`, "2026-10-25 01:30:00+01:00"},
		{"ambiguous hour instant", `str(datetime(2026, 10, 25, 1, 30, tzinfo=lon).astimezone(timezone.utc))`, "2026-10-25 00:30:00+00:00"},
		// A skipped wall time is the instant Python's fold=0 gives (the
		// offset before the change), shown on the clock after it.
		{"skipped hour instant", `str(datetime(2026, 3, 29, 1, 30, tzinfo=lon).astimezone(timezone.utc))`, "2026-03-29 01:30:00+00:00"},
		{"new york", `str(datetime(2026, 11, 1, 1, 30, tzinfo=ny))`, "2026-11-01 01:30:00-04:00"},
	})
}

func TestZoneInfoErrors(t *testing.T) {
	needTZData(t)
	runPyCases(t, newStdlibOnly, zonePrelude, []pyCase{
		{"unknown", pyErr(`ZoneInfo("Nope/Zone")`), "ZoneInfoNotFoundError: No time zone found with key Nope/Zone"},
		{"catch as KeyError", "try:\n    ZoneInfo('Nope/Zone')\n    r = 'none'\nexcept KeyError:\n    r = 'KeyError'\nr", "KeyError"},
		{"catch as LookupError", "try:\n    ZoneInfo('Nope/Zone')\n    r = 'none'\nexcept LookupError:\n    r = 'LookupError'\nr", "LookupError"},
		{"catch by name", "try:\n    ZoneInfo('Nope/Zone')\n    r = 'none'\nexcept ZoneInfoNotFoundError:\n    r = 'ok'\nr", "ok"},
		{"Local is not a key", pyErr(`ZoneInfo("Local")`), "ZoneInfoNotFoundError: No time zone found with key Local"},
		{"not a str", pyErr(`ZoneInfo(5)`) + ".startswith('TypeError')", "True"},
		{"no key", pyErr(`ZoneInfo()`) + ".startswith('TypeError')", "True"},
		{"bad tzinfo", pyErr(`datetime(2026, 1, 1, tzinfo="Europe/London")`) + ".startswith('TypeError')", "True"},
		{"reassigned key", "z = ZoneInfo('Europe/London')\nz._zonekey = 'Nope/Zone'\n" + pyErr(`datetime(2026, 1, 1, tzinfo=z)`), "ZoneInfoNotFoundError: No time zone found with key Nope/Zone"},
		{"look-alike", "class F:\n    _zonekey = 'Europe/London'\n" + pyErr(`ZoneInfo.utcoffset(F(), None)`), "TypeError: descriptor 'utcoffset' requires a 'zoneinfo.ZoneInfo' object"},
	})
}

// A key can never name a file outside the zone database.
func TestZoneInfoRejectsPathKeys(t *testing.T) {
	needTZData(t)
	p := newStdlibOnly()
	for _, key := range []string{
		"", "/etc/passwd", "/usr/share/zoneinfo/Europe/London", "../etc/passwd", "Europe/../../etc/passwd",
		"Europe/../Europe/London", "./UTC", "Europe/./London", "Europe//London", "Europe/London/",
		"Europe\\London", "..\\..\\windows", "a\x00b", "Europe/London\x00", "~/zone", "Europe/Lon don",
		"..", ".", "C:/Windows", string(make([]byte, 300)),
	} {
		p.SetVar("key", key)
		result, err := p.Eval("from zoneinfo import ZoneInfo\n" + pyErr("ZoneInfo(key)"))
		if err != nil {
			t.Fatalf("%q: eval: %v", key, err)
		}
		got, _ := result.AsString()
		if len(got) < 11 || got[:11] != "ValueError:" {
			t.Errorf("ZoneInfo(%q) = %q, want a ValueError", key, got)
		}
	}
}
