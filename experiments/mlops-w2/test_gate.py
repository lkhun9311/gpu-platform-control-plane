"""Tests for gate.py: each refusal fixture breaks only the rule it targets, and positive fixtures keep the gate honest.

Standard library only. Intervals use 1,000 resamples here for speed; the registered 10,000 is the gate's default.
"""

import copy
import hashlib
import json
import math
import sys
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import evaluate as ev  # noqa: E402
import gate  # noqa: E402
import prompt  # noqa: E402

NAMES = [f"l{i}" for i in range(77)]
GOLD = {f"test-{i:04d}": NAMES[i // 40] for i in range(77 * 40)}
REG = gate.Registered(test_manifest_sha256="t" * 64, label_map_sha256=gate.label_map_digest(NAMES), gold=GOLD, names=NAMES)
MODEL = {"kind": "generative", "base_revision": "b1", "adapter_sha256": "a1", "tokenizer_revision": "k1",
         "inference_manifest_sha256": "i1", "label_map_sha256": REG.label_map_sha256}
R = 1000


def seal(art: gate.Artifact) -> gate.Artifact:
    """Recompute the predictions digest after a test edits rows, so only the rule under test is broken."""
    art.manifest["predictions_sha256"] = gate.predictions_digest(art.rows)
    return art


def artifact(wrong_every: int, *, malformed: int = 0, swap: tuple[str, str] | None = None, model=None,
             gold: dict[str, str] | None = None, reg: gate.Registered = REG) -> gate.Artifact:
    """A generative model's artifact whose raw text is what such a model writes: every wrong_every-th row answered
    with the next label, the first `malformed` rows as prose the parser refuses, and optionally two labels swapped."""
    gold = gold or GOLD
    names = reg.names
    rows = []
    # Malformed rows are spread one per label (each label's first row, label by label), so they never collapse a label.
    spread = set(sorted(range(len(gold)), key=lambda i: (i % 40, i))[:malformed])
    for i, (rid, g) in enumerate(sorted(gold.items())):
        label, outcome = g, "ok"
        if wrong_every and i % wrong_every == 0:
            label = names[(names.index(g) + 1) % len(names)]
        if swap and g in swap:
            label = swap[1] if g == swap[0] else swap[0]
        # The model's own text, with the stray whitespace a chat model leaves around its answer.
        raw = " " + prompt.answer(label) + "\n"
        if i in spread:
            raw, label, outcome = f"The intent is {g}.", None, ev.FORMAT_ERROR
        rows.append({"id": rid, "gold": g, "raw": raw, "finish": "stop", "outcome": outcome, "label": label})
    manifest = {"model": dict(model or MODEL), "test_manifest_sha256": reg.test_manifest_sha256,
                "label_map_sha256": reg.label_map_sha256, "test_evaluation_index": 1, "plan_test_budget": 3}
    return seal(gate.Artifact(manifest, rows))


def tfidf_artifact(wrong_every: int) -> gate.Artifact:
    """A classifier's artifact in the shape tfidf.py writes: no generated text, the raw field is the label it chose."""
    rows = []
    for i, (rid, g) in enumerate(sorted(GOLD.items())):
        label = NAMES[(NAMES.index(g) + 1) % 77] if wrong_every and i % wrong_every == 0 else g
        rows.append({"id": rid, "gold": g, "raw": label, "finish": "stop", "outcome": "ok", "label": label})
    params = {"c": 100.0, "fit_on": "train"}
    manifest = {"model": {"kind": "tfidf", "params_sha256": hashlib.sha256(json.dumps(params, sort_keys=True).encode()).hexdigest(),
                          "label_map_sha256": REG.label_map_sha256},
                "params": params, "test_manifest_sha256": REG.test_manifest_sha256, "label_map_sha256": REG.label_map_sha256}
    return seal(gate.Artifact(manifest, rows))


# Each control is scored once on test and registered by its manifest, so the fixture registration names these two.
REG.controls_manifest_sha256.update(tfidf=gate.manifest_digest(tfidf_artifact(10).manifest),
                                    pretrained=gate.manifest_digest(artifact(3).manifest))


def empty_text_artifact() -> gate.Artifact:
    """The positive fixture before #708: 3,080 rows that say ok with a label and carry no generated text at all."""
    art = artifact(50)
    for row in art.rows:
        row["raw"] = ""
    return seal(art)


def controls():
    return {"tfidf": tfidf_artifact(10), "pretrained": artifact(3)}  # 90% and about 67%


def decide(cand, **kw):
    kw.setdefault("promote", dict(MODEL))
    return gate.decide(cand, kw.pop("controls", controls()), REG, resamples=R, **kw)


def has(decision, reason):
    return any(r.startswith(reason) for r in decision.reasons)


class Positive(unittest.TestCase):
    # Without this, a gate that refuses everything would pass every refusal test below.
    def test_a_good_candidate_is_offline_qualified(self):
        d = decide(artifact(50))
        self.assertEqual(d.decision, gate.OFFLINE_QUALIFIED, d.reasons)
        self.assertIn("no champion: the rule against it was not applied", d.notes)

    def test_a_candidate_equal_to_its_champion_is_not_refused_as_worse(self):
        d = decide(artifact(50), champion=artifact(50), reference=artifact(50))
        self.assertEqual(d.decision, gate.OFFLINE_QUALIFIED, d.reasons)
        self.assertEqual(d.numbers["minus_champion"], [0.0, 0.0])


class WellFormed(unittest.TestCase):
    # 1% of 3,080 is 30.8 rows: 30 passes, 31 is refused. Mutation that turns this red: >= instead of >, or a rate sum.
    def test_the_boundary_is_thirty_rows(self):
        self.assertEqual(decide(artifact(50, malformed=30)).decision, gate.OFFLINE_QUALIFIED)
        d = decide(artifact(50, malformed=31))
        self.assertEqual(d.decision, gate.REFUSE)
        self.assertTrue(has(d, gate.MALFORMED), d.reasons)

    # The 30-row case from the design: answered badly in form or wrongly in content, the gate sees the same accuracy.
    def test_format_errors_and_wrong_labels_cost_the_same(self):
        malformed = decide(artifact(0, malformed=30))
        wrong = artifact(0)
        for row in wrong.rows[:30]:
            row["label"] = NAMES[(NAMES.index(row["gold"]) + 1) % 77]
            row["raw"] = prompt.answer(row["label"])
        seal(wrong)
        self.assertEqual(malformed.numbers["candidate"]["accuracy"], decide(wrong).numbers["candidate"]["accuracy"])


class LabelMap(unittest.TestCase):
    # Two labels swapped and everything else perfect beat the champion on average; v1 promoted exactly this.
    # Mutation that turns this red: drop the per-label floor and the label map rule.
    def test_two_swapped_labels_are_refused(self):
        swapped = dict(MODEL, label_map_sha256=gate.label_map_digest(NAMES[:2][::-1] + NAMES[2:]))
        d = decide(artifact(0, swap=("l0", "l1"), model=swapped), promote=swapped, champion=artifact(10))
        self.assertEqual(d.decision, gate.REFUSE)
        self.assertTrue(has(d, gate.LABEL_MAP), d.reasons)
        self.assertTrue(has(d, gate.COLLAPSED), d.reasons)
        self.assertGreater(d.numbers["candidate"]["accuracy"], 0.97)

    # The floor alone, with the label map intact: a model that never answers one intent is refused.
    def test_a_collapsed_label_is_refused_even_with_the_right_map(self):
        d = decide(artifact(0, swap=("l0", "l1")))
        self.assertTrue(has(d, gate.COLLAPSED), d.reasons)
        self.assertFalse(has(d, gate.LABEL_MAP), d.reasons)


class Controls(unittest.TestCase):
    # Mutation that turns this red: skip the control comparison, or compare with >= 0 against a tie.
    def test_a_candidate_that_does_not_beat_tfidf_is_refused(self):
        d = decide(artifact(10))
        self.assertTrue(has(d, "does_not_beat_tfidf"), d.reasons)

    # A candidate that beats TF-IDF but only ties the registered pretrained control is refused for that alone.
    # Mutation that turns this red: skip the comparison with the pretrained control.
    def test_a_candidate_that_only_ties_the_pretrained_control_is_refused(self):
        tied = artifact(50)
        reg = copy.deepcopy(REG)
        reg.controls_manifest_sha256["pretrained"] = gate.manifest_digest(tied.manifest)
        d = gate.decide(artifact(50), {"tfidf": tfidf_artifact(10), "pretrained": tied}, reg, promote=dict(MODEL), resamples=R)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertEqual([r.split(":")[0] for r in d.reasons], ["does_not_beat_pretrained"])

    def test_a_missing_control_refuses(self):
        d = decide(artifact(50), controls={"tfidf": tfidf_artifact(10)})
        self.assertTrue(has(d, "does_not_beat_pretrained"), d.reasons)


class ChampionAndReference(unittest.TestCase):
    def test_a_clearly_worse_candidate_is_refused(self):
        d = decide(artifact(12), champion=artifact(0))  # about 91.7% against a perfect champion
        self.assertTrue(has(d, "worse_than_champion"), d.reasons)

    # Mutation that turns this red: call a straddling interval worse, or call it fine.
    def test_a_straddling_interval_is_insufficient_evidence(self):
        d = decide(artifact(40), champion=artifact(50))  # 2.5% vs 2% wrong; the interval measured [-0.011, 0.0016]
        lo, hi = d.numbers["minus_champion"]
        self.assertLess(lo, gate.NONINFERIORITY_MARGIN)
        self.assertGreater(hi, gate.NONINFERIORITY_MARGIN)
        self.assertEqual(d.decision, gate.INSUFFICIENT, d.reasons)

    def test_the_fixed_reference_is_judged_like_the_champion(self):
        d = decide(artifact(12), champion=artifact(12), reference=artifact(0))
        self.assertTrue(has(d, "worse_than_reference"), d.reasons)


class Integrity(unittest.TestCase):
    def test_rows_in_another_order_give_the_same_decision(self):
        a = artifact(50)
        b = copy.deepcopy(a)
        b.rows.reverse()
        self.assertEqual(decide(a).numbers, decide(b).numbers)

    # Only the manifest's digest changes, so no other rule can refuse in the digest check's place.
    # Mutation that turns this red: stop checking the predictions digest.
    def test_a_predictions_file_that_does_not_match_its_manifest_is_refused(self):
        a = artifact(50)
        a.manifest["predictions_sha256"] = "0" * 64
        d = decide(a)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, f"{gate.INTEGRITY}: candidate predictions do not match"), d.reasons)
        # The record holds the digest of the rows actually read, not the one the manifest claims.
        self.assertEqual(d.judged["candidate"]["predictions_sha256"], gate.predictions_digest(a.rows))

    # A malformed file is refused with a record, never a crash.
    # Mutation that turns this red: hash or index the rows before checking their shape.
    def test_rows_that_are_not_a_list_or_have_unhashable_ids_are_refused(self):
        for name, change in {"rows null": None, "id is a list": "list-id"}.items():
            with self.subTest(name):
                a = artifact(50)
                if change is None:
                    a.rows = None
                else:
                    a.rows[0]["id"] = []
                d = decide(a)
                self.assertEqual(d.decision, gate.REFUSE, d.reasons)
                self.assertTrue(has(d, gate.INTEGRITY), d.reasons)

    # The number of resamples changes the interval, so the record must say which was used.
    # Mutation that turns this red: leave it out of the record.
    def test_the_decision_records_its_resamples(self):
        self.assertEqual(decide(artifact(50)).numbers["resamples"], R)

    def test_a_missing_or_repeated_row_is_refused(self):
        a = artifact(50)
        a.rows.pop()
        a.manifest["predictions_sha256"] = gate.predictions_digest(a.rows)
        self.assertTrue(has(decide(a), gate.INTEGRITY))
        # The repeat is appended, so the id set is still exact and only the repeat check can refuse it.
        b = artifact(50)
        b.rows.append(dict(b.rows[0]))
        d = decide(seal(b))
        self.assertTrue(has(d, f"{gate.INTEGRITY}: candidate repeats a row id"), d.reasons)

    def test_a_non_finite_or_missing_number_is_refused(self):
        for value in (math.nan, math.inf, None, "1"):
            a = artifact(50)
            a.manifest["test_evaluation_index"] = value
            with self.subTest(value=value):
                self.assertTrue(has(decide(a), gate.INTEGRITY))

    def test_another_test_set_is_not_comparable(self):
        a = artifact(50)
        a.manifest["test_manifest_sha256"] = "x" * 64
        self.assertTrue(has(decide(a), gate.NOT_COMPARABLE))

    # Mutation that turns this red: compare only the adapter, or skip the binding.
    def test_an_evaluation_of_another_artifact_is_refused(self):
        for key in ("adapter_sha256", "base_revision", "tokenizer_revision", "inference_manifest_sha256"):
            with self.subTest(key=key):
                d = decide(artifact(50), promote=dict(MODEL, **{key: "other"}))
                self.assertTrue(has(d, gate.NOT_BOUND), d.reasons)

    # The served label map is part of what is promoted; the evaluation's map being right says nothing about it.
    # Mutation that turns this red: compare the label map with the registration only, not with the artifact to promote.
    def test_an_artifact_to_promote_with_another_label_map_is_refused(self):
        d = decide(artifact(50), promote=dict(MODEL, label_map_sha256="0" * 64))
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, gate.NOT_BOUND), d.reasons)

    # JSON can carry an unpaired surrogate that UTF-8 cannot encode; the gate must still return a refusal.
    # Mutation that turns this red: encode for the digest without handling the error.
    # A manifest the record cannot hash, or one holding a non-finite number, does not name what was judged.
    # Mutation that turns this red: accept a manifest whose digest could not be computed.
    def test_a_manifest_that_cannot_be_hashed_is_refused(self):
        for name, value in {"unpaired surrogate": "\ud800", "infinity": math.inf}.items():
            for slot in ("candidate", "champion"):
                with self.subTest(name=name, slot=slot):
                    a, champ = artifact(50), artifact(50)
                    (a if slot == "candidate" else champ).manifest["note"] = value
                    d = decide(a, champion=champ)
                    self.assertEqual(d.decision, gate.REFUSE, d.reasons)
                    self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
                    self.assertIsNone(d.judged[slot]["manifest_sha256"])

    def test_a_row_that_cannot_be_encoded_is_refused_with_a_record(self):
        a = artifact(50)
        a.rows[0]["raw"] = "\ud800"
        d = decide(a)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
        self.assertIsNone(d.judged["candidate"]["predictions_sha256"])

    def test_a_test_evaluation_beyond_the_plan_is_refused(self):
        a = artifact(50)
        a.manifest["test_evaluation_index"] = 4
        self.assertTrue(has(decide(a), gate.TEST_BUDGET))


