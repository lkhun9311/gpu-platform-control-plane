"""M1, the CPU half: decide whether one evaluated W2 model artifact is offline_qualified.

Design: docs/superpowers/specs/2026-11-14-w2-banking77-and-m1-gate-design.md (v2). Standard library only.

The gate takes evaluation artifacts, not scores. Each artifact is a manifest and one prediction row per test row id,
and every number the decision rests on is recomputed here from those rows: an interval somebody else computed, or an
aggregate copied into a run, cannot reproduce a paired comparison and cannot be checked against the rows.
serve_approved is a later state with its own required evidence; nothing here can grant it.
"""

from __future__ import annotations

import hashlib
import json
import math
from dataclasses import dataclass, field

import evaluate as ev

OFFLINE_QUALIFIED = "offline_qualified"
REFUSE = "refuse"
INSUFFICIENT = "insufficient_evidence"

OUTCOMES = ("ok", ev.FORMAT_ERROR, ev.TRUNCATED)

# The two kinds of model the gate reads, each with its own row schema.
# A generative model's rows carry the text it wrote, which the gate parses again.
# The TF-IDF control is a classifier with no text; its raw field is the label it chose.
GENERATIVE = "generative"
TFIDF = "tfidf"
# The kind each slot must hold, so a generative model cannot declare itself a classifier and have its text skipped.
SLOT_KIND = {"candidate": GENERATIVE, "pretrained": GENERATIVE, "champion": GENERATIVE, "reference": GENERATIVE,
             "tfidf": TFIDF}

# How a generation ended: on its own, on the length limit, or by an engine error such as a timeout or a transport failure.
STOP, LENGTH, ERROR = "stop", "length", "error"
MAX_NOT_OK_SHARE = 0.01
MIN_LABEL_RECALL = 0.50
NONINFERIORITY_MARGIN = -0.01

# Reasons, spelled once so the tests and the record agree.
INTEGRITY = "integrity"
NOT_COMPARABLE = "not_comparable"
NOT_BOUND = "not_bound_to_promoted_model"
LABEL_MAP = "label_map_differs"
MALFORMED = "too_many_not_ok_rows"
COLLAPSED = "collapsed_label"
TEST_BUDGET = "test_budget_spent"


@dataclass(frozen=True)
class Registered:
    """What the design page fixed before any model was trained: the test rows and their gold labels, and the hashes."""

    test_manifest_sha256: str
    label_map_sha256: str
    gold: dict[str, str]  # row id -> gold label name
    names: list[str]
    # Control name -> the manifest sha256 of the control as it was scored once on test.
    # The manifest names the model, its params and its predictions digest, so the same scores cannot be relabelled.
    # Both controls must be registered; an artifact's own digests only say it agrees with itself.
    controls_manifest_sha256: dict[str, str] = field(default_factory=dict)


@dataclass
class Artifact:
    """One model's evaluation: its manifest and its prediction rows."""

    manifest: dict
    rows: list[dict]


@dataclass
class Decision:
    decision: str
    reasons: list[str] = field(default_factory=list)
    notes: list[str] = field(default_factory=list)
    numbers: dict = field(default_factory=dict)
    # Per slot, the digests of the manifest and the predictions the decision was made on.
    judged: dict = field(default_factory=dict)


def predictions_digest(rows: list[dict]) -> str | None:
    """sha256 over the rows sorted by id, each as canonical JSON, so a reordered file has the same digest.

    None when the rows are not a list or hold text UTF-8 cannot encode, such as an unpaired surrogate JSON allows.
    A malformed file is then refused with a record instead of crashing it.
    """
    if not isinstance(rows, list):
        return None
    h = hashlib.sha256()
    # A row that is not an object still gets a digest, so a malformed file is refused rather than crashing the record.
    try:
        for row in sorted(rows, key=lambda r: str(r.get("id")) if isinstance(r, dict) else json.dumps(r)):
            h.update(json.dumps(row, sort_keys=True, ensure_ascii=False).encode())
            h.update(b"\n")
    except UnicodeEncodeError:
        return None
    return h.hexdigest()


def manifest_digest(manifest: dict) -> str | None:
    """sha256 of the manifest as canonical JSON, which names the model, its scoring and its predictions together.

    None for a manifest that holds a non-finite number or text UTF-8 cannot encode; the gate refuses such a manifest.
    """
    try:
        return hashlib.sha256(json.dumps(manifest, sort_keys=True, ensure_ascii=False, allow_nan=False).encode()).hexdigest()
    except ValueError:
        # UnicodeEncodeError is a ValueError too.
        return None


def params_digest(params) -> str | None:
    """sha256 of a classifier's params the way tfidf.py writes model.params_sha256, or None for params that are not a
    finite JSON object."""
    if not isinstance(params, dict):
        return None
    try:
        return hashlib.sha256(json.dumps(params, sort_keys=True, allow_nan=False).encode()).hexdigest()
    except ValueError:
        return None


# Every field a prediction row must carry; a missing key is not the same as an explicit null.
ROW_KEYS = frozenset({"id", "gold", "raw", "finish", "outcome", "label"})


