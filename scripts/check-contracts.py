#!/usr/bin/env python3
"""Temporary design-time checker for contracts/v1 (replaced by a Go test in Ф2, ADR-0001 §15).

It checks that every schema is valid draft 2020-12, that no schema uses `pattern` or
`patternProperties` (NFR-17), that every $ref resolves, that every example under
contracts/examples/<schema>/ validates, that every invalid-*.json example is rejected, and that
metrics.alerts has exactly the warning and alert event kinds (NFR-18).
With -v it prints the first error of each invalid example, so the intended rule can be read off.

No regular expressions: the formats used by the contracts (date-time, uuid, hostname, uri)
are checked here by structure, with the standard library only.

Usage: python3 -I scripts/check-contracts.py [-v] [repo_root]
Needs the `jsonschema` (>= 4.18) and `referencing` packages.
"""
import datetime
import json
import pathlib
import string
import sys
import urllib.parse

from jsonschema import Draft202012Validator, FormatChecker
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

HEX = set(string.hexdigits.lower())
HOST_CHARS = set(string.ascii_lowercase + string.digits + "-")


def is_date_time(value):
    """RFC 3339 with an explicit offset: YYYY-MM-DDTHH:MM:SS[.frac](Z|+HH:MM|-HH:MM)."""
    if not isinstance(value, str):
        return True
    if len(value) < 20 or value[10] != "T" or value[4] != "-" or value[7] != "-" or value[13] != ":" or value[16] != ":":
        return False
    if not (value.endswith("Z") or value[-6] in "+-"):
        return False
    try:
        datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return False
    return True


def is_uuid(value):
    if not isinstance(value, str):
        return True
    if len(value) != 36 or any(value[i] != "-" for i in (8, 13, 18, 23)):
        return False
    return set(value.replace("-", "")) <= HEX


def is_hostname(value):
    if not isinstance(value, str):
        return True
    if not value or len(value) > 253:
        return False
    for label in value.split("."):
        if not label or len(label) > 63 or label[0] == "-" or label[-1] == "-" or not set(label) <= HOST_CHARS:
            return False
    return True


def is_uri(value):
    if not isinstance(value, str):
        return True
    parts = urllib.parse.urlsplit(value)
    return bool(parts.scheme) and parts.scheme[0] in string.ascii_letters and bool(parts.netloc or parts.path)


FORMATS = FormatChecker(formats=())
FORMATS.checks("date-time")(is_date_time)
FORMATS.checks("uuid")(is_uuid)
FORMATS.checks("hostname")(is_hostname)
FORMATS.checks("uri")(is_uri)
KNOWN_FORMATS = {"date-time", "uuid", "hostname", "uri"}

args = [a for a in sys.argv[1:] if a != "-v"]
verbose = "-v" in sys.argv[1:]
root = pathlib.Path(args[0] if args else ".").resolve()
schema_dir = root / "contracts" / "v1"
example_dir = root / "contracts" / "examples"
BASE = "https://hostres.invalid/contracts/v1/"

failures = []
schemas = {}


def walk(node, path):
    """Yield (path, key, value) for every key of every object in a schema."""
    if isinstance(node, dict):
        for key, value in node.items():
            yield path, key, value
            yield from walk(value, path + "/" + key)
    elif isinstance(node, list):
        for i, item in enumerate(node):
            yield from walk(item, f"{path}/{i}")


for path in sorted(schema_dir.glob("*.schema.json")):
    schema = json.loads(path.read_text())
    if schema.get("$id") != BASE + path.name:
        failures.append(f"{path.name}: $id must be {BASE + path.name}")
    try:
        Draft202012Validator.check_schema(schema)
    except Exception as exc:  # SchemaError
        failures.append(f"{path.name}: not a valid 2020-12 schema: {exc.message}")
    for where, key, value in walk(schema, "#"):
        if key in ("pattern", "patternProperties") and not where.endswith("/properties"):
            failures.append(f"{path.name}: forbidden keyword {key} at {where}")
        if key == "format" and isinstance(value, str) and value not in KNOWN_FORMATS:
            failures.append(f"{path.name}: format {value} at {where} has no checker")
    schemas[path.name] = schema

registry = Registry().with_resources(
    (s["$id"], Resource.from_contents(s, default_specification=DRAFT202012)) for s in schemas.values()
)

for name, schema in schemas.items():
    resolver = registry.resolver(base_uri=schema["$id"])
    for _, key, value in walk(schema, "#"):
        if key == "$ref":
            try:
                resolver.lookup(value)
            except Exception as exc:
                failures.append(f"{name}: unresolved $ref {value}: {exc}")

checked = 0
for sub in sorted(p for p in example_dir.iterdir() if p.is_dir()):
    name = sub.name + ".schema.json"
    if name not in schemas:
        failures.append(f"examples/{sub.name}: no schema {name}")
        continue
    validator = Draft202012Validator(schemas[name], registry=registry, format_checker=FORMATS)
    for ex in sorted(sub.glob("*.json")):
        errors = sorted(validator.iter_errors(json.loads(ex.read_text())), key=lambda e: e.json_path)
        expect_invalid = ex.name.startswith("invalid-")
        checked += 1
        if expect_invalid and not errors:
            failures.append(f"examples/{sub.name}/{ex.name}: expected invalid, but it validates")
        elif not expect_invalid and errors:
            failures.append(f"examples/{sub.name}/{ex.name}: {errors[0].json_path}: {errors[0].message}")
        elif expect_invalid and verbose:
            best = min(errors, key=lambda e: len(list(e.context)))
            print(f"  rejected {sub.name}/{ex.name}: {best.json_path}: {best.message[:110]}")

for n in sorted(schemas):
    if n != "common.schema.json" and not (example_dir / n[: -len(".schema.json")]).is_dir():
        failures.append(f"{n}: no examples directory")

# metrics.alerts must list exactly the event kinds whose fixed severity is warning or alert (G-12).
loud = set()
for rule in schemas["event.schema.json"]["allOf"]:
    severity = rule["then"].get("properties", {}).get("severity", {}).get("const")
    kind = rule["if"]["properties"]["kind"]
    if severity in ("warning", "alert"):
        loud |= set(kind.get("enum", [kind.get("const")]))
alert_keys = set(schemas["metrics.schema.json"]["properties"]["alerts"]["properties"])
if alert_keys != loud:
    failures.append(f"metrics.alerts keys differ from warning/alert kinds: missing {sorted(loud - alert_keys)}, extra {sorted(alert_keys - loud)}")
print(f"metrics.alerts = warning/alert event kinds ({len(loud)})")

print(f"schemas: {len(schemas)}, examples checked: {checked}")
for f in failures:
    print("FAIL", f)
sys.exit(1 if failures else 0)
