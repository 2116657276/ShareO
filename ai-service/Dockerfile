FROM ghcr.io/astral-sh/uv@sha256:e5b65587bce7de595f299855d7385fe7fca39b8a74baa261ba1b7147afa78e58 AS builder

ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG ALL_PROXY
ARG NO_PROXY

ENV UV_LINK_MODE=copy \
    UV_COMPILE_BYTECODE=1 \
    UV_PYTHON_PREFERENCE=only-managed \
    UV_PYTHON_INSTALL_DIR=/opt/uv/python

WORKDIR /app
COPY pyproject.toml uv.lock ./
RUN export HTTP_PROXY="$HTTP_PROXY" HTTPS_PROXY="$HTTPS_PROXY" ALL_PROXY="$ALL_PROXY" NO_PROXY="$NO_PROXY" \
    && uv sync --locked --no-dev --no-install-project --no-cache \
    && rm -rf /root/.cache/uv \
    && find /opt/uv/python -maxdepth 4 -type d \( -name test -o -name tests -o -name idlelib -o -name tkinter -o -name turtledemo -o -name ensurepip -o -name include \) -exec rm -rf {} + \
    && find /opt/uv/python -name '*.a' -delete \
    && find /app/.venv -type d -name tests -exec rm -rf {} +

FROM debian:bookworm-slim AS runtime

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

COPY --from=builder /opt/uv/python /opt/uv/python
COPY --from=builder /app/.venv /app/.venv
COPY app ./app

USER 10001:10001
EXPOSE 8000
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000", "--workers", "1"]