def expected_row(row: dict, names: list[str], kind: str) -> tuple[str, str | None] | None:
    """The outcome and label a row's own raw text and finish state imply, or None if the row does not fit its schema.

    The evaluator's recorded outcome is not trusted: a conversion that lost or altered the text would otherwise pass.
    """
    raw, finish = row.get("raw"), row.get("finish")
    if not isinstance(raw, str):
        return None
    if kind == TFIDF:
        # A classifier always names a label and has no text that could fail to parse.
        return ("ok", raw) if finish == STOP and raw in names else None
    if finish == LENGTH:
        return ev.TRUNCATED, None
    if finish == ERROR:
        return ev.FORMAT_ERROR, None
    if finish != STOP:
        return None
    parsed = ev.parse_answer(raw, names)
    return (parsed, None) if parsed == ev.FORMAT_ERROR else ("ok", parsed)


def label_map_digest(names: list[str]) -> str:
    """sha256 of the id -> name map, the ontology every prediction is read against."""
    return hashlib.sha256(json.dumps(list(enumerate(names))).encode()).hexdigest()


def _predictions(art: Artifact, reg: Registered, who: str, kind: str) -> tuple[dict[str, str] | None, list[str]]:
    """The predicted label per row id, or None and the reasons the artifact cannot be read as a model of `kind`."""
    reasons = []
    m = art.manifest if isinstance(art.manifest, dict) else {}
    if not isinstance(art.rows, list) or not all(isinstance(r, dict) and set(r) == ROW_KEYS and isinstance(r["id"], str)
                                                 for r in art.rows):
        return None, [f"{INTEGRITY}: {who} rows must be objects with exactly the keys {sorted(ROW_KEYS)} and a string id"]
    if manifest_digest(art.manifest) is None:
        reasons.append(f"{INTEGRITY}: {who} manifest is not finite JSON that UTF-8 can encode, so it cannot be named")
    model = m.get("model") if isinstance(m.get("model"), dict) else {}
    if model.get("kind") != kind:
        reasons.append(f"{INTEGRITY}: {who} is a {model.get('kind')!r} model, this slot reads only {kind!r}")
    elif kind == TFIDF and (params_digest(m.get("params")) is None or params_digest(m["params"]) != model.get("params_sha256")):
        reasons.append(f"{INTEGRITY}: {who} params are not a finite object matching the params_sha256 its model names")
    digest = predictions_digest(art.rows)
    if digest is None or digest != m.get("predictions_sha256"):
        reasons.append(f"{INTEGRITY}: {who} predictions do not match their manifest's sha256")
    if who.endswith(" control"):
        slot = who.removesuffix(" control")
        registered = reg.controls_manifest_sha256.get(slot)
        if registered is None:
            reasons.append(f"{NOT_COMPARABLE}: no {slot} control is registered, so any model could stand in as the bar")
        elif manifest_digest(m) is None or manifest_digest(m) != registered:
            reasons.append(f"{NOT_COMPARABLE}: {who} is not the {slot} control registered for this test")
    ids = [r.get("id") for r in art.rows]
    if len(ids) != len(set(ids)):
        reasons.append(f"{INTEGRITY}: {who} repeats a row id")
    if set(ids) != set(reg.gold):
        reasons.append(f"{INTEGRITY}: {who} rows are not exactly the {len(reg.gold)} registered test row ids")
    if m.get("test_manifest_sha256") != reg.test_manifest_sha256 or m.get("label_map_sha256") != reg.label_map_sha256:
        reasons.append(f"{NOT_COMPARABLE}: {who} was not scored on the registered test rows and label map")
    pred: dict[str, str] = {}
    for r in art.rows:
        rid, outcome, label = r.get("id"), r.get("outcome"), r.get("label")
        if rid in reg.gold and r.get("gold") != reg.gold[rid]:
            reasons.append(f"{INTEGRITY}: {who} row {rid} carries gold {r.get('gold')!r}, registered {reg.gold[rid]!r}")
            break
        if outcome not in OUTCOMES or (outcome == "ok") != (label is not None) or (label is not None and label not in reg.names):
            reasons.append(f"{INTEGRITY}: {who} row {rid} has an inconsistent outcome {outcome!r} / label {label!r}")
            break
        if model.get("kind") == kind and expected_row(r, reg.names, kind) != (outcome, label):
            reasons.append(f"{INTEGRITY}: {who} row {rid} records {outcome!r} / {label!r}, its raw text and finish "
                           f"{r.get('finish')!r} give {expected_row(r, reg.names, kind)!r}")
            break
        pred[rid] = label if outcome == "ok" else outcome
    return (None if reasons else pred), reasons


def _finite_count(value) -> bool:
    return isinstance(value, int) and not isinstance(value, bool) or (
        isinstance(value, float) and math.isfinite(value) and value.is_integer())