class Reparse(unittest.TestCase):
    # The gate's positive fixture before #708 was exactly this, and the gate qualified it.
    # A conversion between evaluator and gate that dropped the text would have looked the same.
    # Mutation that turns this red: trust the recorded outcome and label instead of re-parsing raw.
    def test_the_empty_text_fixture_is_refused(self):
        d = decide(empty_text_artifact())
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)

    # Each row breaks the agreement between the text and the recorded outcome in one way.
    def test_a_recorded_outcome_the_text_does_not_support_is_refused(self):
        cases = {
            "another label": {"raw": prompt.answer("l7")},
            "prose recorded as ok": {"raw": "l0"},
            "length stop recorded as ok": {"finish": "length"},
            "valid text recorded as a format error": {"outcome": ev.FORMAT_ERROR, "label": None},
            "valid text recorded as truncated": {"outcome": ev.TRUNCATED, "label": None},
            "an unknown finish state": {"finish": "eos"},
            "no raw text field": {"raw": None},
        }
        for name, change in cases.items():
            with self.subTest(name):
                a = artifact(50)
                a.rows[5].update(change)
                d = decide(seal(a))
                self.assertEqual(d.decision, gate.REFUSE, d.reasons)
                self.assertTrue(has(d, gate.INTEGRITY), d.reasons)

    # Positive: a length stop and an engine error are legitimate rows, as long as the outcome is the one they imply.
    def test_truncated_and_failed_rows_that_match_their_finish_are_accepted(self):
        a = artifact(50)
        a.rows[1].update(finish="length", raw=prompt.answer(a.rows[1]["gold"]), outcome=ev.TRUNCATED, label=None)
        a.rows[2].update(finish="error", raw="timeout after 30s", outcome=ev.FORMAT_ERROR, label=None)
        d = decide(seal(a))
        self.assertEqual(d.decision, gate.OFFLINE_QUALIFIED, d.reasons)
        self.assertEqual(d.numbers["candidate"]["not_ok_rows"], 2)

    # The controls and the champion are read with the same parser; a broken pretrained control is not a weak bar.
    # Mutation that turns this red: re-parse the candidate only.
    def test_a_baseline_with_empty_text_is_refused(self):
        d = decide(artifact(50), controls={"tfidf": tfidf_artifact(10), "pretrained": empty_text_artifact()})
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
        d = decide(artifact(50), champion=empty_text_artifact())
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)


