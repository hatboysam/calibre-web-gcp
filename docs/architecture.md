# Architecture & Design

This document explains how the deployment works and why it is safe for SQLite plus cheap enough to scale to zero. You don't need any of this to use the project.

## Components

```text
calibre-web-gcp/
├── infra/
│   ├── main.tf                     # GCS bucket, Artifact Registry, service account, Cloud Run Gen2, optional domain mapping
│   └── terraform.tfvars.example
├── container/
│   ├── Dockerfile                  # Go launcher + Calibre-Web + kepubify
│   ├── go.mod / go.sum
│   ├── main.go                     # Cold-start staging, reverse proxy, safe SQLite flushes
│   └── main_test.go
├── docs/
│   ├── architecture.md
│   └── operations.md
├── Makefile
└── README.md
```

## Request path and storage

```text
Browser / KOReader / Kobo
            │ HTTPS
            ▼
┌──────────────────────────────────────────────────────────────┐
│ Cloud Run Gen2 (min=0, max=1, 1 vCPU, 512 MiB, cpu_idle=false)│
│  calibre-launcher (Go, listens on :$PORT)                     │
│   ├─ cold start: copy gs://…/db/{metadata,app}.db → /tmp      │
│   ├─ reverse proxy → 127.0.0.1:8083, maps X-Forwarded-Proto   │
│   │  to X-Scheme and sets X-Forwarded-Host                    │
│   ├─ /healthz readiness probe                                 │
│   ├─ every 30s (if changed): VACUUM INTO → integrity_check    │
│   │  → write snapshot back to GCS                             │
│   └─ on SIGTERM: stop cps, final DB flush                     │
│                                                               │
│  Calibre-Web (`cps`) on 127.0.0.1:8083                        │
│   ├─ metadata.db  → /tmp/db/metadata.db    (local tmpfs)      │
│   ├─ app.db       → /tmp/config/app.db     (local tmpfs)      │
│   └─ book files   → /mnt/gcs/books/        (GCS FUSE)         │
└──────────────────────────────────────────────────────────────┘
                         │ native GCS FUSE mount
                         ▼
┌──────────────────────────────────────────────────────────────┐
│ gs://<name_prefix>-calibre-cloud                             │
│  ├─ db/metadata.db, db/app.db       (365-day versions, 60d SD)│
│  ├─ books/Author/Title (id)/…                                 │
│  └─ highlights/                                               │
└──────────────────────────────────────────────────────────────┘
```

## Why this design works reliably

1. **No SQLite over GCS FUSE.** Calibre-Web's Split Library setting keeps `metadata.db` and `app.db` in container-local `/tmp` while book files and covers are read/written directly on `/mnt/gcs/books/`.
2. **Single writer guaranteed.** `max_instance_count = 1` ensures two Cloud Run containers can never modify `metadata.db` or `app.db` concurrently.
3. **Atomic, corruption-free database persistence.** The launcher never copies a live SQLite file. It uses SQLite `VACUUM INTO` (via pure-Go `modernc.org/sqlite`) to create a transactionally consistent snapshot, checks it with `PRAGMA integrity_check`, and writes that snapshot to `/mnt/gcs/db/`. GCS object writes are atomic, and every save becomes a new versioned object because bucket versioning is enabled.
4. **Background flushes keep running.** `cpu_idle = false` (`--no-cpu-throttling`) stops Cloud Run from freezing the 30-second flusher (or optional Send-to-Kindle background threads) between HTTP requests, while still scaling to zero after inactivity.

## GCS bucket layout

| Path | Contents |
|---|---|
| `db/metadata.db` | Calibre catalog database |
| `db/app.db` | Calibre-Web users, shelves, settings, Kobo tokens, preferences |
| `books/` | Book files in Calibre folders: `Author/Title (id)/*.epub`, `cover.jpg`, `.opf`, etc. |
| `highlights/` | Optional `My Clippings.txt` and `koreader/` note exports |

Bucket protections:

- Uniform bucket-level access and public access prevention enforced.
- Object versioning enabled; noncurrent versions are deleted after 365 days and when at least 5 newer versions exist.
- 60-day Soft Delete retention (`retention_duration_seconds = 5184000`), which cannot be bypassed early.
- Runtime service account has only `roles/storage.objectUser` on this bucket.

## Cost estimate