def decide(candidate: Artifact, controls: dict[str, Artifact], reg: Registered, *, promote: dict,
           champion: Artifact | None = None, reference: Artifact | None = None,
           resamples: int = ev.BOOTSTRAP_RESAMPLES) -> Decision:
    """offline_qualified, refuse with every reason that applies, or insufficient_evidence."""
    refuse: list[str] = []
    unsure: list[str] = []
    notes: list[str] = []
    # The interval depends on the number of resamples, so the record says which was used.
    numbers: dict = {"resamples": resamples}

    # A control under any other name would never be scored, and could overwrite another slot's line in the record.
    if set(controls) - {"tfidf", "pretrained"}:
        refuse.append(f"{INTEGRITY}: unknown control slots {sorted(set(controls) - {'tfidf', 'pretrained'})}")
    # The record is built from the same fixed slots that are scored, so it names exactly what was judged.
    slots = (("candidate", candidate), ("tfidf", controls.get("tfidf")), ("pretrained", controls.get("pretrained")),
             ("champion", champion), ("reference", reference))
    judged = {role: {"manifest_sha256": manifest_digest(a.manifest), "predictions_sha256": predictions_digest(a.rows)}
              for role, a in slots if a is not None}

    cand, why = _predictions(candidate, reg, "candidate", GENERATIVE)
    refuse += why
    m = candidate.manifest if isinstance(candidate.manifest, dict) else {}

    # Bound to the model that would be promoted: the passing evaluation must name exactly that artifact.
    model = m.get("model") if isinstance(m.get("model"), dict) else {}
    # The label map is among them: the evaluation's map being the registered one says nothing about the served one.
    for key in ("base_revision", "adapter_sha256", "tokenizer_revision", "inference_manifest_sha256", "label_map_sha256"):
        if not model.get(key) or model.get(key) != promote.get(key):
            refuse.append(f"{NOT_BOUND}: {key} of the evaluation and of the artifact to promote differ or are missing")
    if model.get("label_map_sha256") != reg.label_map_sha256:
        refuse.append(f"{LABEL_MAP}: the candidate was trained or served with a different label map")

    index, budget = m.get("test_evaluation_index"), m.get("plan_test_budget")
    if not (_finite_count(index) and _finite_count(budget)) or index < 1 or budget < 1:
        refuse.append(f"{INTEGRITY}: test_evaluation_index and plan_test_budget must be positive whole numbers")
    elif index > budget:
        refuse.append(f"{TEST_BUDGET}: test evaluation {int(index)} of a plan that registered {int(budget)}")

    if cand is not None:
        gold_list = [reg.gold[r] for r in sorted(reg.gold)]
        pred_list = [cand[r] for r in sorted(reg.gold)]
        summary = ev.summarise(gold_list, pred_list, reg.names)
        numbers["candidate"] = {k: v for k, v in summary.items() if k != "per_label_recall"}
        if summary["not_ok_rows"] > MAX_NOT_OK_SHARE * len(reg.gold):
            refuse.append(f"{MALFORMED}: {summary['not_ok_rows']} of {len(reg.gold)} rows are not a label")
        worst = min(summary["per_label_recall"].items(), key=lambda kv: kv[1])
        numbers["candidate"]["worst_label"] = list(worst)
        if worst[1] < MIN_LABEL_RECALL:
            low = sorted(n for n, r in summary["per_label_recall"].items() if r < MIN_LABEL_RECALL)
            refuse.append(f"{COLLAPSED}: recall below {MIN_LABEL_RECALL} for {low}")

        for name in ("tfidf", "pretrained"):
            ctl = controls.get(name)
            if ctl is None:
                refuse.append(f"does_not_beat_{name}: the {name} control is missing")
                continue
            other, why = _predictions(ctl, reg, f"{name} control", SLOT_KIND[name])
            if other is None:
                refuse += why
                continue
            lo, hi = ev.paired_accuracy_interval(reg.gold, cand, other, resamples=resamples)
            numbers[f"minus_{name}"] = [lo, hi]
            if lo <= 0:
                refuse.append(f"does_not_beat_{name}: interval of the accuracy difference is [{lo:.4f}, {hi:.4f}]")

        for name, base in (("champion", champion), ("reference", reference)):
            if base is None:
                notes.append(f"no {name}: the rule against it was not applied")
                continue
            other, why = _predictions(base, reg, name, SLOT_KIND[name])
            if other is None:
                refuse += why
                continue
            lo, hi = ev.paired_accuracy_interval(reg.gold, cand, other, resamples=resamples)
            numbers[f"minus_{name}"] = [lo, hi]
            if hi < NONINFERIORITY_MARGIN:
                refuse.append(f"worse_than_{name}: interval [{lo:.4f}, {hi:.4f}] lies below {NONINFERIORITY_MARGIN}")
            elif lo < NONINFERIORITY_MARGIN:
                # Not shown to be no worse is not shown to be worse; the record must keep the two apart.
                unsure.append(f"not_shown_noninferior_to_{name}: interval [{lo:.4f}, {hi:.4f}] straddles {NONINFERIORITY_MARGIN}")

    if refuse:
        return Decision(REFUSE, refuse + unsure, notes, numbers, judged)
    if unsure:
        return Decision(INSUFFICIENT, unsure, notes, numbers, judged)
    return Decision(OFFLINE_QUALIFIED, [], notes, numbers, judged)
