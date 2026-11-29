#!/usr/bin/env python3
"""Check contracts/v1 schemas, examples and event kinds (NFR-3, NFR-17 and NFR-18).

It checks that every schema is valid draft 2020-12, that no schema uses `pattern` or
`patternProperties` (NFR-17), that every $ref resolves, that every example under
contracts/examples/<schema>/ validates, that every invalid-*.json example is rejected, and that
metrics.alerts has exactly the warning and alert event kinds (NFR-18).
With -v it prints the first error of each invalid example, so the intended rule can be read off.

No regular expressions: the formats used by the contracts (actor-name, date-time, uuid, uuidv7, hostname, uri)
are checked here by structure, with the standard library only.

Usage: python3 -I scripts/check-contracts.py [-v] [repo_root]
Needs the `jsonschema` (>= 4.18) and `referencing` packages.
"""
import datetime
import ipaddress
import json
import pathlib
import string
import sys

from jsonschema import Draft202012Validator, FormatChecker
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

HEX = set(string.hexdigits.lower())
HEX_ANY = set(string.hexdigits)
HOST_CHARS = set(string.ascii_lowercase + string.digits + "-")
URI_ALLOWED = set(
    string.ascii_letters
    + string.digits
    + "-._~:/?#[]@!$&'()*+,;=%"
)
SCHEME_CHARS = set(string.ascii_letters + string.digits + "+-.")
IPVFUTURE_CHARS = set(string.ascii_letters + string.digits + "-._~!$&'()*+,;=:")
INT64_MIN = -(1 << 63)
INT64_MAX = (1 << 63) - 1


def is_date_time(value):
    """RFC 3339 with an explicit offset: YYYY-MM-DDTHH:MM:SS[.frac](Z|+HH:MM|-HH:MM)."""
    if not isinstance(value, str):
        return True
    if len(value) < 20 or value[10] != "T" or value[4] != "-" or value[7] != "-" or value[13] != ":" or value[16] != ":":
        return False
    for idx in (0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18):
        if not ("0" <= value[idx] <= "9"):
            return False
    if value.endswith("Z"):
        frac_end = len(value) - 1
    elif len(value) >= 25 and value[-6] in "+-" and value[-3] == ":":
        off_h = value[-5:-3]
        off_m = value[-2:]
        if not (off_h.isdigit() and off_m.isdigit()):
            return False
        if int(off_h) > 23 or int(off_m) > 59:
            return False
        frac_end = len(value) - 6
    else:
        return False
    if frac_end > 19:
        if value[19] != "." or frac_end == 20:
            return False
        if not all("0" <= ch <= "9" for ch in value[20:frac_end]):
            return False
    try:
        datetime.datetime.fromisoformat(value[:19] + "+00:00")
    except ValueError:
        return False
    return True


def is_uuid(value):
    if not isinstance(value, str):
        return True
    if len(value) != 36 or any(value[i] != "-" for i in (8, 13, 18, 23)):
        return False
    return set(value.replace("-", "")) <= HEX


def is_uuidv7(value):
    if not isinstance(value, str):
        return True
    return is_uuid(value) and value[14] == "7" and value[19] in ("8", "9", "a", "b")


def is_hostname(value):
    if not isinstance(value, str):
        return True
    if not value or len(value) > 253:
        return False
    for label in value.split("."):
        if not label or len(label) > 63 or label[0] == "-" or label[-1] == "-" or not set(label) <= HOST_CHARS:
            return False
    return True


def is_ip_literal(inner):
    if not inner or "[" in inner or "]" in inner:
        return False
    if inner[0] in ("v", "V"):
        dot = inner.find(".")
        if dot < 2 or dot == len(inner) - 1:
            return False
        return set(inner[1:dot]) <= HEX_ANY and set(inner[dot + 1 :]) <= IPVFUTURE_CHARS
    if "%" in inner:
        return False
    try:
        ipaddress.IPv6Address(inner)
    except ValueError:
        return False
    return True


