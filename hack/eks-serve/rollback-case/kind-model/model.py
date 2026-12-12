"""A CPU stand-in for one revision of the model, served by the pinned Triton image's Python backend.

Each version directory holds this file and a revision.json, {"revision": "good" | "bad", "load_delay_s": N}.
The good revision copies the code its prompt asks for; the bad one answers a scrambled code of the same shape, so the
canary grades the two exactly as it grades the real checkpoint and its permuted copy.

It mirrors the vLLM backend of the same image (backends/vllm/model.py) where the rollback study depends on it:
- it is decoupled and streams one response per chunk, so the OpenAI frontend sees a stream, not one reply;
- execute hands every request to its own worker and returns at once, as the vLLM backend hands each to its event loop;
- finalize waits for the requests still in flight, as the vLLM backend's _run_llm_engine does before it shuts down.
initialize sleeps load_delay_s to stand in for loading weights, and every lifecycle event is appended to EVENTS_FILE, so
a test can tell whether a rollback initialised version 1 a second time.
"""

import json
import os
import threading
import time

import numpy as np
import triton_python_backend_utils as pb_utils

EVENTS_FILE = os.environ.get("ROLLBACK_EVENTS_FILE", "/events/events.jsonl")
LETTERS = "ABCDEFGHJKLMNPQRSTUVWXYZ"
DIGITS = "23456789"


def _scramble(code):
    # The same rule as canary.scramble; the backend cannot import from outside its version directory.
    out = []
    for ch in code:
        for alphabet, step in ((LETTERS, 7), (DIGITS, 3)):
            if ch in alphabet:
                out.append(alphabet[(alphabet.index(ch) + step) % len(alphabet)])
                break
        else:
            out.append(ch)
    return "".join(out)


def _code_of(prompt):
    marker = "\nCode: "
    if marker not in prompt:
        return ""
    start = prompt.index(marker) + len(marker)
    end = prompt.find("\n", start)
    return prompt[start:] if end < 0 else prompt[start:end]


class TritonPythonModel:
    def initialize(self, args):
        self.version = args["model_version"]
        vdir = os.path.join(args["model_repository"], self.version)
        with open(os.path.join(vdir, "revision.json")) as f:
            rev = json.load(f)
        self.revision = rev["revision"]
        self.chunk_delay_s = float(rev.get("chunk_delay_s", 0.05))
        self.inflight = 0
        self.lock = threading.Lock()
        self.idle = threading.Condition(self.lock)
        self._event("initialize_start")
        time.sleep(float(rev.get("load_delay_s", 0)))
        self._event("initialize_end")

    def _event(self, name, **extra):
        rec = {"t": time.time(), "event": name, "version": self.version, "revision": self.revision, "pid": os.getpid()}
        rec.update(extra)
        os.makedirs(os.path.dirname(EVENTS_FILE), exist_ok=True)
        with open(EVENTS_FILE, "a") as f:
            f.write(json.dumps(rec) + "\n")

    def execute(self, requests):
        for request in requests:
            # The sender and the prompt are taken before execute returns, because the Python backend's guide hands a
            # worker thread the request's data and its sender, and promises nothing about the request object after
            # that return.
            # Upstream's vLLM backend reads its request later, on its event loop, so this is the stricter of the two,
            # and it changes nothing the rollback gates read.
            sender = request.get_response_sender()
            try:
                prompt = pb_utils.get_input_tensor_by_name(request, "text_input").as_numpy().reshape(-1)[0]
                if isinstance(prompt, bytes):
                    prompt = prompt.decode()
            except Exception as e:  # noqa: BLE001 - the error goes back to the client, as in _serve.
                self._fail(sender, e)
                continue
            with self.lock:
                self.inflight += 1
            threading.Thread(target=self._serve, args=(sender, prompt), daemon=True).start()
        return None

    def _fail(self, sender, e):
        self._event("error", error=str(e))
        sender.send(pb_utils.InferenceResponse(error=pb_utils.TritonError(str(e))),
                    flags=pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL)

    def _serve(self, sender, prompt):
        try:
            code = _code_of(prompt)
            answer = " " + (code if self.revision == "good" else _scramble(code))
            # The answer goes out in chunks of four characters with a delay between them, so a stream is in flight
            # long enough for an unload to land in the middle of it.
            chunks = [answer[i:i + 4] for i in range(0, len(answer), 4)] or [""]
            for i, chunk in enumerate(chunks):
                if sender.is_cancelled():
                    self._event("cancelled")
                    sender.send(flags=pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL)
                    return
                time.sleep(self.chunk_delay_s)
                out = pb_utils.Tensor("text_output", np.array([chunk.encode()], dtype=np.object_))
                final = pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL if i == len(chunks) - 1 else 0
                sender.send(pb_utils.InferenceResponse(output_tensors=[out]), flags=final)
        except Exception as e:  # noqa: BLE001 - the error goes back to the client, which is what a backend does.
            self._fail(sender, e)
        finally:
            with self.lock:
                self.inflight -= 1
                self.idle.notify_all()

    def finalize(self):
        with self.lock:
            self._event("finalize_start", inflight=self.inflight)
            while self.inflight > 0:
                self.idle.wait(timeout=1)
        self._event("finalize_end")
