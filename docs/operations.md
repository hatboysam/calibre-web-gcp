# Operations & Development

Everything here is optional detail beyond the setup steps in the [README](../README.md).

## Backups and disaster recovery

- **Point-in-time database recovery (365 days):**

  ```bash
  BUCKET="<name_prefix>-calibre-cloud"

  # List historical versions with timestamps and generation IDs
  gcloud storage ls -a -l "gs://$BUCKET/db/metadata.db"

  # Restore a specific generation while Cloud Run is scaled to zero
  gcloud storage cp "gs://$BUCKET/db/metadata.db#<GENERATION>" \
    "gs://$BUCKET/db/metadata.db"
  ```

- **Permanent delete protection:** the 60-day GCS Soft Delete retention window protects deleted objects/versions from being purged early.
- **One-way local backup copy (anytime):**

  ```bash
  gcloud storage rsync -r "gs://$BUCKET/" ./calibre-backup/
  ```

## Custom domain details

1. Verify ownership once for your Google account:

   ```bash
   gcloud domains verify example.com
   gcloud domains list-user-verified
   ```

   `gcloud domains verify` opens a browser workflow and prints a DNS TXT record to add. Alternatively, verify the domain in Google Search Console.

2. Map the domain and print DNS records:

   ```bash
   make domain DOMAIN=calibre.example.com
   ```

   Terraform sets `custom_domain` in `infra/terraform.tfvars` and outputs something like:

   ```text
   custom_domain_dns_records = [
     {
       "name"   = "calibre"
       "rrdata" = "ghs.googlehosted.com."
       "type"   = "CNAME"
     }
   ]
   ```

3. Add that record at your DNS provider. For **Cloudflare**:

   ```bash
   cf dns records create -z example.com \
     --body '{"type":"CNAME","name":"calibre.example.com","content":"ghs.googlehosted.com","ttl":60,"proxied":false}'
   ```

   Keep the record **DNS only (grey cloud)** while Google provisions the managed certificate; a proxied (orange) record can prevent certificate issuance. Check progress with:

   ```bash
   gcloud beta run domain-mappings describe \
     --domain=calibre.example.com --region=us-central1
   ```

   Wait for `Ready` / `CertificateProvisioned` to become `True` (typically 5–20 minutes).

## Troubleshooting

- **Browser/device gets 503 for a few seconds after idle:** expected Cloud Run cold start while `cps` boots; the first request waits for the instance to start.
- **No books after first login:** verify `gs://<bucket>/db/metadata.db` exists and the Calibre database location is `/tmp/db` with split directory `/mnt/gcs/books`.
- **Settings changes disappear after restart:** make sure `max_instance_count` stays `1` and check Cloud Run logs for `flushed ...` or flush errors:
  ```bash
  gcloud logging read 'resource.type="cloud_run_revision" AND resource.labels.service_name="calibre-web"' --limit=50
  ```
- **`Books path not valid` / `Database Settings` fails:** ensure `/mnt/gcs/books` exists. Current launcher creates it on cold start; if you deployed an older image, push the latest image with `make deploy`.
- **`terraform validate` fails on `mount_options`:** you are using an older Google provider; run `terraform init -upgrade` with `~> 7.0`.
- **External `/healthz` returns 404:** Cloud Run's frontend handles `/healthz` itself. The container's `/healthz` is for the startup probe; check the app with `/` or `/login`.
- **OPDS redirects to a login wall:** public invoker is required for devices; check the Cloud Run IAM binding allows `allUsers` to invoke. Calibre-Web uses HTTP Basic Auth for `/opds`.
- **Changes to the launcher not visible:** `make deploy` rebuilds and pushes the image, then applies Terraform. Cloud Run may keep serving the old revision if the image tag didn't change; force a new revision by updating the service or changing the image tag.

## Security notes

- The Cloud Run service is publicly invokable by design so OPDS and Kobo clients can reach it; Calibre-Web enforces its own authentication.
- Change the default `admin` / `admin123` credentials immediately and keep **Enable Anonymous Browsing** disabled.
- The bucket is private with uniform bucket-level access and public access prevention enforced. The runtime service account only has `roles/storage.objectUser` on that bucket.
- Crawler/indexer controls are built into `calibre-launcher`:
  - `/robots.txt` returns `User-agent: * / Disallow: /`.
  - Every response sends `X-Robots-Tag: noindex, nofollow, noarchive, nosnippet, noimageindex`.
  - Requests with known search/AI crawler User-Agent tokens (`GPTBot`, `ClaudeBot`, `Googlebot`, `bingbot`, `CCBot`, `PerplexityBot`, generic `bot`/`crawler`/`spider`, etc.) get HTTP 403 before reaching Calibre-Web.
  - Normal browsers, KOReader, and Kobo clients are unaffected.
- These are best-effort deterrents because User-Agent and robots.txt can be ignored or spoofed. For IP-level/edge blocking, put Cloudflare (or another reverse proxy/WAF with bot controls) in front; note that Cloudflare proxying can interfere with Google-managed Cloud Run certificates, so it needs validating before enabling orange-cloud proxy.
- Never commit `infra/terraform.tfvars`, state files, or credentials; they are ignored by git.

## Local development and testing

```bash
make check    # Go unit tests + terraform fmt -check + terraform validate (needs Go >= 1.25)
make test     # Go unit tests only
make fmt      # check Terraform formatting
make validate # terraform init -backend=false && terraform validate

# Build the container locally
docker build -t calibre-web:local ./container
```

The Go unit tests cover:

- `VACUUM INTO` snapshot + `PRAGMA integrity_check` flush.
- Skipping flush when the database is unmodified.
- Cold-start staging from GCS to local `/tmp`.
- Proxy `X-Forwarded-Proto` → `X-Scheme` and `X-Forwarded-Host` header injection.
- `/healthz` returning 503 while Calibre-Web is booting and 200 once it listens.
- `SIGTERM` final flush with a fake `cps` process.
- Environment override merging.

### Local Docker smoke test outline

1. Create a temp folder with a sample Calibre library's `metadata.db` in `db/` and an empty `books/` directory, then mount it at `/mnt/gcs`:

   ```bash
   docker run --rm -p 8080:8080 \
     -v "$PWD/sample-gcs:/mnt/gcs" calibre-web:local
   ```

2. Wait for `curl -i http://127.0.0.1:8080/healthz` to return `200` (locally, `/healthz` works; externally on Cloud Run it is consumed by the frontend).
3. Log in at `http://127.0.0.1:8080` with `admin` / `admin123`, configure `/tmp/db` + split dir `/mnt/gcs/books`, upload an `.epub`, and confirm the file appears under `sample-gcs/books/`.
4. Stop with `docker stop` (sends `SIGTERM`); confirm `sample-gcs/db/metadata.db` was written, passes `PRAGMA integrity_check`, and contains the uploaded book.
5. Check OPDS: `curl -u admin:admin123 -H 'X-Forwarded-Proto: https' http://127.0.0.1:8080/opds` returns valid Atom XML.
6. Check `docker run --rm --entrypoint kepubify calibre-web:local --version`.

## CI

`.github/workflows/ci.yml` runs Go tests (`go test -v ./...` in `container/`) and Terraform formatting/validation (`terraform fmt -check -recursive`, `terraform init -backend=false`, `terraform validate`) on pushes and pull requests.
