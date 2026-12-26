#!/usr/bin/env python3
"""A small language model trained on one GPU, or on the CPU in a rehearsal, that can be stopped and carried on.

Each finished step is reported with its time, its length and the last step that was saved, and so is each save and restore.
A step counts as finished after its loss was read back, because work only queued on the device may never have happened.

  CKPT=off       nothing is saved, so a job that is stopped starts again from step 0
  CKPT=interval  saves every CKPT_EVERY steps, and a stop between two saves loses the steps since the last one
  CKPT=term      the same, and saves once more when it is told to stop

It exits 143 after SIGTERM and never 0, because the Job controller would count a 0 as the job's completion.
"""
import signal
import time

STOP = []
# Set before torch is imported: as the container's first process it would otherwise ignore the signal during the import.
signal.signal(signal.SIGTERM, lambda *_: STOP.append(time.time()))

import ctypes  # noqa: E402
import hashlib  # noqa: E402
import io  # noqa: E402
import json  # noqa: E402
import os  # noqa: E402
import queue  # noqa: E402
import sys  # noqa: E402
import threading  # noqa: E402
import urllib.error  # noqa: E402
import urllib.request  # noqa: E402

BEGAN = time.time()
HUB, CELL, JOB = os.environ["HUB"], os.environ["CELL"], os.environ["JOB"]
POD = os.environ["POD_NAME"]
# A digest and not the name, which carries the node's address on EKS while the record may be published.
NODE = "n" + hashlib.sha256(os.environ.get("NODE_NAME", "").encode()).hexdigest()[:8]
STEPS, CKPT, EVERY = int(os.environ["STEPS"]), os.environ.get("CKPT", "off"), int(os.environ.get("CKPT_EVERY", "0"))
# (width, layers, heads, context, batch): `small` is the study's, `cpu` a rehearsal's and `tiny` a unit test's
MODELS = {"small": (256, 4, 4, 256, 32), "cpu": (128, 2, 4, 64, 8), "tiny": (32, 1, 2, 32, 4)}


def call(method, path, body=None, headers=None, timeout=30):
    with urllib.request.urlopen(urllib.request.Request(HUB + path, data=body, method=method, headers=headers or {}), timeout=timeout) as r:
        return r.read(), r.headers


def clock_offset():
    """(seconds to add to this node's clock to read the hub's, the round trip it is uncertain by)."""
    best = None
    for _ in range(5):
        a = time.time()
        t = json.loads(call("GET", "/clock")[0])["t"]
        b = time.time()
        if best is None or b - a < best[1]:
            best = (t - (a + b) / 2, b - a)
    return best


class Report:
    """Sends events in order from a thread, so that reporting does not lengthen the steps it reports."""

    def __init__(self):
        self.offset, self.rtt = clock_offset()
        self.q, self.seq = queue.Queue(), 0
        threading.Thread(target=self.run, daemon=True).start()

    def __call__(self, event, at=None, **fields):
        # The number lets the scorer drop a batch that was sent twice because its answer was lost.
        self.q.put({"event": event, "t": (at or time.time()) + self.offset, "seq": self.seq, **fields})
        self.seq += 1

    def run(self):
        while True:
            batch = [self.q.get()]
            while not self.q.empty():
                batch.append(self.q.get())
            body = "".join(json.dumps(e) + "\n" for e in batch).encode()
            while True:
                try:
                    call("POST", f"/events/{CELL}/{JOB}/{POD}", body, timeout=5)
                    break
                except OSError as e:
                    print(f"train: the hub did not take {len(batch)} events: {e}", file=sys.stderr, flush=True)
                    time.sleep(0.5)
            for _ in batch:
                self.q.task_done()
            time.sleep(0.2)

    def flush(self, limit=15):
        end = time.time() + limit
        while self.q.unfinished_tasks:
            if time.time() > end:
                raise SystemExit("train: the last events never reached the hub")
            time.sleep(0.02)


def leave(report, code, event, **fields):
    report(event, **fields)
    report.flush()
    # Without the interpreter's own shutdown, which would hold the device for as long as it takes.
    os._exit(code)


def build(torch, name):
    nn = torch.nn
    width, layers, heads, context, batch = MODELS[name]

    class Model(nn.Module):
        def __init__(self):
            super().__init__()
            self.token, self.place = nn.Embedding(256, width), nn.Embedding(context, width)
            layer = nn.TransformerEncoderLayer(width, heads, 4 * width, dropout=0.0, batch_first=True, norm_first=True)
            self.body = nn.TransformerEncoder(layer, layers, enable_nested_tensor=False)
            self.head = nn.Linear(width, 256)

        def forward(self, x, y):
            n = x.shape[1]
            mask = torch.triu(torch.full((n, n), float("-inf"), device=x.device), diagonal=1)
            h = self.body(self.token(x) + self.place(torch.arange(n, device=x.device)), mask=mask)
            return nn.functional.cross_entropy(self.head(h).flatten(0, 1), y.flatten()).unsqueeze(0)

    return Model(), context, batch


