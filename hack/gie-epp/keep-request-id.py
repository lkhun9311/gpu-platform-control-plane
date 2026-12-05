#!/usr/bin/env python3
"""Helm post-renderer for arm B: makes the standalone Envoy keep the X-Request-Id the Go gateway sends.

    helm upgrade --install ... --post-renderer hack/gie-epp/keep-request-id.py

The chart's Envoy sets use_remote_address and treats the Go gateway as an external client, so it replaced every
request's X-Request-Id with its own UUID (seen in the first kind run, 2026-12-05).
The experiment joins each replay row to the engine that served it by that ID, so without this the routing criterion
could not be decided.
preserve_external_request_id changes only which ID the request carries, not where it goes.
The rendered manifests arrive on stdin and leave on stdout; anything else is an error, so a chart change that moves
the line fails the install instead of silently dropping the setting.
"""

import sys

ANCHOR = "use_remote_address: true"


def main():
    text = sys.stdin.read()
    lines = text.split("\n")
    hits = [i for i, line in enumerate(lines) if line.strip() == ANCHOR]
    if len(hits) != 1:
        print(f"keep-request-id: expected one '{ANCHOR}' line, found {len(hits)}", file=sys.stderr)
        return 1
    i = hits[0]
    indent = lines[i][: len(lines[i]) - len(lines[i].lstrip())]
    lines.insert(i + 1, indent + "preserve_external_request_id: true")
    sys.stdout.write("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main())
