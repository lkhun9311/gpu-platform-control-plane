#!/usr/bin/env python3
"""Joins the client's requests to the engines' own request lines and counts every request the picker did not place.

  delegated-routing-score.py CLIENT.jsonl ENGINES.jsonl NAMESPACE DEPLOYMENT
  delegated-routing-score.py --self-test

A request is right when it was answered in full, exactly one engine logged it, it carried exactly one destination,
that destination is the address of the engine that logged it, and the engine belongs to the pool's own deployment.
A gateway that chose for itself sends no destination, so its choice is counted wrong and not as luck.
"""
import collections
import json
import sys


def score(sent, lines, namespace, deployment):
    seen = collections.defaultdict(list)
    for line in lines:
        seen[line["stubRequest"]["requestId"]].append(line)
    wrong, per_engine = [], collections.Counter()
    for r in sent:
        hits = seen.get(r["id"], [])
        if r["code"] != "200" or not r["done"]:
            wrong.append([r["id"], "not answered in full", r["code"]])
        elif len(hits) != 1:
            wrong.append([r["id"], "engines that logged it", len(hits)])
        elif hits[0]["stubRequest"]["destination"] != [hits[0]["endpoint"]]:
            wrong.append([r["id"], "destination", hits[0]["stubRequest"]["destination"], "served by", hits[0]["endpoint"]])
        elif (hits[0]["namespace"], hits[0]["deployment"]) != (namespace, deployment):
            wrong.append([r["id"], "served by", hits[0]["namespace"], hits[0]["deployment"]])
        else:
            per_engine[hits[0]["endpoint"]] += 1
    return {"sent": len(sent), "wrong": len(wrong), "examples": wrong[:5], "perEngine": sorted(per_engine.values())}


def self_test():
    def line(dest, ep="e1", ns="a", dep="chat", rid="r"):
        return {"stubRequest": {"requestId": rid, "destination": dest}, "endpoint": ep, "namespace": ns, "deployment": dep}

    ok = [{"id": "r", "code": "200", "done": True}]
    assert score(ok, [line(["e1"])], "a", "chat")["wrong"] == 0
    for name, sent, lines in (
        ("no destination, a gateway's own choice", ok, [line([])]),
        ("another engine than the one picked", ok, [line(["e2"])]),
        ("two destinations", ok, [line(["e1", "e1"])]),
        ("another tenant's engine", ok, [line(["e1"], ns="b")]),
        ("another deployment's engine", ok, [line(["e1"], dep="other")]),
        ("no engine logged it", ok, []),
        ("two engines logged it", ok, [line(["e1"]), line(["e1"])]),
        ("refused", [{"id": "r", "code": "503", "done": False}], []),
        ("cut short", [{"id": "r", "code": "200", "done": False}], [line(["e1"])]),
    ):
        assert score(sent, lines, "a", "chat")["wrong"] == 1, name
    print("self-test: 1 right case and 9 wrong ones told apart")


def main(argv):
    if argv == ["--self-test"]:
        return self_test()
    client, engines, namespace, deployment = argv
    with open(client) as c, open(engines) as e:
        print(json.dumps(score([json.loads(x) for x in c], [json.loads(x) for x in e], namespace, deployment)))


if __name__ == "__main__":
    main(sys.argv[1:])