def recorded_tfidf() -> tuple[gate.Artifact, gate.Registered]:
    """The TF-IDF control as committed in results/, and a registration built from the committed splits manifest.

    The test split itself is not in the repository, so the registered gold is read from the recorded rows.
    That makes the gold check circular here; the test below checks the rows' shape against the design page instead,
    and the predictions digest is the one the design page's measurement registered, written out rather than read back.
    """
    out = HERE / "results" / "tfidf-control"
    manifest = json.loads((out / "manifest.json").read_text(encoding="utf-8"))
    with (out / "predictions.jsonl").open(encoding="utf-8") as f:
        rows = [json.loads(line) for line in f]
    splits = json.loads((HERE / "results" / "splits-manifest.json").read_text(encoding="utf-8"))
    names = splits["labels"]
    reg = gate.Registered(splits["splits"]["test"]["sha256"], gate.label_map_digest(names),
                          {r["id"]: r["gold"] for r in rows}, names, {"tfidf": RECORDED_TFIDF_MANIFEST_SHA256})
    return gate.Artifact(manifest, rows), reg


# The manifest digest of the committed TF-IDF control; test-ledger.jsonl holds only its params digest.
# It binds the params (C = 100) and the predictions digest together, written out rather than read back.
RECORDED_TFIDF_MANIFEST_SHA256 = "79034b6ab971574ff6f574576323e18325e5b08d6cbaeff4e1c73472fe86d7cd"


