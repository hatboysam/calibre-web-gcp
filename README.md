# Calibre-Web on Google Cloud (Scale-to-Zero)

Run your Calibre library in the cloud for about **$0.10–$0.15/month**. Read and manage books from any browser, connect **KOReader** over OPDS, and optionally use **Kobo Sync** — with no desktop syncing, automatic versioned backups, and a Google Cloud bill that stays near zero when you're not reading.

## What you get

- **Calibre-Web** in a small Docker image with `kepubify` bundled for Kobo Sync.
- **Cloud Run Gen2** that scales to zero when idle (`min=0, max=1`).
- **GCS storage** for your library, databases, and highlights, with **365-day object versioning** and **60-day soft delete** protection.
- A Go launcher that safely snapshots SQLite databases back to GCS (never copies a live DB).
- A public HTTPS URL and an optional custom domain (e.g. `calibre.example.com`).
- Simple setup with `make`.

## Prerequisites

- A Google Cloud project with billing enabled.
- [`gcloud` CLI](https://cloud.google.com/sdk/docs/install), authenticated:
  ```bash
  gcloud auth login
  gcloud auth application-default login
  ```
- [Terraform](https://developer.hashicorp.com/terraform/install) >= 1.6.
- [Docker](https://docs.docker.com/get-docker/) with Buildx.
- `make` (pre-installed on macOS/Linux).

## Setup

From the repository root:

```bash
make setup PROJECT=your-gcp-project-id PREFIX=your-unique-prefix
```

That single command:

1. Creates `infra/terraform.tfvars` (reused on future runs).
2. Enables the required Google Cloud APIs.
3. Creates the Artifact Registry repository.
4. Builds and pushes the `linux/amd64` container image.
5. Creates the GCS bucket, service account, Cloud Run service, and prints the **Service URL**.

Default region is `us-central1`. Use another Always Free eligible region with `REGION=us-west1` or `REGION=us-east1`.

```bash
make setup PROJECT=your-gcp-project-id PREFIX=your-unique-prefix REGION=us-west1
```

## First-time Calibre-Web setup

Open the **Service URL** printed by `make setup`, then:

1. Log in with the default account:
   - Username: `admin`
   - Password: `admin123`
2. **Change the admin username and password immediately** (Admin → Edit Users → Edit User).
3. Go to **Admin → Edit Basic Configuration → Feature Configuration**:
   - Leave **Enable Anonymous Browsing** unchecked.
   - Enable **Enable Uploads** if you want to upload books from the browser.
4. Go to **Admin → Edit Calibre Database Configuration**:
   - **Location of Calibre Database**: `/tmp/db`
   - Check **Separate Book Files from Library**
   - Split directory: `/mnt/gcs/books`

Changes are saved automatically and persisted to the cloud.

## Migrate your existing Calibre library (optional)

Close desktop Calibre first, then from your Calibre library folder:

```bash
BUCKET="your-unique-prefix-calibre-cloud"

gcloud storage cp metadata.db "gs://$BUCKET/db/metadata.db"

gcloud storage rsync -r . "gs://$BUCKET/books/" \
  --exclude='^(metadata\.db.*|Thumbs\.db|desktop\.ini|\.DS_Store)$'

# Optional: Kindle highlights archive
gcloud storage cp "My Clippings.txt" "gs://$BUCKET/highlights/My Clippings.txt"
```

Do this before opening the Service URL for the first time so the library is picked up on the first start.

## Connect your devices

### KOReader (Kindle, Kobo, Android, etc.)

- OPDS endpoint: `https://<your-service-url>/opds`
- Username/password: your Calibre-Web account (HTTP Basic Auth)
- First request after idle takes ~3–5 seconds (cold start); after that it's fast.

### Kobo Sync

In Calibre-Web:

1. **Admin → Edit Basic Configuration → External Binaries**:
   - **Path to Kepubify E-Book Converter**: `/usr/local/bin/kepubify`
2. **Admin → Edit Basic Configuration → Feature Configuration**:
   - Enable **Enable Kobo Sync**
   - Set **Server External Port** to `443`
3. Generate a **Kobo Sync Token** in your profile.
4. On the Kobo, set in `.kobo/Kobo/Kobo eReader.conf`:
   ```ini
   [Device]
   api_endpoint=https://<your-service-url>/kobo/<token>
   ```

### Optional: Send-to-Kindle

Configure SMTP under **Admin → Edit E-Mail Server Settings** using port `587` (STARTTLS) or `465` (SMTPS). Port 25 is blocked by GCP.

## Add a custom domain (optional)

1. Verify domain ownership once:
   ```bash
   gcloud domains verify example.com
   ```
2. Map the service and print the DNS record(s):
   ```bash
   make domain DOMAIN=calibre.example.com
   ```
3. Add the printed DNS record at your DNS provider. For Cloudflare, keep it **DNS only (grey cloud)** until the Google-managed certificate is active.

Your site will then be available at `https://calibre.example.com`.

## Day-to-day commands

```bash
make deploy    # rebuild/push image and apply Terraform (after code changes)
make plan      # show Terraform changes
make apply     # apply Terraform only
make check     # Go tests + Terraform fmt/validate (needs Go >= 1.25)
make destroy   # tear down resources (empty the GCS bucket first)
make help      # list all targets
```

## How it works (short version)

- `metadata.db` and `app.db` live on fast local `/tmp` inside the container.
- Book files live directly in GCS at `/mnt/gcs/books` (mounted with native GCS FUSE).
- Every 30 seconds (if changed) and on shutdown, the launcher writes a consistent SQLite snapshot back to GCS with `VACUUM INTO`, checks it with `PRAGMA integrity_check`, and uploads it as a new versioned object.
- Cloud Run allows only one instance, so the databases have a single writer.

## More documentation

- [Architecture & design](docs/architecture.md) — diagrams, why the design is safe, cost breakdown, implementation notes.
- [Operations & development](docs/operations.md) — backups/recovery, troubleshooting, security, local testing, custom domain details.

## Security

- Change the default `admin` / `admin123` credentials immediately.
- Keep **Enable Anonymous Browsing** disabled.
- The Cloud Run service is publicly invokable so OPDS and Kobo clients can reach it; Calibre-Web enforces app-level authentication.

## License

[MIT](LICENSE)
