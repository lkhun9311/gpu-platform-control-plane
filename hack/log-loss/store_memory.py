"""Most memory of the shipped log store while the shipped collector reads what piled up in the log files.

Usage: store_memory.py [REPEATS]     prints one JSON line for each run; it needs Docker and no cluster.

Each run starts an empty store with its shipped memory limit, then a collector with its shipped configuration on log
files that are already full, as after a collector was away.
The kubelet leaves two files of 10 MiB readable for each container, which are about 80,000 lines of one gateway.
The memory is the store's anonymous memory, read from its cgroup every 20 ms.
"""
import json
import os
import re
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "config", "incident-logs")
FILE_LINES = 40000
LIMIT = "512m"
WAIT_S = 100


def docker(*args, check=True):
    r = subprocess.run(["docker", *args], capture_output=True, text=True)
    if check and r.returncode:
        sys.exit(f"docker {args[0]}: {r.stderr[-400:]}")
    return r.stdout.strip()


def image(name):
    """The image that the kustomization pins by digest."""
    text = open(os.path.join(ROOT, "kustomization.yaml")).read()
    found = re.search(rf"- name: {re.escape(name)}\n(?:(?!\s+- name:).*\n)*?\s+digest: (sha256:[0-9a-f]+)", text)
    return f"{name}@{found.group(1)}" if found else sys.exit(f"no digest of {name}")


def backlog(top, gateways):
    """Two full log files for each gateway, with lines of the size a served request writes."""
    began = time.time() - 600
    for g in range(gateways):
        d = os.path.join(top, f"gpu-platform-control-plane-system_gateway-test-{g}_{g}", "gateway")
        os.makedirs(d)
        for f, name in enumerate(("0.log.20260101-000000", "0.log")):
            with open(os.path.join(d, name), "w") as h:
                for i in range(FILE_LINES):
                    n = f * FILE_LINES + i
                    at = time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(began + n / 200)) + f".{n % 200 * 5:03d}000000Z"
                    line = {"msg": "request handed to backend", "level": "info", "ts": at, "tenant": f"team-{n % 2}", "request_id": f"g{g}-request-{n // 3}",
                            "entry_id": f"{g:04x}{n:028x}", "line_no": str(n), "log_writer": f"{g:032x}", "backend": "http://engine.team.svc:8000"}
                    h.write(f"{at} stdout F {json.dumps(line)}\n")


def held(base):
    try:
        with urllib.request.urlopen(base + "/select/logsql/query?query=*%20%7C%20stats%20count()%20n", timeout=5) as r:
            return int(json.loads(r.read())["n"])
    except (OSError, ValueError, KeyError):
        return None


def run(logs, gateways, cpus, repeat):
    name, want = f"gpuaas-store-memory-{os.getpid()}", gateways * 2 * FILE_LINES
    limit = ["--cpus", cpus] if cpus else []
    peak, done = [0], threading.Event()
    docker("network", "create", name)
    try:
        store = docker("run", "-d", "--name", name + "-store", "--network", name, "--network-alias", "log-store", "--memory", LIMIT, "--memory-swap", LIMIT, *limit,
                       "-p", "127.0.0.1:0:9428", image("victoriametrics/victoria-logs"), "-storageDataPath=/data", "-retentionPeriod=7d", "-inmemoryDataFlushInterval=1s", "-httpListenAddr=:9428")
        base = "http://127.0.0.1:" + docker("port", name + "-store", "9428").split(":")[-1]
        while held(base) is None and json.loads(docker("inspect", name + "-store"))[0]["State"]["Running"]:
            time.sleep(0.2)

        def watch():
            while not done.is_set():
                try:
                    with open(f"/sys/fs/cgroup/system.slice/docker-{store}.scope/memory.stat") as h:
                        peak[0] = max(peak[0], int(h.readline().split()[1]))
                except (OSError, IndexError):
                    pass
                time.sleep(0.02)

        watcher = threading.Thread(target=watch)
        watcher.start()
        began, got = time.time(), 0
        docker("run", "-d", "--name", name + "-collector", "--network", name, "--memory", "256m", "--memory-swap", "256m", "--user", "0:0", "-e", "LOG_STORE_TOKEN=unused", "--tmpfs", "/state",
               "-v", os.path.join(os.path.abspath(ROOT), "collector-config.yaml") + ":/conf/config.yaml:ro", "-v", logs + ":/var/log/pods:ro", image("otel/opentelemetry-collector-k8s"), "--config=/conf/config.yaml")
        killed = False
        while got < want and not killed and time.time() - began < WAIT_S:
            time.sleep(0.5)
            got = held(base) or got
            killed = json.loads(docker("inspect", name + "-store"))[0]["State"]["OOMKilled"]
        took = time.time() - began
        done.set()
        watcher.join()
        if not peak[0]:
            sys.exit("the store's memory was never read, so there is no figure")
        print(json.dumps({"backlog_lines": want, "store_cpus": cpus or "no limit", "repeat": repeat, "peak_anon_mib": round(peak[0] / 2**20), "killed_for_memory": killed, "lines_held": got, "seconds": round(took, 1)}), flush=True)
    finally:
        done.set()
        docker("rm", "-f", name + "-store", name + "-collector", check=False)
        docker("network", "rm", name, check=False)


def main():
    repeats = int(sys.argv[1]) if len(sys.argv) > 1 else 3
    print(json.dumps({"cores": os.cpu_count(), "store_memory_limit": LIMIT, "store": image("victoriametrics/victoria-logs"), "collector": image("otel/opentelemetry-collector-k8s")}), flush=True)
    for gateways in (1, 4):
        with tempfile.TemporaryDirectory() as logs:
            os.chmod(logs, 0o755)
            backlog(logs, gateways)
            for repeat in range(1, repeats + 1):
                for cpus in (None, "1"):
                    run(logs, gateways, cpus, repeat)


if __name__ == "__main__":
    main()
