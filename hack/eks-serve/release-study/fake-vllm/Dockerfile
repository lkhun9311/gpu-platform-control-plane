# The rehearsal's stand-in engine; see fake_vllm.py.
# The COPY layer matters: kind cannot load an image that is only its base, whose saved attestation it cannot find.
FROM python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
COPY fake_vllm.py /fake_vllm.py
ENTRYPOINT ["python3", "-I", "/fake_vllm.py"]
