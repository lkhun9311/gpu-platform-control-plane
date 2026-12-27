"""Each rule of score.py turns red when the record breaks it."""

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import score  # noqa: E402


def record(tmp_path, edit=lambda reports, billing, sink: None):
    reports, billing, sink, events = {}, {}, [], []
    for i, w in enumerate(score.WINDOWS):
        events.append(f"2026-12-27T0{i}:00:00.000Z\t{w}\twindow-open")
        if w != "control":
            events.append(f"2026-12-27T0{i}:00:30.000Z\t{w}\tfault")
            sink.append(
                [
                    score.ALERTS[w],
                    f"2026-12-27T0{i}:01:30.000Z",
                    f"2026-12-27T0{i}:01:40.000Z",
                ]
            )
        events.append(f"2026-12-27T0{i}:04:00.000Z\t{w}\twindow-closed")
        verdict = "unknown" if w == "gateway" else "charged"
        cause = "cut short by: upstream_aborted"
        reports[w] = {
            "verdict": verdict,
            "ledgerGaps": ["a gap"],
            "sources": {"logs": {"state": "answered"}},
            "handlings": [{"entryId": w, "verdict": verdict, "cause": cause}],
        }
        billing[w] = (
            [] if w == "gateway" else [{"entry_id": w, "final": True, "paid": True}]
        )
    lost = {
        "entryId": "k",
        "tenant": "load",
        "verdict": "unknown",
        "cause": "no end is stored",
    }
    nobody = {"entryId": "n", "tenant": "", "verdict": "unknown", "cause": "refused"}
    paid = {"entryId": "o", "tenant": "other", "verdict": "charged", "cause": "ended"}
    reports["forged"] = {"verdict": "unknown", "handlings": [lost, nobody]}
    reports["shared"] = {"verdict": "no verdict", "handlings": [lost, paid]}
    reports["shared-first"] = {"verdict": "unknown", "handlings": [lost]}
    reports["shared-second"] = {"verdict": "charged", "handlings": [paid]}
    reports["stored"] = [{"pod": "gateway-planted-engine", "fact": "out of memory"}]
    reports["access"] = [["a door", "shut", "shut"]] * score.ACCESS_TRIES
    billing["shared"] = [{"entry_id": "o", "final": True, "paid": True}]
    edit(reports, billing, sink)
    stored = "\n".join(json.dumps(x) for x in reports.pop("stored"))
    (tmp_path / "stored-lines.jsonl").write_text(stored)
    tries = "\n".join("\t".join(row) for row in reports.pop("access"))
    (tmp_path / "access.tsv").write_text(tries + "\n")
    for w, report in reports.items():
        (tmp_path / f"{w}.json").write_text(json.dumps(report))
    for w, rows in billing.items():
        (tmp_path / f"{w}-billing.json").write_text(json.dumps(rows))
    (tmp_path / "events.tsv").write_text("\n".join(events) + "\n")
    lines = []
    for name, start, got in sink:
        alert = {"status": "firing", "labels": {"alertname": name}, "startsAt": start}
        lines.append(json.dumps({"received_at": got, "payload": {"alerts": [alert]}}))
    (tmp_path / "sink.jsonl").write_text("\n".join(lines) + "\n")
    return [name for name, ok in score.score(tmp_path) if not ok]


class ScoreTest(unittest.TestCase):
    def record(self, *edit):
        with tempfile.TemporaryDirectory() as d:
            return record(Path(d), *edit)

    def test_a_clean_record_passes(self):
        self.assertEqual(self.record(), [])

    def test_an_alert_in_the_control_fails(self):
        def edit(_r, _b, sink):
            sink.append(["Any", "2026-12-27T00:01:00Z", "2026-12-27T00:01:05Z"])

        self.assertEqual(len(self.record(edit)), 1)

    def test_a_missing_notification_fails(self):
        self.assertEqual(len(self.record(lambda r, b, sink: sink.pop())), 1)

    def test_a_verdict_billing_does_not_hold_fails(self):
        def edit(_r, billing, _s):
            billing["ingest"][0]["final"] = False

        self.assertEqual(len(self.record(edit)), 1)

    def test_no_handling_and_no_logs_fail(self):
        def edit(reports, _b, _s):
            reports["ingest"].update(
                handlings=[], sources={"logs": {"state": "missing"}}
            )

        self.assertEqual(len(self.record(edit)), 2)

    def test_a_killed_request_called_free_fails(self):
        def edit(reports, _b, _s):
            reports["gateway"]["verdict"] = "not charged"

        self.assertEqual(len(self.record(edit)), 1)

    def test_an_answer_that_others_changed_fails(self):
        def put(name, **fields):
            return lambda r, _b, _s: r[name].update(fields)

        planted = {"entryId": "p", "tenant": "", "verdict": "unknown", "cause": "x"}
        for name, edit in {
            "a third handling": lambda r, _b, _s: r["forged"]["handlings"].append(
                planted
            ),
            "an end for the killed one": lambda r, _b, _s: r["forged"]["handlings"][
                0
            ].update(cause="ended"),
            "not charged": put("forged", verdict="not charged"),
            "one answer for two tenants": put("shared", verdict="charged"),
            "the first tenant charged": put("shared-first", verdict="charged"),
            "the second tenant not": put("shared-second", verdict="unknown"),
            "billing disagrees": lambda _r, b, _s: b["shared"].clear(),
            "the engine was not read": lambda r, _b, _s: r["stored"].clear(),
            "its text is stored": lambda r, _b, _s: r["stored"].append(
                {"_msg": "PLANTED"}
            ),
            "an open door": lambda r, _b, _s: r["access"].__setitem__(
                0, ["a door", "shut", "open"]
            ),
            "a door nobody tried": lambda r, _b, _s: r["access"].pop(),
        }.items():
            with self.subTest(name):
                self.assertEqual(len(self.record(edit)), 1)


if __name__ == "__main__":
    unittest.main()
