#!/usr/bin/env python3
"""Joins what three processes wrote about each request and counts every one whose accounts differ.

  delegated-traffic-score.py CLIENT.jsonl PICKER.jsonl ENGINES.jsonl NAMESPACE DEPLOYMENT [POD]
  delegated-traffic-score.py --self-test

CLIENT is a row per request with the gateway's X-Endpoint-* headers.
PICKER is the picker's own log line for each question, by pick ID.
ENGINES is the engines' own line for each request they received, with the Pod whose log it is in.

A request is right when it was answered in full, the gateway said a picker chose, the Pod it says was picked and the
Pod it says served are the Pod whose log holds the request, the picker's log names that Pod's address under the pick
ID, and the Pod belongs to the deployment; with POD, it is also that Pod.
"""
import collections
import json
import sys


def score(sent, picks, lines, namespace, deployment, pod=None):
    chose = collections.defaultdict(list)
    for p in picks:
        chose[p["x-request-id"]].append(p["endpoint"])
    seen = collections.defaultdict(list)
    for line in lines:
        seen[line["stubRequest"]["requestId"]].append(line)
    wrong, per_pod = [], collections.Counter()
    for r in sent:
        hits, h = seen.get(r["id"], []), r["headers"]
        why = None
        if r["code"] != "200" or not r["done"]:
            why = ["not answered in full", r["code"]]
        elif h.get("selection") != "Delegated":
            why = ["the gateway says", h.get("selection"), "chose"]
        elif len(hits) != 1:
            why = ["engines that logged it", len(hits)]
        elif not h.get("picked") == h.get("served") == hits[0]["pod"]:
            why = ["picked", h.get("picked"), "served", h.get("served"), "logged by", hits[0]["pod"]]
        elif chose.get(h.get("pickId")) != [hits[0]["endpoint"]]:
            why = ["the picker's log names", chose.get(h.get("pickId")), "and served", hits[0]["endpoint"]]
        elif hits[0]["stubRequest"]["destination"] != [hits[0]["endpoint"]]:
            why = ["the engine was told", hits[0]["stubRequest"]["destination"]]
        elif (hits[0]["namespace"], hits[0]["deployment"]) != (namespace, deployment):
            why = ["served by", hits[0]["namespace"], hits[0]["deployment"]]
        elif pod and hits[0]["pod"] != pod:
            why = ["served by", hits[0]["pod"], "and not", pod]
        if why:
            wrong.append([r["id"], *why])
        else:
            per_pod[hits[0]["pod"]] += 1
    return {"sent": len(sent), "wrong": len(wrong), "examples": wrong[:5], "perPod": dict(sorted(per_pod.items()))}


def self_test():
    def row(code="200", done=True, **h):
        return [{"id": "r", "code": code, "done": done, "headers": {"selection": "Delegated", "picked": "p1", "served": "p1", "pickId": "k", **h}}]

    def line(pod="p1", ep="e1", dest=("e1",), ns="a", dep="chat"):
        return {"stubRequest": {"requestId": "r", "destination": list(dest)}, "pod": pod, "endpoint": ep, "namespace": ns, "deployment": dep}

    pick = [{"x-request-id": "k", "endpoint": "e1"}]
    assert score(row(), pick, [line()], "a", "chat", "p1")["wrong"] == 0
    cases = (
        ("the Service chose", row(selection="Service"), pick, [line()]),
        ("no claim at all", [{"id": "r", "code": "200", "done": True, "headers": {}}], pick, [line()]),
        ("another Pod served than was picked", row(served="p2"), pick, [line()]),
        ("the serving Pod was not proven", row(served=""), pick, [line()]),
        ("another Pod's log holds it", row(), pick, [line(pod="p2", ep="e2", dest=("e2",))]),
        ("the picker logged no such question", row(), [], [line()]),
        ("the picker logged another address", row(), [{"x-request-id": "k", "endpoint": "e9"}], [line()]),
        ("two answers to one question", row(), pick * 2, [line()]),
        ("the engine was told nothing", row(), pick, [line(dest=())]),
        ("another tenant's engine", row(), pick, [line(ns="b")]),
        ("no engine logged it", row(), pick, []),
        ("two engines logged it", row(), pick, [line(), line()]),
        ("refused", row(code="503", done=False), pick, []),
        ("cut short", row(done=False), pick, [line()]),
    )
    for name, sent, picks, lines in cases:
        assert score(sent, picks, lines, "a", "chat")["wrong"] == 1, name
    assert score(row(), pick, [line()], "a", "chat", "p2")["wrong"] == 1, "another Pod than the forced one"
    print(f"self-test: 1 right case and {len(cases) + 1} wrong ones told apart")


def rows(path):
    with open(path) as f:
        return [json.loads(x) for x in f]


def main(argv):
    if argv == ["--self-test"]:
        return self_test()
    client, picker, engines, namespace, deployment, *pod = argv
    print(json.dumps(score(rows(client), rows(picker), rows(engines), namespace, deployment, *pod)))


if __name__ == "__main__":
    main(sys.argv[1:])
