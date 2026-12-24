# syntax=docker/dockerfile:1

# ---- Stage 1: build the static Go launcher ---------------------------------
FROM golang:1.25-alpine AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/calibre-launcher .

# ---- Stage 2: runtime ------------------------------------------------------
FROM python:3.12-slim

ARG TARGETARCH
ARG CALIBREWEB_VERSION=0.6.28
ARG KEPUBIFY_VERSION=v4.0.4

ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    CALIBRE_DBPATH=/tmp/config \
    CACHE_DIRECTORY=/tmp/cache

# ca-certificates: outbound TLS (SMTP STARTTLS/SMTPS, metadata lookups)
# libmagic1: python-magic (file type detection)
# libmagickwand: Wand (cover image processing)
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates libmagic1 libmagickwand-7.q16-10 \
 && rm -rf /var/lib/apt/lists/*

# [kobo] adds jsonschema, required for Kobo Sync token handling.
RUN pip install --no-cache-dir "calibreweb[kobo]==${CALIBREWEB_VERSION}"

# GCS FUSE rejects metadata updates from shutil.copystat during uploads.
COPY sitecustomize.py /usr/local/lib/python3.12/site-packages/sitecustomize.py

RUN set -eux; \
    arch="${TARGETARCH:-$(dpkg --print-architecture)}"; \
    case "$arch" in \
      amd64) asset="kepubify-linux-64bit" ;; \
      arm64) asset="kepubify-linux-arm64" ;; \
      *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
    esac; \
    python3 -c "import sys, urllib.request; urllib.request.urlretrieve(sys.argv[1], '/usr/local/bin/kepubify')" \
      "https://github.com/pgaskin/kepubify/releases/download/${KEPUBIFY_VERSION}/${asset}"; \
    chmod +x /usr/local/bin/kepubify; \
    kepubify --version

COPY --from=go-build /out/calibre-launcher /usr/local/bin/calibre-launcher

RUN useradd --create-home --uid 1000 --shell /usr/sbin/nologin appuser
USER appuser

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/calibre-launcher"]