def recorded_setup():
    """The recorded control, a candidate and a pretrained control on its rows, with the pretrained one registered."""
    tfidf, reg = recorded_tfidf()
    model = dict(MODEL, label_map_sha256=reg.label_map_sha256)
    cand = artifact(50, gold=reg.gold, reg=reg, model=model)
    pretrained = artifact(3, gold=reg.gold, reg=reg, model=model)
    reg.controls_manifest_sha256["pretrained"] = gate.manifest_digest(pretrained.manifest)
    return tfidf, reg, model, cand, pretrained


class Schemas(unittest.TestCase):
    # The recorded control, unchanged, under the gate that now re-parses generated text.
    # Mutation that turns this red: read the TF-IDF control with the generative schema.
    def test_the_recorded_tfidf_control_validates_under_its_own_schema(self):
        tfidf, reg, model, cand, pretrained = recorded_setup()
        d = gate.decide(cand, {"tfidf": tfidf, "pretrained": pretrained}, reg, promote=model, resamples=R)
        self.assertEqual(d.decision, gate.OFFLINE_QUALIFIED, d.reasons)
        self.assertAlmostEqual(sum(r["label"] == r["gold"] for r in tfidf.rows) / 3080, 0.8886, places=4)
        # Independent of the rows' own gold: the design page's test is ids 0 to 3,079 with exactly 40 rows per label.
        self.assertEqual(sorted(reg.gold), [f"test-{i:04d}" for i in range(3080)])
        self.assertEqual({n: list(reg.gold.values()).count(n) for n in reg.names}, dict.fromkeys(reg.names, 40))

    # The control's own params digest only says the artifact agrees with itself; the registered digest says it is the one.
    # Mutation that turns this red: stop comparing the TF-IDF control with its registration.
    def test_a_substituted_or_unregistered_tfidf_control_is_refused(self):
        tfidf, reg, model, cand, pretrained = recorded_setup()
        weak = copy.deepcopy(tfidf)
        for i, row in enumerate(weak.rows):
            if i % 2:
                row["raw"] = row["label"] = reg.names[(reg.names.index(row["gold"]) + 1) % 77]
        d = gate.decide(cand, {"tfidf": seal(weak), "pretrained": pretrained}, reg, promote=model, resamples=R)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, gate.NOT_COMPARABLE), d.reasons)
        unregistered = gate.Registered(reg.test_manifest_sha256, reg.label_map_sha256, reg.gold, reg.names,
                                       {"pretrained": reg.controls_manifest_sha256["pretrained"]})
        d = gate.decide(cand, {"tfidf": tfidf, "pretrained": pretrained}, unregistered, promote=model, resamples=R)
        self.assertTrue(has(d, f"{gate.NOT_COMPARABLE}: no tfidf control"), d.reasons)

    # The same scores relabelled as another fit, with a params digest that agrees with the new params.
    # Mutation that turns this red: register the predictions digest only.
    def test_the_recorded_scores_cannot_be_relabelled_as_another_fit(self):
        tfidf, reg, model, cand, pretrained = recorded_setup()
        tfidf.manifest["params"]["c"] = 0.1
        tfidf.manifest["model"]["params_sha256"] = gate.params_digest(tfidf.manifest["params"])
        d = gate.decide(cand, {"tfidf": tfidf, "pretrained": pretrained}, reg, promote=model, resamples=R)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, gate.NOT_COMPARABLE), d.reasons)

    # The design's pretrained control is one fixed model on one prompt; an unregistered one is any model at all.
    # Mutation that turns this red: require registration for the TF-IDF control only.
    def test_an_unregistered_pretrained_control_is_refused(self):
        tfidf, reg, model, cand, pretrained = recorded_setup()
        del reg.controls_manifest_sha256["pretrained"]
        d = gate.decide(cand, {"tfidf": tfidf, "pretrained": pretrained}, reg, promote=model, resamples=R)
        self.assertTrue(has(d, f"{gate.NOT_COMPARABLE}: no pretrained control"), d.reasons)

    # A well-formed but weaker pretrained control in place of the registered one makes the bar lower.
    # Mutation that turns this red: check that a registration exists but not that it matches.
    def test_a_substituted_pretrained_control_is_refused(self):
        tfidf, reg, model, cand, _ = recorded_setup()
        weaker = artifact(2, gold=reg.gold, reg=reg, model=model)
        d = gate.decide(cand, {"tfidf": tfidf, "pretrained": weaker}, reg, promote=model, resamples=R)
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, f"{gate.NOT_COMPARABLE}: pretrained control is not"), d.reasons)

    # Mutation that turns this red: skip the check of a classifier's rows, or accept any kind in either slot.
    def test_a_tfidf_artifact_that_breaks_its_schema_is_refused(self):
        cases = {
            "raw is not the label": {"raw": "l9"},
            "not ok": {"outcome": ev.FORMAT_ERROR, "label": None},
            "not stopped": {"finish": "length"},
        }
        for name, change in cases.items():
            with self.subTest(name):
                t = tfidf_artifact(10)
                t.rows[3].update(change)
                d = decide(artifact(50), controls={"tfidf": seal(t), "pretrained": artifact(3)})
                self.assertTrue(has(d, gate.INTEGRITY), d.reasons)

    # A generative model that declared itself a classifier would have its text skipped; each slot names its kind.
    # Mutation that turns this red: take the schema from the artifact's own kind without checking the slot.
    def test_each_slot_requires_its_own_kind(self):
        # A complete classifier artifact, params and all, so only the slot's kind can refuse it.
        as_classifier = tfidf_artifact(50)
        as_classifier.manifest["model"] = dict(MODEL, kind="tfidf", params_sha256=as_classifier.manifest["model"]["params_sha256"])
        as_classifier.manifest.update(test_evaluation_index=1, plan_test_budget=3)
        d = decide(as_classifier)
        self.assertTrue(has(d, f"{gate.INTEGRITY}: candidate is a 'tfidf' model"), d.reasons)
        d = decide(artifact(50), controls={"tfidf": artifact(10), "pretrained": artifact(3)})
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
        no_kind = artifact(50, model={k: v for k, v in MODEL.items() if k != "kind"})
        d = decide(no_kind, promote=dict(MODEL))
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)