def is_uri(value):
    if not isinstance(value, str):
        return True
    if not value or not set(value) <= URI_ALLOWED:
        return False
    i = 0
    while i < len(value):
        if value[i] == "%":
            if i + 2 >= len(value) or value[i + 1] not in HEX_ANY or value[i + 2] not in HEX_ANY:
                return False
            i += 3
        else:
            i += 1
    colon = value.find(":")
    if colon <= 0 or value[0] not in string.ascii_letters:
        return False
    if not set(value[1:colon]) <= SCHEME_CHARS:
        return False
    rest = value[colon + 1 :]
    if "#" in rest:
        rest, frag = rest.split("#", 1)
        if "#" in frag or "[" in frag or "]" in frag:
            return False
    if "?" in rest:
        hier, query = rest.split("?", 1)
        if "[" in query or "]" in query:
            return False
    else:
        hier = rest
    if hier.startswith("//"):
        after = hier[2:]
        slash = after.find("/")
        if slash >= 0:
            authority, path = after[:slash], after[slash:]
        else:
            authority, path = after, ""
        if not authority and not path:
            return False
        if "[" in path or "]" in path:
            return False
        if "@" in authority:
            userinfo, hostport = authority.split("@", 1)
            if "[" in userinfo or "]" in userinfo:
                return False
        else:
            hostport = authority
        if "@" in hostport:
            return False
        if hostport.startswith("["):
            close = hostport.find("]")
            if close <= 1 or not is_ip_literal(hostport[1:close]):
                return False
            after_close = hostport[close + 1 :]
            if after_close:
                if after_close[0] != ":" or not all("0" <= ch <= "9" for ch in after_close[1:]):
                    return False
        else:
            if "[" in hostport or "]" in hostport:
                return False
            if ":" in hostport:
                _, port = hostport.split(":", 1)
                if not all("0" <= ch <= "9" for ch in port):
                    return False
        return True
    return bool(hier) and "[" not in hier and "]" not in hier


def is_actor_name(value):
    """A tenant-like name: at most 255 UTF-8 bytes and no dot, slash, backslash or NUL."""
    if not isinstance(value, str):
        return True
    return len(value.encode("utf-8", "surrogatepass")) <= 255 and not set(value) & set("./\\\0")


FORMATS = FormatChecker(formats=())
FORMATS.checks("actor-name")(is_actor_name)
FORMATS.checks("date-time")(is_date_time)
FORMATS.checks("uuid")(is_uuid)
FORMATS.checks("uuidv7")(is_uuidv7)
FORMATS.checks("hostname")(is_hostname)
FORMATS.checks("uri")(is_uri)
KNOWN_FORMATS = {"actor-name", "date-time", "uuid", "uuidv7", "hostname", "uri"}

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


def walk_nodes(node, path):
    """Yield (path, obj) for every dict in a schema."""
    if isinstance(node, dict):
        yield path, node
        for key, value in node.items():
            yield from walk_nodes(value, path + "/" + key)
    elif isinstance(node, list):
        for i, item in enumerate(node):
            yield from walk_nodes(item, f"{path}/{i}")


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
    for where, node in walk_nodes(schema, "#"):
        if where.endswith("/properties"):
            continue
        t = node.get("type")
        is_int = t == "integer" or (isinstance(t, list) and "integer" in t)
        if is_int:
            mx = node.get("maximum")
            if mx is None or isinstance(mx, bool) or not isinstance(mx, int) or mx > INT64_MAX:
                failures.append(f"{path.name}: integer at {where} missing valid maximum <= {INT64_MAX}")
            mn = node.get("minimum")
            if mn is not None and (isinstance(mn, bool) or not isinstance(mn, int) or mn < INT64_MIN):
                failures.append(f"{path.name}: integer at {where} minimum {mn} < {INT64_MIN}")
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

# Check shared URI fixtures so Python and Go agree on every URI edge case (R2-8).
uri_fixtures_path = root / "contracts" / "uri-fixtures.json"
if uri_fixtures_path.is_file():
    uri_fixtures = json.loads(uri_fixtures_path.read_text())
    for u in uri_fixtures.get("valid", []):
        if not is_uri(u):
            failures.append(f"uri-fixtures.json: rejected valid URI {u!r}")
    for u in uri_fixtures.get("invalid", []):
        if is_uri(u):
            failures.append(f"uri-fixtures.json: accepted invalid URI {u!r}")

print(f"schemas: {len(schemas)}, examples checked: {checked}")
for f in failures:
    print("FAIL", f)
sys.exit(1 if failures else 0)
