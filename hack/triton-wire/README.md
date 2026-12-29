# Capturing what Triton's OpenAI frontend sends

These files record the frontend's responses byte for byte, for the gateway's replay tests in `internal/gateway/triton_wire_test.go`.
The design is `docs/superpowers/specs/2026-12-29-triton-wire-fixture-design.md`.

| File | What it does |
|---|---|
| `build-image.sh` | fetches five layers of the pinned Triton image, checks each against the pinned manifest and its digest, and builds `triton-wire-capture:2.74.0` |
| `Dockerfile` | Ubuntu 24.04 with Triton's own files from those layers and the web stack from PyPI |
| `model/` | the CPU stand-in engine: a Python-backend model that streams six fixed pieces |
| `capture.py` | sends each scenario over a TCP socket and keeps every `recv` as it came |
| `capture.sh` | starts the frontend, records its identity, runs `capture.py` and writes `SHA256SUMS` |

```
hack/triton-wire/build-image.sh <work directory>
hack/triton-wire/capture.sh internal/gateway/testdata/triton-wire/2.74.0
```

The work directory needs about 2 GB, and the build downloads 0.8 GB of layers.
`CPUSET=16-31` keeps the container on those CPUs, for a shared host.
The output directory must be empty: a new capture replaces the old one whole.

## What is real and what is not

The frontend's code, the Triton core, the Python backend and the `tritonserver` wheel are the pinned image's own files.
`fastapi` is the version the frontend's `requirements.txt` pins, and the rest of the web stack is what PyPI resolved; `identity.txt` lists every version.
The engine is a stand-in, so the texts and the token counts in a capture are not a model's.
The vLLM backend was not run.
