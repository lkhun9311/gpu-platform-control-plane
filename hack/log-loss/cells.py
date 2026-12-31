"""The registered cells of the lost log line study; docs/superpowers/specs/2026-12-28-log-loss-registration.md says why.

Usage: cells.py            prints one line per cell, for run.sh: NAME RATE FLOOD FAULT
"""

# Longer than the first minute, in which a new gateway may still be unknown to the log check: it answers every 15 s about
# lines that are a minute old, and a fault before its first answer would leave the gateway without a number.
BEFORE_S = 90
# Longer than the slowest alert needs to fire: about two minutes for GatewayLogSilent.
FAULT_S = 180
AFTER_S = 60
# Longer than an alert needs after the last line: half a minute until a line is missed, a minute of hold, and two scrapes.
DRAIN_S = 180
BASE, HIGH = 20, 100

# loses: what is predicted of the lines that the independent record proves.
#   none    not one is lost
#   some    at least one is lost, and it is named
#   little  at most what the collector had not sent yet, LITTLE_S seconds of lines, and any loss is named
# alert: the alert that must fire although nothing is lost, because the log path was broken for a while.
# Every cell lasts equally long, so the healthy one is not quiet only for being short.
CELLS = {
    "healthy": {"rate": BASE, "fault": None, "loses": "none", "alert": None},
    "rotate": {"rate": HIGH, "fault": None, "loses": "none", "alert": None, "rotations": 2},
    "flood": {"rate": BASE, "fault": None, "loses": "none", "alert": None, "flood": True},
    "store": {"rate": BASE, "fault": "store", "loses": "none", "alert": "GatewayLogNotChecked"},
    "collector": {"rate": BASE, "fault": "collector", "loses": "none", "alert": "GatewayLogSilent"},
    "collector-kill": {"rate": BASE, "fault": "collector-kill", "loses": "little", "alert": None},
    "rotate-stopped": {"rate": HIGH, "fault": "collector", "loses": "some", "alert": "GatewayLogSilent", "rotations": 2},
    # Last, because the node does not come back.
    "node": {"rate": BASE, "fault": "node", "loses": "little", "alert": "GatewayLogSilent"},
}
LITTLE_S = 5
# How old a line is before the catch-up expects it: a batch waits half a second and the reader polls five times a second.
FRESH_S = 5
# A request that ended this close before its gateway was killed may not have written its last line.
EDGE_S = 1.0
# A report covers this long before and after its request; around in internal/incident/investigate.go.
COVERS_S = 60
# The runner asks about a request this near to a loss, which leaves room for how long the two took.
NEAR_S = 50
TENANTS = ("team-a", "team-b")
# The tenant that floods, and with it the other one, whose lines the question is about.
FLOODER = "team-b"

if __name__ == "__main__":
    for name, c in CELLS.items():
        print(name, c["rate"], int(c.get("flood", False)), c["fault"] or "-")
