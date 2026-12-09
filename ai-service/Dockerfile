FROM ghcr.io/astral-sh/uv@sha256:e5b65587bce7de595f299855d7385fe7fca39b8a74baa261ba1b7147afa78e58 AS uv

FROM python:3.12-slim-bookworm AS builder

ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG ALL_PROXY
ARG NO_PROXY

ENV UV_LINK_MODE=copy \
    UV_COMPILE_BYTECODE=1 \
    UV_PYTHON_PREFERENCE=only-system \
    UV_PYTHON_DOWNLOADS=never

COPY --from=uv /usr/local/bin/uv /usr/local/bin/uv

WORKDIR /app
COPY pyproject.toml uv.lock ./
RUN export HTTP_PROXY="$HTTP_PROXY" HTTPS_PROXY="$HTTPS_PROXY" ALL_PROXY="$ALL_PROXY" NO_PROXY="$NO_PROXY" \
    && uv sync --locked --no-dev --no-install-project --no-cache \
    && rm -rf /root/.cache/uv \
    && find /app/.venv -type d \( -name tests -o -name test -o -name testing \) -exec rm -rf {} + \
    && rm -rf \
        /app/.venv/lib/python3.12/site-packages/hf_xet \
        /app/.venv/lib/python3.12/site-packages/hf_xet-*.dist-info \
        /app/.venv/lib/python3.12/site-packages/numpy/f2py \
        /app/.venv/lib/python3.12/site-packages/onnxruntime/quantization \
        /app/.venv/lib/python3.12/site-packages/onnxruntime/tools \
        /app/.venv/lib/python3.12/site-packages/onnxruntime/datasets \
    && find /app/.venv -type f \( -name '*.c' -o -name '*.h' -o -name '*.pxd' -o -name '*.pyi' -o -name '*.a' \) -delete

FROM python:3.12-slim-bookworm AS runtime

ENV PATH="/app/.venv/bin:$PATH" \
    PYTHONUNBUFFERED=1

WORKDIR /app
RUN apt-get update \
    && apt-get install -y --no-install-recommends libgomp1 \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 shareo \
    && useradd --uid 10001 --gid 10001 --create-home shareo \
    && install -d -o shareo -g shareo /models

COPY --from=builder /app/.venv /app/.venv
COPY app ./app

USER 10001:10001
EXPOSE 8000
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000", "--workers", "1"]