def digest(model):
    h = hashlib.sha256()
    for name, v in sorted(model.state_dict().items()):
        # Read from memory, since the rehearsal's CPU image has no numpy and a list of every byte would hold the device for seconds.
        v = v.detach().cpu().contiguous()
        h.update(name.encode() + ctypes.string_at(v.data_ptr(), v.numel() * v.element_size()))
    return h.hexdigest()


def main():
    if CKPT not in ("off", "interval", "term") or (CKPT != "off" and EVERY < 1):
        raise SystemExit(f"train: CKPT={CKPT!r} CKPT_EVERY={EVERY} is not a mode of this job")
    report = Report()
    report("start", at=BEGAN, node=NODE, ckpt=CKPT, every=EVERY, steps=STEPS, offset=report.offset, rtt=report.rtt)
    import torch
    cuda = torch.cuda.is_available()
    if os.environ.get("NEED_CUDA") == "1" and not cuda:
        leave(report, 3, "failed", why="no CUDA device")
    device = torch.device("cuda" if cuda else "cpu")
    if not cuda:
        torch.set_num_threads(1)
    torch.manual_seed(0)
    model, context, batch = build(torch, os.environ.get("MODEL", "small"))
    model.to(device)
    cards = max(1, torch.cuda.device_count()) if cuda else 1
    net = torch.nn.DataParallel(model) if cards > 1 else model
    adam = torch.optim.AdamW(model.parameters(), lr=3e-4)
    data = torch.Generator().manual_seed(1)
    step = saved = 0

    def stop_if_told():
        if STOP:
            report("sigterm", at=STOP[0], step=step)
            if CKPT == "term" and step > saved:
                save("term")
            leave(report, 143, "stopped", step=step, saved=saved)

    def save(why):
        nonlocal saved
        began, buf = time.time(), io.BytesIO()
        torch.save({"step": step, "model": model.state_dict(), "adam": adam.state_dict(), "data": data.get_state()}, buf)
        body = buf.getvalue()
        call("PUT", f"/ckpt/{CELL}/{JOB}/{step}", body, {"X-Sha256": hashlib.sha256(body).hexdigest()})
        saved = step
        report("save", step=step, seconds=time.time() - began, bytes=len(body), why=why)

    if CKPT != "off":
        began = time.time()
        try:
            body, headers = call("GET", f"/ckpt/{CELL}/{JOB}/latest")
        except urllib.error.HTTPError as e:
            # Only "none saved" may start from zero; any other answer would turn a broken store into lost work.
            if e.code != 404:
                raise
        else:
            if hashlib.sha256(body).hexdigest() != headers["X-Sha256"]:
                raise SystemExit("train: the checkpoint arrived damaged")
            state = torch.load(io.BytesIO(body), map_location=device, weights_only=True)
            model.load_state_dict(state["model"])
            adam.load_state_dict(state["adam"])
            data.set_state(state["data"].cpu())
            step = saved = state["step"]
            report("restore", step=step, seconds=time.time() - began, bytes=len(body))
    report("ready", step=step, device=torch.cuda.get_device_name(0) if cuda else "cpu", cards=cards, torch=torch.__version__)
    if os.environ.get("WAIT_GO") == "1":
        # The borrowers of a cell start together, so that their progress is comparable when the owner comes.
        while not json.loads(call("GET", f"/go/{CELL}")[0])["go"]:
            stop_if_told()
            time.sleep(0.1)
    stop_if_told()

    while step < STEPS:
        began = time.time()
        # A walk of small jumps, which a model can learn and which the generator's state alone decides.
        jumps = torch.randint(-3, 4, (batch * cards, context + 1), generator=data)
        text = (jumps.cumsum(1) % 256).to(device)
        adam.zero_grad(set_to_none=True)
        loss = net(text[:, :-1], text[:, 1:]).mean()
        loss.backward()
        adam.step()
        # Reading the loss does not wait for the optimiser's last kernels, so the device is waited for as well.
        value = float(loss)
        if cuda:
            torch.cuda.synchronize()
        step += 1
        end = time.time()
        report("step", at=end, step=step, dur=end - began, saved=saved, loss=round(value, 4))
        stop_if_told()
        if CKPT != "off" and step % EVERY == 0 and step < STEPS:
            save("interval")
            stop_if_told()
    leave(report, 0, "done", step=step, digest=digest(model))


if __name__ == "__main__":
    main()
