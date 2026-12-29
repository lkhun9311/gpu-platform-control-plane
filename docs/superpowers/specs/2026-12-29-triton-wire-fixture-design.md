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

## What the review of this design added

| Finding | Verdict |
|---|---|
| a replay that answers with usage whatever was asked cannot catch a gateway that stops asking | true: the replay now answers by the request it gets, with the capture taken with `include_usage` or the one taken without |
| the capture without usage is a request the gateway never sends | true: it is what the replay answers a gateway that did not ask, and the caller's side of the strip is checked against the capture with usage |
| `/v1/completions` is not a path of the gateway | true: that scenario was dropped, and the model list, which the gateway does read, was added |
| the 422 for `priority` is a request the gateway never sends to Triton | true: a second 422 was captured for a field the gateway does pass on, and the `priority` one is kept as the evidence for why the gateway removes it |
| a kill does not prove the capture is a cut stream | true: each scenario names how it must end and the capture refuses another end |
| the layers were not shown to belong to the pinned image | true: the build fetches the manifest by its digest and refuses a layer that is not in it, and writes the record into the image |
| a reused output directory mixes captures | true: the capture refuses a directory that is not empty |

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

## Result

Thirteen exchanges are recorded and seventeen specs read them, and the gateway needed no change.
Ten exchanges are replayed through the gateway, each to the request that drew it: the upstream request must be the captured one but for the model's name.
The capture without usage is what the replay answers a gateway that did not ask for usage, so no passing spec selects it.
The refusal of `priority` and the model list are read directly, and the unknown model's 400 is replayed to an ordinary request, because the gateway refuses a model it does not route by itself.
A review of the diff added the request comparison, an upper bound on the first content, a check of every checksum and a check of each body's framing by Go's own reader.
What differs from vLLM, and what the gateway does with it:

| Triton's frontend | The gateway |
|---|---|
| `text/event-stream; charset=utf-8` | read as an event stream |
| every chunk has `"usage":null`, and the usage chunk has `"choices":[]` | metered from the usage chunk, which is kept from a caller that did not ask |
| the last piece of text is in the event that carries `finish_reason` | counted as content |
| `finish_reason` is `stop` when `max_tokens` ended the answer | recorded as completed; only the engine's count shows it was short |
| errors are FastAPI's `{"detail": …}` | passed on unchanged, recorded as failed |
| an engine failure under a stream sends no error event: the connection is dropped after the 200 | recorded as cut short, never as complete or as an engine error |
| the model list has no `root` and no `revision` | read as a name without an artifact |

Six mutations were run and each turned a spec red: no checksum comparison, no usage request, no strip, an empty content read as content, the media type compared as a whole string, and a cut recorded as completed.

## Limits

- The engine is a stand-in, so the texts and the token counts are not a model's, and the vLLM backend's own outputs are not captured.
- The web stack is not the image's own, as the table says.
- One Triton version, one tokenizer, HTTP/1.1, no tool calls, no logprobs, no embeddings.
- Timing between segments is the stand-in's, and the replay does not keep it.
