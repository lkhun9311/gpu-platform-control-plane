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
    edit(reports, billing, sink)
    for w in score.WINDOWS:
        (tmp_path / f"{w}.json").write_text(json.dumps(reports[w]))
        (tmp_path / f"{w}-billing.json").write_text(json.dumps(billing[w]))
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


if __name__ == "__main__":
    unittest.main()