Assuming a `< 10 GB` library, ~1–2 active hours/month, and an Always Free eligible region (`us-central1`, `us-west1`, or `us-east1`):

| Resource | Monthly usage | GCP Always Free | Est. cost |
|---|---|---|---|
| GCS Standard storage | ~10 GB + ~1–2 GB version history | 5 GB | ~$0.10–$0.15 |
| Cloud Run Gen2 (`min=0, max=1`, 1 vCPU / 512 MiB, `cpu_idle=false`) | ~1–2 hrs active | 180k vCPU-s / 360k GiB-s | $0.00 |
| Artifact Registry | 1 slim image | 0.5 GB | $0.00 |
| GCS internet egress | downloads < 1 GB/mo | 1 GB/mo | $0.00 |
| **Total** | | | **~$0.10–$0.15 / mo** |

Artifact Registry cleanup policies delete untagged manifests after 1 day and keep only the 2 most recent versions to stay inside the free tier.

## Container image

- **Stage 1 (`golang:1.25-alpine`)**: builds a static `calibre-launcher` binary (`CGO_ENABLED=0`, stdlib + `modernc.org/sqlite`).
- **Stage 2 (`python:3.12-slim`)**:
  - Installs minimal runtime packages: `ca-certificates`, `libmagic1`, `libmagickwand-7.q16-10`.
  - Installs `calibreweb[kobo]==0.6.28`.
  - Downloads pinned `kepubify v4.0.4` (amd64/arm64 selected by `TARGETARCH`).
  - Runs as non-root `appuser` (UID 1000).

## Implementation notes

- **Calibre-Web CLI port quirk:** the `cps` CLI has no port flag (`-o` is the logfile path, `-p` is the settings DB). `cps` reads its port from `app.db` (default `8083`) or `CALIBRE_PORT` when that database is first created. The launcher runs `cps -i 127.0.0.1 -p /tmp/config/app.db` with `CALIBRE_PORT`, `CALIBRE_DBPATH`, and `CACHE_DIRECTORY` set. The internal server port must stay `8083`.
- **Kobo Sync dependency:** base `calibreweb` does not install `jsonschema`, which Kobo Sync's token service imports. Installing the `[kobo]` extra adds it so Kobo Sync works out of the box.
- **Provider version:** `hashicorp/google ~> 7.0` is required because `mount_options` on Cloud Run's GCS volume was added after provider 6.x.
- **Empty bucket bootstrap:** on cold start the launcher creates `/mnt/gcs/books`. With GCS FUSE `implicit-dirs=true`, an empty directory prefix is not visible in a brand-new bucket, and Calibre-Web rejects a non-existent split-library path.
- **GCS FUSE upload metadata workaround:** Calibre-Web moves uploaded files from `/tmp` to the split library with `shutil.move`. Across filesystems Python uses `copy2`, which calls `copystat` and tries to set mtime/chmod on the newly written GCS object. GCS FUSE can reject that with `EPERM`/`EACCES`, which made Calibre-Web record a book path without the ` (id)` folder suffix and broke downloads. `container/sitecustomize.py` ignores those metadata errors only for destinations under the GCS mount while preserving the actual file data and path updates.
- **GCS FUSE deletion workaround:** GCS FUSE directories are virtual/implicit. After Calibre-Web unlinks every file inside a book folder, the folder can disappear before its trailing `shutil.rmtree()` / `os.listdir()` runs, producing `ENOENT` even though deletion succeeded. `container/sitecustomize.py` makes `shutil.rmtree` and `os.listdir` treat a vanished directory under the GCS mount as empty, so web deletions complete cleanly.
- **Health endpoint:** `/healthz` (TCP check to `127.0.0.1:8083`) is used by the Cloud Run startup probe. Cloud Run's frontend answers external requests to `/healthz` with 404; use `/` or `/login` for external checks.
- **Reverse proxy headers:** Cloud Run terminates TLS, so the launcher translates `X-Forwarded-Proto` into `X-Scheme` (read by Calibre-Web's `reverseproxy.py`) and sets `X-Forwarded-Host`. Kobo Sync download URLs are absolute and use the resulting `https` scheme. OPDS acquisition links in Calibre-Web 0.6.x are relative paths that KOReader resolves against the request URL.
- **No `ebook-convert`:** KOReader reads `.epub` natively and `kepubify` handles Kobo `.kepub.epub` conversion, so the heavy Calibre binary bundle is not needed.