def canonical_sha256(obj) -> str:
    return hashlib.sha256(json.dumps(obj, sort_keys=True, ensure_ascii=False).encode()).hexdigest()


class Binding(unittest.TestCase):
    # A decision must name exactly what it judged, or a record cannot be tied back to the artifacts it read.
    # Mutation that turns this red: leave an artifact out of the record, or record a digest the manifest does not carry.
    # Every slot holds a different artifact, so a record that swapped two slots would not match.
    def test_the_decision_names_every_artifact_it_judged(self):
        cand, ctl, champ, ref = artifact(50), controls(), artifact(25), artifact(20)
        d = gate.decide(cand, ctl, REG, promote=dict(MODEL), champion=champ, reference=ref, resamples=R)
        self.assertEqual(d.decision, gate.OFFLINE_QUALIFIED, d.reasons)
        expected = {role: {"manifest_sha256": canonical_sha256(a.manifest), "predictions_sha256": gate.predictions_digest(a.rows)}
                    for role, a in (("candidate", cand), ("tfidf", ctl["tfidf"]), ("pretrained", ctl["pretrained"]),
                                    ("champion", champ), ("reference", ref))}
        self.assertEqual(len({v["predictions_sha256"] for v in expected.values()}), 5)
        self.assertEqual(d.judged, expected)

    # Mutation that turns this red: build the record from the controls mapping as given, or accept unknown slots.
    def test_a_control_under_another_name_cannot_rewrite_the_record(self):
        cand, stray = artifact(50), empty_text_artifact()
        d = decide(cand, controls={**controls(), "candidate": stray})
        self.assertEqual(d.decision, gate.REFUSE, d.reasons)
        self.assertTrue(has(d, f"{gate.INTEGRITY}: unknown control slots"), d.reasons)
        self.assertEqual(d.judged["candidate"]["predictions_sha256"], gate.predictions_digest(cand.rows))

    # A missing key is not an explicit null, and a malformed manifest is refused, never a crash.
    # Mutation that turns this red: read rows with .get() and no key check, or hash params that are not finite.
    def test_missing_fields_and_malformed_manifests_are_refused(self):
        a = artifact(50, malformed=1)
        bad = next(r for r in a.rows if r["outcome"] == ev.FORMAT_ERROR)
        del bad["label"]
        d = decide(seal(a))
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
        b = artifact(50)
        b.manifest["model"] = "generative"
        d = decide(b)
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)
        for params in (None, {"c": math.nan}):
            with self.subTest(params=params):
                t = tfidf_artifact(10)
                t.manifest["params"] = params
                t.manifest["model"]["params_sha256"] = hashlib.sha256(json.dumps(params, sort_keys=True).encode()).hexdigest()
                d = decide(artifact(50), controls={"tfidf": t, "pretrained": artifact(3)})
                self.assertTrue(has(d, gate.INTEGRITY), d.reasons)

    # The control's params are what was fitted; a digest that does not match them names some other control.
    # Mutation that turns this red: stop recomputing the params digest.
    def test_a_tfidf_control_whose_params_do_not_match_their_digest_is_refused(self):
        t = tfidf_artifact(10)
        t.manifest["params"]["c"] = 0.1
        d = decide(artifact(50), controls={"tfidf": t, "pretrained": artifact(3)})
        self.assertTrue(has(d, gate.INTEGRITY), d.reasons)


if __name__ == "__main__":
    unittest.main()
