# A wire fixture of Triton's OpenAI frontend that the gateway replays

Issue #967, the open part: an executable protocol fixture captured from the frontend itself.

## Question

Does the gateway read what Triton's OpenAI frontend really sends: the status, the first content, the usage, the end of a stream and a stream that is cut?
Every gateway test so far answers like vLLM, from frames written by hand.

## What exists

- The API, the admission refusals and the golden samples of the Triton runtime are on dev (`internal/controller/inference_triton_contract_test.go`).
- The gateway already keeps a priority away from a Triton engine, because the frontend refuses unknown fields.
- The GPU sessions of 2026-12-08 and 2026-12-09 kept benchmark summaries and engine logs, and no response bytes.
- The rollback study ran the real image on CPU, and kept gate verdicts, not response bytes.
- Images named `tritonstub` are hand-written servers and count for nothing here.

So no raw recorded response of the real frontend is in the repository.

## Decision

Capture on CPU from the frontend's own code and the Triton core, and commit the bytes.

| Piece | Where it comes from |
|---|---|
| Frontend (`python/openai/openai_frontend`), Triton core, Python backend, `tritonserver` wheel, `openai`, `httpx`, `numpy` | five layers of the pinned image `nvcr.io/nvidia/tritonserver@sha256:3f35350e…ad7b` (26.10, Triton 2.74.0), each checked against its digest |
| `fastapi` | PyPI, at the version the frontend's own `requirements.txt` pins |
| `starlette`, `uvicorn`, `pydantic`, `transformers` and the rest | PyPI, as resolved on the capture day, recorded by `pip freeze` |
| CUDA runtime library the core links | NVIDIA's PyPI wheel, never called on a host without a GPU |
| Engine | a Python-backend stand-in that streams six fixed pieces and reports token counts of its own |

The whole image is 11.6 GB compressed, over this round's 3 GB download limit, and the five layers are 0.8 GB.
`hack/triton-wire/capture.py` writes each request to a TCP socket and keeps every `recv` as one segment with its arrival time.
Nothing parses the response, so chunk sizes, CRLF and LF, `[DONE]`, the usage chunk, error bodies and a cut stream stay as sent.
A file holds segments as JSON strings, and the capture refuses a segment that does not round-trip to the same bytes.
`SHA256SUMS` covers every file, and the gateway test refuses a fixture whose sums differ.

The gateway test replays a file from a plain TCP listener, segment by segment, behind the real handler with a usage ledger.
It asserts the status, the first content, the metered usage, the completion and the cut stream.
It also asserts that the request the gateway sends upstream has no field beyond those of a captured request the frontend accepted.

## Rejected

| Alternative | Why not |
|---|---|
| Pull the whole image | 11.6 GB compressed on a disk that is 96% full, against the limit |
| Hand-write frames from the frontend's source | that is what a stub is; a reading of the code is not a capture |
| Run the frontend against a fake `tritonserver` module | the core's response objects and errors would be imagined |
| The real vLLM backend on CPU | it sits in the 5 GB layer with PyTorch |
| Replay through `httptest` with a handler that writes the body | Go would re-frame the chunks, so the cut and the framing would be Go's |

## Failure cases the fixture holds

A request field the frontend refuses (422), an unknown model (400), an unsupported option (400), an engine error on a JSON request (500), an engine error before the first piece of a stream, an engine error in the middle of a stream, and the server killed in the middle of a stream.

## What would refute the claim

- A replay passes although the gateway mishandles the same bytes from a live frontend: the listener or the test changed the bytes.
  The checksum guard and the raw listener are there against it.
- The pinned image's own `starlette` or `uvicorn` frames a response differently from the versions captured here.
- The vLLM backend sends something the stand-in does not, such as different outputs on an error.

## Tests

Each new spec is seen red first, for a reason in its assertion.
A difference from vLLM that the gateway handles wrongly gets a regression spec, the fix, and one mutation seen caught.
Mutations for the guards: change one byte of a fixture file (checksum guard), drop the usage request (metering), judge a cut stream complete (outcome).

## Limits

- The engine is a stand-in, so the texts and the token counts are not a model's, and the vLLM backend's own outputs are not captured.
- The web stack is not the image's own, as the table says.
- One Triton version, one tokenizer, HTTP/1.1, no tool calls, no logprobs, no embeddings.
- Timing between segments is the stand-in's, and the replay does not keep it.
