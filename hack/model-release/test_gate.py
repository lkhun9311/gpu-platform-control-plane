"""The gate's table: each verdict, each refusal, and the boundaries the thresholds draw."""

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import gate  # noqa: E402

STABLE, CANARY = "serving/stub-chat", "serving/stub-chat-canary"
TENANT, MODEL = "tenant-a", "stub-chat"
T0 = 1_000_000.0
WINDOW = {"start": T0, "end": T0 + 60}
NOW = T0 + 70


def row(i, backend, status=200, ttft=10.0, done=True, cut="", diag=True, client_status=None, header=None):
    r = {"id": f"r-{i:05d}", "seq": i, "sent": T0 + 1 + i * 0.01, "ended": T0 + 2 + i * 0.01,
         "status": status if client_status is None else client_status, "backendHeader": backend if header is None else header,
         "done": done, "clientTtftMs": ttft, "error": None}
    r["diag"] = {"status": status, "backend": backend, "firstContentMs": ttft if status == 200 else None,
                 "cutShort": cut} if diag else None
    return r


def arms(n=100, stable_ttft=10.0, canary_ttft=10.0, canary_status=None):
    """n rows per arm, alternating as RoundRobin would; canary_status maps a canary index to a status."""
    out = []
    for i in range(n):
        out.append(row(2 * i, STABLE, ttft=stable_ttft))
        st = (canary_status or {}).get(i, 200)
        out.append(row(2 * i + 1, CANARY, status=st, ttft=canary_ttft))
    return out


def scrape(at, requests, fallbacks=None, extra=""):
    lines = ["# HELP gpuaas_gateway_requests_total Requests.", "# TYPE gpuaas_gateway_requests_total counter"]
    if requests is not None:
        lines.append(f'gpuaas_gateway_requests_total{{code="200",model="{MODEL}",tenant="{TENANT}"}} {requests}')
        # Another tenant's series must not be summed into this one.
        lines.append(f'gpuaas_gateway_requests_total{{code="200",model="{MODEL}",tenant="tenant-b"}} 9999')
    if fallbacks is not None:
        lines.append(f'gpuaas_gateway_backend_fallbacks_total{{model="{MODEL}",tenant="{TENANT}"}} {fallbacks}')
    lines.append("process_open_fds 12")
    return {"at": at, "text": "\n".join(lines) + "\n" + extra}


def decide(rows, before=None, after=None, window=None, now=NOW, thresholds=None, base=50):
    before = scrape(T0 - 1, base) if before is None else before
    after = scrape(WINDOW["end"] + 1, base + len(rows)) if after is None else after
    return gate.decide(rows, WINDOW if window is None else window, before, after, STABLE, CANARY, TENANT, MODEL,
                       now, thresholds)


def codes(rec):
    return [r["code"] for r in rec["reasons"]]


