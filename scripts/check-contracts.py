#!/usr/bin/env python3
"""Check contracts/v1: every schema is valid draft 2020-12, every $ref resolves,
every example under contracts/examples/<schema>/ validates, and every
invalid-*.json example is rejected.

Usage: python3 -I scripts/check-contracts.py [repo_root]
Needs the `jsonschema` (>= 4.18) and `referencing` packages.
"""
import json
import pathlib
import re
import sys

from jsonschema import Draft202012Validator, FormatChecker

# jsonschema checks "date-time" only when rfc3339-validator is installed; use a strict
# RFC 3339 regex so the check never silently passes.
RFC3339 = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]\d{2}:\d{2})$")
FORMATS = FormatChecker()
FORMATS.checks("date-time")(lambda value: not isinstance(value, str) or bool(RFC3339.match(value)))
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

root = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else ".").resolve()
schema_dir = root / "contracts" / "v1"
example_dir = root / "contracts" / "examples"
BASE = "https://hostres.invalid/contracts/v1/"

failures = []
schemas = {}
for path in sorted(schema_dir.glob("*.schema.json")):
    schema = json.loads(path.read_text())
    if schema.get("$id") != BASE + path.name:
        failures.append(f"{path.name}: $id must be {BASE + path.name}")
    try:
        Draft202012Validator.check_schema(schema)
    except Exception as exc:  # SchemaError
        failures.append(f"{path.name}: not a valid 2020-12 schema: {exc.message}")
    schemas[path.name] = schema

registry = Registry().with_resources(
    (s["$id"], Resource.from_contents(s, default_specification=DRAFT202012)) for s in schemas.values()
)


def refs(node):
    if isinstance(node, dict):
        for key, value in node.items():
            if key == "$ref":
                yield value
            else:
                yield from refs(value)
    elif isinstance(node, list):
        for item in node:
            yield from refs(item)


for name, schema in schemas.items():
    resolver = registry.resolver(base_uri=schema["$id"])
    for ref in refs(schema):
        try:
            resolver.lookup(ref)
        except Exception as exc:
            failures.append(f"{name}: unresolved $ref {ref}: {exc}")

checked = 0
for sub in sorted(p for p in example_dir.iterdir() if p.is_dir()):
    name = sub.name + ".schema.json"
    if name not in schemas:
        failures.append(f"examples/{sub.name}: no schema {name}")
        continue
    validator = Draft202012Validator(schemas[name], registry=registry, format_checker=FORMATS)
    for ex in sorted(sub.glob("*.json")):
        errors = list(validator.iter_errors(json.loads(ex.read_text())))
        expect_invalid = ex.name.startswith("invalid-")
        checked += 1
        if expect_invalid and not errors:
            failures.append(f"examples/{sub.name}/{ex.name}: expected invalid, but it validates")
        elif not expect_invalid and errors:
            failures.append(f"examples/{sub.name}/{ex.name}: {errors[0].json_path}: {errors[0].message}")

missing = sorted(n for n in schemas if n != "common.schema.json" and not (example_dir / n.removesuffix(".schema.json")).is_dir())
for n in missing:
    failures.append(f"{n}: no examples directory")

print(f"schemas: {len(schemas)}, examples checked: {checked}")
for f in failures:
    print("FAIL", f)
sys.exit(1 if failures else 0)
