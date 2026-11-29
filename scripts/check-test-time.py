"""Pass through Go test output and warn on package summaries over 60 seconds."""

import sys

for line in sys.stdin:
    sys.stdout.write(line)
    fields = line.split()
    if len(fields) != 3 or fields[0] not in ("ok", "FAIL"):
        continue
    elapsed = fields[2].removesuffix("s")
    if elapsed == fields[2]:
        continue
    try:
        seconds = float(elapsed)
    except ValueError:
        continue
    if seconds > 60:
        sys.stdout.flush()
        print(f"WARNING: {fields[1]} took {seconds:g}s (target at most 60s)", file=sys.stderr)