class Verdicts(unittest.TestCase):
    def test_good_candidate_is_promoted(self):
        rec = decide(arms())
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])
        self.assertEqual(rec["arms"]["canary"]["rows"], 100)
        self.assertEqual(rec["arms"]["stable"]["ttftP99Ms"], 10.0)
        self.assertEqual(rec["metrics"]["delta"]["requestsTotal"], 200)

    def test_ttft_regressed_candidate_is_rolled_back(self):
        rec = decide(arms(canary_ttft=2500.0))
        self.assertEqual(rec["verdict"], "rollback")
        self.assertEqual(codes(rec), ["canary-ttft-regression"])

    def test_erroring_candidate_is_rolled_back(self):
        rec = decide(arms(canary_status={i: 500 for i in range(0, 100, 10)}))
        self.assertEqual(rec["verdict"], "rollback")
        self.assertEqual(codes(rec), ["canary-error-rate"])
        self.assertEqual(rec["arms"]["canary"]["errors"], 10)
        self.assertEqual(rec["arms"]["canary"]["errorCodes"], {"status": 10})

    def test_a_canary_stream_cut_short_is_an_error(self):
        rows = arms()
        for r in rows[1:40:2]:
            r["diag"]["cutShort"] = "upstream-eof"
        self.assertEqual(codes(decide(rows)), ["canary-error-rate"])

    def test_a_stream_without_done_is_an_error(self):
        rows = arms()
        for r in rows[1:40:2]:
            r["done"] = False
        self.assertEqual(codes(decide(rows)), ["canary-error-rate"])

    def test_error_rate_at_the_bound_promotes_and_one_more_rolls_back(self):
        # One error in 100 is exactly maxErrorRate 0.01, which the rule allows because it rolls back only above it.
        self.assertEqual(decide(arms(canary_status={5: 500}))["verdict"], "promote")
        self.assertEqual(decide(arms(canary_status={5: 500, 6: 500}))["verdict"], "rollback")

    def test_ttft_bound_is_ratio_plus_slack(self):
        # Stable p99 100 ms gives a bound of 100 * 1.25 + 50 = 175 ms.
        self.assertEqual(decide(arms(stable_ttft=100.0, canary_ttft=175.0))["verdict"], "promote")
        self.assertEqual(decide(arms(stable_ttft=100.0, canary_ttft=175.5))["verdict"], "rollback")

    def test_absolute_slo_rolls_back_even_when_stable_is_as_slow(self):
        rec = decide(arms(stable_ttft=1100.0, canary_ttft=1100.0))
        self.assertEqual(codes(rec), ["canary-ttft-regression"])
        # A shared card can slow both arms past the SLO, so the record must say the canary was not slower.
        self.assertEqual((rec["reasons"][0]["relative"], rec["reasons"][0]["absolute"]), (False, True))

    def test_a_relative_regression_under_the_slo_is_recorded_as_relative_only(self):
        rec = decide(arms(stable_ttft=100.0, canary_ttft=400.0))
        self.assertEqual(codes(rec), ["canary-ttft-regression"])
        self.assertEqual((rec["reasons"][0]["relative"], rec["reasons"][0]["absolute"]), (True, False))

    def test_p99_is_nearest_rank(self):
        self.assertEqual(gate.nearest_rank(list(range(1, 101)), 0.99), 99)
        self.assertEqual(gate.nearest_rank([5.0], 0.99), 5.0)
        self.assertIsNone(gate.nearest_rank([], 0.99))
        # Two slow canary requests in 100 put p99 on the slow value; one does not.
        rows = arms()
        rows[1]["diag"]["firstContentMs"] = 3000.0
        self.assertEqual(decide(rows)["verdict"], "promote")
        rows[3]["diag"]["firstContentMs"] = 3000.0
        self.assertEqual(decide(rows)["verdict"], "rollback")


