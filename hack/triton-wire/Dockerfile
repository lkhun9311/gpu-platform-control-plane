# The capture image: Triton 2.74.0's own files on a plain Ubuntu 24.04, with no GPU library it does not link.
# rootfs/ holds the paths layers.txt names, taken from the pinned image's layers by build-image.sh.
# The pinned image keeps its web stack in a 5 GB layer this build does not fetch, so that stack comes from PyPI.
# fastapi is the version the frontend's own requirements.txt pins, and the rest is what pip resolves.
# pip-freeze.txt in the capture records every version that ran.
FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-pip libpython3.12 libxml2 \
      libgomp1 libre2-10 libb64-0d libnuma1 libarchive13t64 libcurl4t64 ca-certificates && rm -rf /var/lib/apt/lists/*
COPY rootfs/ /
# libtritonserver.so links the CUDA runtime, which no fetched layer holds, so the same library comes from NVIDIA's wheel.
# Nothing calls into it on a host without a GPU.
RUN pip3 install --break-system-packages --no-cache-dir "fastapi==0.136.3" "starlette>=1.3.1,<2" uvicorn pydantic \
      partial-json-parser transformers jinja2 anyio httpcore jiter sniffio typing_extensions tqdm certifi idna h11 \
      nvidia-cuda-runtime
# Only the tokenizer's files are fetched, at a pinned revision: the frontend needs a chat template to serve chat.
RUN HF_HOME=/tmp/hf python3 -c "from transformers import AutoTokenizer; AutoTokenizer.from_pretrained('Qwen/Qwen2.5-3B-Instruct', revision='aa8e72537993ba99e69dfaafa59ed015b17504d1').save_pretrained('/opt/tokenizer')" \
      && rm -rf /tmp/hf && chmod -R a+rX /opt/tokenizer
ENV HF_HUB_OFFLINE=1 PYTHONDONTWRITEBYTECODE=1
RUN echo "$(python3 -c 'import nvidia, os; print(os.path.dirname(nvidia.__path__[0]))')" > /tmp/sp \
      && find "$(cat /tmp/sp)/nvidia" -name 'libcudart.so.13*' -exec ln -sf {} /usr/lib/x86_64-linux-gnu/ \; \
      && ls -l /usr/lib/x86_64-linux-gnu/libcudart.so.13 && ldconfig
WORKDIR /opt/tritonserver
ENTRYPOINT ["python3", "/opt/tritonserver/python/openai/openai_frontend/main.py"]
