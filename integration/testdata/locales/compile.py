"""Build a translation bundle with English fallback and checked placeholders."""
import json
import sys
from pathlib import Path
from string import Formatter


def fields(text):
    return {key for _, key, _, _ in Formatter().parse(text) if key is not None}


default, *translations = map(Path, sys.argv[1:])
base = json.loads(default.read_text())
bundle = {default.stem: base}
for path in translations:
    entries = json.loads(path.read_text())
    for key, text in entries.items():
        if key not in base or fields(text) != fields(base[key]):
            raise ValueError(f"{path}: invalid translation for {key}")
    bundle[path.stem] = base | entries
print(json.dumps(bundle, ensure_ascii=False, sort_keys=True, indent=2))
