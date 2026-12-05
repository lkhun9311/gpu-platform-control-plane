#!/usr/bin/env python3
"""Measures how long an issued key takes to be accepted by the gateway, and a revoked one to be refused.

Each round issues a key through the control API, polls the gateway with it until it is no longer 401, then revokes it
and polls until it is 401 again.
The revoke clock starts before the revoke request is sent, so it covers the API's commit, its Secret write, the
apiserver's watch event and the gateway's informer, which is the whole path a revoke takes.

The poll asks for a model no deployment serves, so an accepted key is answered 404 without reaching a backend, and
every answer is either 401 (key refused) or something else (key accepted).
Prints one JSON line per round and a summary line; exits non-zero when any round timed out.
"""

import argparse
import base64
import http.client
import json
import math
import sys
import time
import urllib.parse

POLL_GAP_S = 0.002


def nearest_rank(sorted_values, q):
    """The q-quantile by the nearest-rank method, so the figure is always one that was observed."""
    k = max(1, math.ceil(q * len(sorted_values)))
    return sorted_values[k - 1]


class Conn:
    """One keep-alive connection, reopened when the server closes it."""

    def __init__(self, base):
        u = urllib.parse.urlparse(base)
        self.host, self.port = u.hostname, u.port
        self.c = None

    def request(self, method, path, body, headers):
        for attempt in range(2):
            try:
                if self.c is None:
                    self.c = http.client.HTTPConnection(self.host, self.port, timeout=10)
                self.c.request(method, path, body=body, headers=headers)
                r = self.c.getresponse()
                data = r.read()
                if r.getheader("Connection", "").lower() == "close":
                    self.c.close()
                    self.c = None
                return r.status, data
            except (http.client.HTTPException, OSError):
                if self.c is not None:
                    self.c.close()
                self.c = None
                if attempt == 1:
                    raise
        raise AssertionError("unreachable")


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--api", required=True)
    p.add_argument("--gateway", required=True)
    p.add_argument("--tenant", required=True)
    p.add_argument("--user", required=True)
    p.add_argument("--password", required=True)
    p.add_argument("--rounds", type=int, default=100)
    p.add_argument("--timeout", type=float, default=30.0)
    a = p.parse_args()

    auth = "Basic " + base64.b64encode(f"{a.user}:{a.password}".encode()).decode()
    api, gw = Conn(a.api), Conn(a.gateway)
    probe = json.dumps({"model": "no-such-model", "messages": [{"role": "user", "content": "x"}]})

    def gateway_status(key):
        s, _ = gw.request("POST", "/v1/chat/completions", probe,
                          {"Authorization": "Bearer " + key, "Content-Type": "application/json"})
        return s

    def wait(key, refused, start):
        """Polls until the key is refused (or accepted), returning elapsed ms and the number of polls."""
        polls = 0
        while True:
            s = gateway_status(key)
            polls += 1
            now = time.monotonic()
            if (s == 401) == refused:
                return (now - start) * 1000.0, polls, s
            if now - start > a.timeout:
                return None, polls, s
            # Every poll is a ledger row, so the loop yields briefly; the figures are therefore resolved to about 2ms.
            time.sleep(POLL_GAP_S)

    issue_ms, revoke_ms, failed = [], [], 0
    for i in range(a.rounds):
        s, body = api.request("POST", f"/api/v1/tenants/{a.tenant}/keys", "{}",
                              {"Authorization": auth, "Content-Type": "application/json"})
        if s != 201:
            print(json.dumps({"round": i, "error": f"issue answered {s}", "body": body.decode()[:200]}))
            failed += 1
            continue
        issued = json.loads(body)
        key, key_id = issued["secret"], issued["key"]["id"]
        t_issue = time.monotonic()
        accepted_ms, accept_polls, accept_status = wait(key, refused=False, start=t_issue)

        t_revoke = time.monotonic()
        s, body = api.request("POST", f"/api/v1/tenants/{a.tenant}/keys/{key_id}/revoke", "",
                              {"Authorization": auth})
        t_answer = time.monotonic()
        if s != 200:
            print(json.dumps({"round": i, "error": f"revoke answered {s}", "body": body.decode()[:200]}))
            failed += 1
            continue
        revoked = json.loads(body)
        refused_ms, refuse_polls, _ = wait(key, refused=True, start=t_revoke)
        row = {
            "round": i,
            "issueToAcceptedMs": accepted_ms,
            "acceptedStatus": accept_status,
            "revokeToRefusedMs": refused_ms,
            "revokeAnswerMs": (t_answer - t_revoke) * 1000.0,
            "publishedInAnswer": revoked["published"],
            "snapshotVersion": revoked["snapshotVersion"],
            "polls": refuse_polls,
        }
        print(json.dumps(row), flush=True)
        if accepted_ms is None or refused_ms is None:
            failed += 1
            continue
        issue_ms.append(accepted_ms)
        revoke_ms.append(refused_ms)

    summary = {"summary": True, "rounds": a.rounds, "failedRounds": failed}
    for name, xs in (("revokeToRefusedMs", revoke_ms), ("issueToAcceptedMs", issue_ms)):
        xs = sorted(xs)
        if xs:
            summary[name] = {
                "n": len(xs),
                "p50": round(nearest_rank(xs, 0.50), 1),
                "p90": round(nearest_rank(xs, 0.90), 1),
                "p99": round(nearest_rank(xs, 0.99), 1),
                "max": round(xs[-1], 1),
            }
    print(json.dumps(summary), flush=True)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
