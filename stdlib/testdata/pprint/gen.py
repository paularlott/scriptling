# Regenerate golden.json from CPython: python3 -I gen.py (run in this dir).
import json, os, pprint, re

here = os.path.dirname(os.path.abspath(__file__))
ns = {}
with open(os.path.join(here, "cases.py")) as f:
    exec(f.read(), ns)
golden = []
for name, code in ns["CASES"]:
    g = {"pprint": pprint, "re": re}
    exec(code, g)
    golden.append({"name": name, "code": code, "want": g["out"]})
with open(os.path.join(here, "golden.json"), "w") as f:
    json.dump(golden, f, indent=1, ensure_ascii=False)
    f.write("\n")
