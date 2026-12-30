"""A CPU stand-in engine for capturing what Triton's OpenAI frontend puts on the wire.

The frontend and the Triton core are the real ones, and this model only gives them something to stream.
It answers a fixed list of pieces, one response per piece, so a capture is the same on every run.
It counts one output token per piece and one input token per whitespace-separated word of the prompt.
Those counts are this file's, not a tokenizer's, and nothing may quote them as an engine's figures.

A marker in the prompt selects a failure, because a capture needs each failure on demand:
- WIRE-FAIL-FIRST returns an error instead of the first response;
- WIRE-FAIL-MID returns an error after three pieces;
- WIRE-SLOW waits one second between pieces, so the server can be killed in the middle of the stream.
"""

import threading
import time

import numpy as np
import triton_python_backend_utils as pb_utils

PIECES = ["Triton", " answers", " in", " small", " pieces", "."]


def _scalar(request, name, default):
    tensor = pb_utils.get_input_tensor_by_name(request, name)
    if tensor is None:
        return default
    value = tensor.as_numpy().reshape(-1)[0]
    return value.decode() if isinstance(value, bytes) else value


class TritonPythonModel:
    def initialize(self, args):
        self.lock = threading.Lock()
        self.idle = threading.Condition(self.lock)
        self.inflight = 0

    def execute(self, requests):
        for request in requests:
            # The sender and the inputs are read before execute returns.
            # The Python backend promises nothing about the request object after that.
            sender = request.get_response_sender()
            try:
                job = {
                    "prompt": _scalar(request, "text_input", ""),
                    "max_tokens": int(_scalar(request, "max_tokens", len(PIECES))),
                    "stream": bool(_scalar(request, "stream", False)),
                    "want_in": bool(_scalar(request, "return_num_input_tokens", False)),
                    "want_out": bool(_scalar(request, "return_num_output_tokens", False)),
                }
            except Exception as e:  # noqa: BLE001 - the error goes back to the client.
                self._fail(sender, str(e))
                continue
            with self.lock:
                self.inflight += 1
            threading.Thread(target=self._serve, args=(sender, job), daemon=True).start()
        return None

    @staticmethod
    def _fail(sender, message):
        sender.send(
            pb_utils.InferenceResponse(error=pb_utils.TritonError(message)),
            flags=pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL,
        )

    def _serve(self, sender, job):
        try:
            prompt = job["prompt"]
            if "WIRE-FAIL-FIRST" in prompt:
                self._fail(sender, "stand-in engine failed before its first piece")
                return
            delay = 1.0 if "WIRE-SLOW" in prompt else 0.02
            pieces = PIECES[: max(1, job["max_tokens"])]
            if not job["stream"]:
                # The frontend takes one response for a request that does not stream, so the pieces go out as one.
                out = [pb_utils.Tensor("text_output", np.array(["".join(pieces).encode()], dtype=np.object_))]
                if job["want_in"]:
                    out.append(pb_utils.Tensor("num_input_tokens", np.array([len(prompt.split())], dtype=np.uint32)))
                if job["want_out"]:
                    out.append(pb_utils.Tensor("num_output_tokens", np.array([len(pieces)], dtype=np.uint32)))
                sender.send(
                    pb_utils.InferenceResponse(output_tensors=out), flags=pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL
                )
                return
            for i, piece in enumerate(pieces):
                if sender.is_cancelled():
                    sender.send(flags=pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL)
                    return
                if "WIRE-FAIL-MID" in prompt and i == 3:
                    self._fail(sender, "stand-in engine failed after three pieces")
                    return
                time.sleep(delay)
                out = [pb_utils.Tensor("text_output", np.array([piece.encode()], dtype=np.object_))]
                if job["want_in"]:
                    out.append(pb_utils.Tensor("num_input_tokens", np.array([len(prompt.split())], dtype=np.uint32)))
                if job["want_out"]:
                    out.append(pb_utils.Tensor("num_output_tokens", np.array([1], dtype=np.uint32)))
                final = pb_utils.TRITONSERVER_RESPONSE_COMPLETE_FINAL if i == len(pieces) - 1 else 0
                sender.send(pb_utils.InferenceResponse(output_tensors=out), flags=final)
        except Exception as e:  # noqa: BLE001 - the error goes back to the client.
            self._fail(sender, str(e))
        finally:
            with self.lock:
                self.inflight -= 1
                self.idle.notify_all()

    def finalize(self):
        # Requests still in flight finish first, as the vLLM backend waits for its own before it shuts down.
        with self.lock:
            while self.inflight > 0:
                self.idle.wait(timeout=1)
