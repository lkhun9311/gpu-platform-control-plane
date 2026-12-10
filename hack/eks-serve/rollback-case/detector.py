"""The rollback trigger and the restored-service rule, shared by the release driver and the scorer.

The driver acts on these functions live and the scorer recomputes them from the records, so the two can only disagree
when the records do, and the scorer refuses that case.
"""

K_CONSECUTIVE = 5
SUSTAIN_WINDOW_S = 60.0


class Detector:
    """Fires when K completed responses in a row, in the order they finished, are incorrect.

    Only complete streams count.
    A refused, failed or interrupted request is neither correct nor incorrect, so it neither advances nor resets the
    run; otherwise arm K's readiness gap, which fails every request, would hide the bad revision's answers from it.
    """

    def __init__(self, k: int = K_CONSECUTIVE):
        if k < 1:
            raise ValueError("k must be at least 1")
        self.k = k
        self.run: list[int] = []
        self.fired_on: list[int] | None = None

    def feed(self, rec: dict) -> bool:
        """Takes one finished request; returns True on the record that makes the detector fire, and only then."""
        if self.fired_on is not None or rec.get("outcome") != "complete":
            return False
        if rec.get("correct"):
            self.run = []
            return False
        self.run.append(rec["id"])
        if len(self.run) >= self.k:
            self.fired_on = list(self.run)
            return True
        return False


def replay(records: list[dict], armed_at: float, k: int = K_CONSECUTIVE) -> tuple[float | None, list[int] | None]:
    """Feeds the records that finished at or after armed_at in finishing order; returns (end time, ids) of the firing.

    The finishing order is the client's seq when every record carries one, because that is the order the live detector
    was fed; two requests ending in the same millisecond can reach it in either order, and (end, id) may pick the other.
    Records from a client older than seq fall back to (end, id).
    """
    d = Detector(k)
    armed = [r for r in records if r["end"] >= armed_at]
    key = (lambda r: r["seq"]) if all("seq" in r for r in armed) else (lambda r: (r["end"], r["id"]))
    for rec in sorted(armed, key=key):
        if d.feed(rec):
            return rec["end"], d.fired_on
    return None, None


def sustained_from(records: list[dict], after: float, window_s: float = SUSTAIN_WINDOW_S,
                   observed_until: float | None = None) -> float | None:
    """The earliest send time t >= after such that every request sent in [t, t + window_s] was correct.

    t is always some request's send time, and the window must hold at least one request.
    A window counts only when it closed by observed_until (default: the last send time), so a window the traffic did not
    cover is never declared sustained.
    Returns None when no such t exists: the caller reports that as censored, never as a number.
    """
    rs = sorted((r for r in records if r["sent"] >= after), key=lambda r: r["sent"])
    if observed_until is None:
        observed_until = rs[-1]["sent"] if rs else after
    # bad[i] is the number of incorrect requests among rs[:i], so a window's incorrect count is one subtraction.
    bad = [0]
    for r in rs:
        bad.append(bad[-1] + (0 if r["correct"] else 1))
    j = 0
    for i, r in enumerate(rs):
        t = r["sent"]
        # Requests sent at the same instant open the same window, which is judged once from the first of them, so
        # the order tied records sort in cannot drop a bad one from it.
        if i and rs[i - 1]["sent"] == t:
            continue
        if t + window_s > observed_until:
            return None
        j = max(j, i)
        while j < len(rs) and rs[j]["sent"] <= t + window_s:
            j += 1
        if bad[j] - bad[i] == 0:
            return t
    return None