class Refusals(unittest.TestCase):
    def assertRefused(self, rec, code):
        self.assertEqual(rec["verdict"], "refused", rec["reasons"])
        self.assertIn(code, codes(rec))

    def test_missing_before_scrape_refuses(self):
        rows = arms()
        rec = gate.decide(rows, WINDOW, None, scrape(WINDOW["end"] + 1, 250), STABLE, CANARY, TENANT, MODEL, NOW)
        self.assertRefused(rec, "metrics-missing")

    def test_missing_after_scrape_refuses(self):
        rows = arms()
        rec = gate.decide(rows, WINDOW, scrape(T0 - 1, 50), None, STABLE, CANARY, TENANT, MODEL, NOW)
        self.assertRefused(rec, "metrics-missing")

    def test_empty_or_foreign_scrape_refuses(self):
        rows = arms()
        self.assertRefused(decide(rows, after={"at": WINDOW["end"] + 1, "text": ""}), "metrics-missing")
        self.assertRefused(decide(rows, after={"at": WINDOW["end"] + 1, "text": "up 1\n"}), "metrics-missing")
        self.assertRefused(decide(rows, after={"at": WINDOW["end"] + 1, "text": "gpuaas_gateway_x{ 1\n"}),
                           "metrics-missing")

    def test_after_scrape_without_this_models_requests_refuses(self):
        rec = decide(arms(), after=scrape(WINDOW["end"] + 1, None, extra="gpuaas_gateway_other 1\n"))
        self.assertRefused(rec, "metrics-missing")

    def test_stale_window_refuses(self):
        self.assertRefused(decide(arms(), now=WINDOW["end"] + 301), "stale")

    def test_stale_after_scrape_refuses(self):
        rows = arms()
        self.assertRefused(decide(rows, after=scrape(WINDOW["end"] + 301, 50 + len(rows)), now=WINDOW["end"] + 302),
                           "metrics-not-bracketing")

    def test_scrapes_that_do_not_bracket_the_window_refuse(self):
        rows = arms()
        self.assertRefused(decide(rows, before=scrape(T0 + 5, 50)), "metrics-not-bracketing")
        self.assertRefused(decide(rows, after=scrape(WINDOW["end"] - 5, 50 + len(rows))), "metrics-not-bracketing")

    def test_window_ending_after_the_decision_refuses(self):
        self.assertRefused(decide(arms(), now=WINDOW["end"] - 1), "window-invalid")

    def test_row_outside_the_window_refuses(self):
        rows = arms()
        rows[7]["ended"] = WINDOW["end"] + 0.5
        self.assertRefused(decide(rows), "row-outside-window")

    def test_counter_reset_refuses(self):
        rows = arms()
        self.assertRefused(decide(rows, before=scrape(T0 - 1, 5000)), "counter-reset")

    def test_other_traffic_in_the_window_refuses(self):
        rows = arms()
        self.assertRefused(decide(rows, after=scrape(WINDOW["end"] + 1, 50 + len(rows) + 3)), "request-count-mismatch")

    def test_a_fallback_refuses(self):
        rows = arms()
        rec = decide(rows, after=scrape(WINDOW["end"] + 1, 50 + len(rows), fallbacks=1))
        self.assertRefused(rec, "fallback-in-window")

    def test_an_absent_fallback_series_is_zero(self):
        rows = arms()
        rec = decide(rows, before=scrape(T0 - 1, 50, fallbacks=None), after=scrape(WINDOW["end"] + 1, 250, fallbacks=0))
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])

    def test_missing_diagnostics_refuses(self):
        rows = arms()
        rows[4]["diag"] = None
        self.assertRefused(decide(rows), "diagnostics-missing")

    def test_client_and_gateway_status_disagree_refuses(self):
        rows = arms()
        rows[2]["status"] = 502
        self.assertRefused(decide(rows), "status-disagrees")

    def test_unknown_backend_refuses(self):
        rows = arms()
        rows[0]["diag"]["backend"] = rows[0]["backendHeader"] = "serving/somebody-else"
        self.assertRefused(decide(rows), "unattributed")

    def test_header_and_entry_naming_different_backends_refuses(self):
        rows = arms()
        rows[0]["backendHeader"] = CANARY
        self.assertRefused(decide(rows), "unattributed")

    def test_insufficient_samples_refuses(self):
        self.assertRefused(decide(arms(n=99)), "insufficient-samples")

    def test_stable_errors_refuse_rather_than_judge_the_canary(self):
        rows = arms()
        rows[0] = row(0, STABLE, status=503)
        rec = decide(rows)
        self.assertRefused(rec, "stable-errors")
        self.assertNotIn("canary-error-rate", codes(rec))

    def test_a_refused_record_still_reports_both_arms(self):
        rec = decide(arms(canary_ttft=2500.0), now=WINDOW["end"] + 400)
        self.assertEqual(rec["verdict"], "refused")
        self.assertEqual(rec["arms"]["canary"]["ttftP99Ms"], 2500.0)

    def test_identical_backend_names_refuse(self):
        rows = arms()
        rec = gate.decide(rows, WINDOW, scrape(T0 - 1, 50), scrape(WINDOW["end"] + 1, 250), STABLE, STABLE, TENANT,
                          MODEL, NOW)
        self.assertRefused(rec, "unattributed")


class Thresholds(unittest.TestCase):
    def test_unknown_or_bad_threshold_is_an_error(self):
        with self.assertRaises(ValueError):
            gate.thresholds_of({"maxErrorRat": 0.1})
        with self.assertRaises(ValueError):
            gate.thresholds_of({"minSamplesPerArm": 0})
        with self.assertRaises(ValueError):
            gate.thresholds_of({"ttftRatio": float("nan")})

    def test_the_record_carries_the_thresholds_it_used(self):
        rec = decide(arms(n=10), thresholds={"minSamplesPerArm": 10})
        self.assertEqual(rec["verdict"], "promote", rec["reasons"])
        self.assertEqual(rec["thresholds"]["minSamplesPerArm"], 10)
        self.assertEqual(rec["thresholds"]["ttftSloMs"], gate.DEFAULTS["ttftSloMs"])


if __name__ == "__main__":
    unittest.main()
