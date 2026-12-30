# Capturing vLLM's running token counts

These files record what vLLM's OpenAI server sends when a request asks for a token count on every chunk.
The gateway's replay tests in `internal/gateway/vllm_wire_test.go` read them.
The gateway asks for running counts only from an engine that such a capture covers.

| File | What it does |
|---|---|
| `capture.py` | sends each scenario over a TCP socket and keeps every `recv` as it came, with the socket code of `hack/triton-wire/capture.py` |
| `capture.sh` | starts the server, records its identity, runs `capture.py` and writes `SHA256SUMS` |

```
MODEL_DIR=<directory of a small chat model> hack/vllm-wire/capture.sh internal/gateway/testdata/vllm-wire/0.27.1-cpu
```

Nothing is downloaded, so the image and the model must already be on the machine.
The output directory must be empty: a new capture replaces the old one whole.

## What is real and what is not

The server is vLLM's own v0.27.1 CPU build with a real small model, so the bytes, the framing and the counts are vLLM's.
The engine the platform pins is the GPU build of the same release, and it was not run here.
`identity.txt` holds the checksums of the four source files that decide what a usage field looks like, to compare with the release tag.
