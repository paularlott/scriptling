# class Color(str, Enum) / class Pri(int, Enum) / (float, Enum): enum
# members that are also values of the mixed-in type. Every assertion here
# holds in CPython 3.12+ too.
import enum
import json
from enum import Enum, auto


class Color(str, Enum):
    RED = "red"
    GREEN = "green"

    def shout(self):
        return self.upper() + "!"


class Pri(int, Enum):
    LOW = 1
    HIGH = 2


class Ratio(float, Enum):
    HALF = 0.5
    ONE = 1


class Dotted(str, enum.Enum):
    X = "x"


# str mixin: str() and format() are the Color.RED form (3.12+), but the
# member is a str equal to, hashing as and JSON-encoding as its value.
assert str(Color.RED) == "Color.RED"
assert f"{Color.RED}" == "Color.RED" and format(Color.RED) == "Color.RED"
assert f"{Color.RED:>10}" == " Color.RED" and "%s" % Color.RED == "Color.RED"
assert repr(Color.RED) == "<Color.RED: 'red'>"
assert Color.RED == "red" and "red" == Color.RED and Color.RED != "green"
assert Color.RED != Color.GREEN
assert isinstance(Color.RED, str) and isinstance(Color.RED, Enum) and isinstance(Color.RED, Color)
assert not isinstance(Color.RED, int)
assert Color.RED.upper() == "RED" and Color.RED.startswith("r") and Color.RED.shout() == "RED!"
assert Color("red") is Color.RED and Color["RED"] is Color.RED
assert Color.RED.value == "red" and Color.RED.name == "RED"
assert json.dumps(Color.RED) == '"red"' and json.dumps({"k": Color.RED}) == '{"k": "red"}'
assert hash(Color.RED) == hash("red")
assert {Color.RED: 1}["red"] == 1 and {"red": 2}[Color.RED] == 2
assert Color.RED in {"red"} and "red" in [Color.RED]
assert Color.RED + "x" == "redx" and len(Color.RED) == 3 and "e" in Color.RED and Color.RED[0] == "r"
assert Color.RED < "zzz"
assert ", ".join([Color.RED, Color.GREEN]) == "red, green"
assert list(Color) == [Color.RED, Color.GREEN] and len(Color) == 2
assert sorted([Color.GREEN, Color.RED]) == [Color.GREEN, Color.RED]
assert str(Dotted.X) == "Dotted.X" and Dotted.X == "x"
try:
    Color("blue")
    assert False
except ValueError as e:
    assert str(e) == "'blue' is not a valid Color"
try:
    format(Color.RED, "x")
    assert False
except ValueError:
    pass

# int mixin: arithmetic, ordering and indexing as the int; str() is P.A.
assert str(Pri.LOW) == "Pri.LOW" and f"{Pri.LOW}" == "Pri.LOW" and f"{Pri.LOW:>8}" == " Pri.LOW"
assert repr(Pri.LOW) == "<Pri.LOW: 1>"
assert Pri.LOW == 1 and Pri.LOW == 1.0 and Pri.LOW + 1 == 2 and Pri.LOW < 2 and -Pri.HIGH == -2
assert Pri.LOW * 3 == 3 and Pri.LOW + Pri.LOW == 2 and type(Pri.LOW + 1) is int
assert isinstance(Pri.LOW, int) and not isinstance(Pri.LOW, str)
assert Pri(1) is Pri.LOW and int(Pri.HIGH) == 2 and float(Pri.HIGH) == 2.0
assert [0, 1, 2][Pri.LOW] == 1 and Pri.LOW.bit_length() == 1
assert json.dumps(Pri.HIGH) == "2" and hash(Pri.LOW) == hash(1) and {Pri.LOW: "a"}[1] == "a"
assert sorted([Pri.HIGH, Pri.LOW]) == [Pri.LOW, Pri.HIGH] and max(Pri) is Pri.HIGH and sum(Pri) == 3
assert Pri.LOW != Color.RED
try:
    format(Pri.LOW, "03d")
    assert False
except ValueError:
    pass

# float mixin
assert repr(Ratio.HALF) == "<Ratio.HALF: 0.5>" and str(Ratio.HALF) == "Ratio.HALF"
assert Ratio.HALF + 1 == 1.5 and isinstance(Ratio.HALF, float) and json.dumps(Ratio.HALF) == "0.5"
assert repr(Ratio.ONE) == "<Ratio.ONE: 1.0>" and Ratio(1) is Ratio.ONE and int(Ratio.ONE) == 1

# Values are converted by the mixin type; auto() is Enum's int, converted.
class Conv(str, Enum):
    N = 1
    T = ("t",)


assert Conv.N.value == "1" and Conv.N == "1" and Conv.N != 1 and Conv.T.value == "t"


class Trunc(int, Enum):
    A = 1.7


assert Trunc.A.value == 1 and repr(Trunc.A) == "<Trunc.A: 1>"


class AutoS(str, Enum):
    ONE = auto()
    TWO = auto()


class AutoI(int, Enum):
    ONE = auto()
    TWO = auto()


assert AutoS.ONE.value == "1" and AutoS.TWO.value == "2" and AutoI.TWO == 2
try:
    class Bad(int, Enum):
        A = "x"
    assert False
except ValueError:
    pass

# Aliases and truth follow the value.
class Alias(str, Enum):
    A = "a"
    B = "a"


assert Alias.B is Alias.A and list(Alias) == [Alias.A]


class Falsy(int, Enum):
    ZERO = 0


class Empty(str, Enum):
    E = ""


class Plain(Enum):
    ZERO = 0


assert not Falsy.ZERO and not Empty.E and bool(Plain.ZERO)


class PI(enum.IntEnum):
    ZERO = 0


assert not PI.ZERO

match Color.RED:
    case "red":
        matched = True
    case _:
        matched = False
assert matched

# A mixin goes only before Enum (or int before Flag): (int, IntEnum) is an
# MRO error in Python.
rejected = 0
try:
    class X1(int, enum.IntEnum):
        A = 1
except TypeError:
    rejected += 1
try:
    class X2(str, enum.StrEnum):
        A = "a"
except TypeError:
    rejected += 1
try:
    class X3(float, enum.IntEnum):
        A = 1
except TypeError:
    rejected += 1

assert rejected == 3


# (int, Flag) is a Flag whose members are ints; str() stays Perm.R.
class Perm(int, enum.Flag):
    R = auto()
    W = auto()
    X = 4


assert str(Perm.R) == "Perm.R" and repr(Perm.R | Perm.W) == "<Perm.R|W: 3>" and Perm.R == 1
assert Perm.R | 2 is Perm(3) or repr(Perm.R | 2) == "<Perm.R|W: 3>"
assert Perm.R + 1 == 2 and isinstance(Perm.R, int) and json.dumps(Perm.W) == "2"
assert repr(~Perm.R) == "<Perm.W|X: 6>" and not Perm(0) and int(Perm.X) == 4

True
