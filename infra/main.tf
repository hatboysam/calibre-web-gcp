terraform {
  required_version = ">= 1.6"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

variable "project_id" {
  description = "GCP project ID"
  type        = string
}

variable "region" {
  description = "GCP region (us-central1, us-west1, and us-east1 are Always Free eligible)"
  type        = string
  default     = "us-central1"
}

variable "name_prefix" {
  description = "Globally unique prefix for the GCS bucket (<name_prefix>-calibre-cloud)"
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,46}[a-z0-9]$", var.name_prefix))
    error_message = "name_prefix must be 3-48 characters of lowercase letters, digits, or hyphens, and must start and end with a letter or digit."
  }
}

variable "image" {
  description = "Artifact Registry container image URI. Defaults to the latest tag in the repository created by this configuration."
  type        = string
  default     = ""
}

variable "custom_domain" {
  description = "Optional custom domain to map to Cloud Run (for example calibre.example.com). The domain must first be verified for this Google account (gcloud domains verify <domain> or Search Console)."
  type        = string
  default     = ""
}

locals {
  apis = toset([
    "storage.googleapis.com",
    "run.googleapis.com",
    "artifactregistry.googleapis.com",
    "iam.googleapis.com",
    "compute.googleapis.com",
    "certificatemanager.googleapis.com",
  ])

  image = var.image != "" ? var.image : "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.calibre_web.repository_id}/calibre-web:latest"
}

# -----------------------------------------------------------------------------
# APIs
# -----------------------------------------------------------------------------
resource "google_project_service" "apis" {
  for_each           = local.apis
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# -----------------------------------------------------------------------------
# GCS bucket: books, database snapshots, highlights.
# Versioning (365d noncurrent retention) + 60d Soft Delete protect user data.
# -----------------------------------------------------------------------------
resource "google_storage_bucket" "calibre" {
  name                        = "${var.name_prefix}-calibre-cloud"
  location                    = var.region
  storage_class               = "STANDARD"
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  versioning {
    enabled = true
  }

  soft_delete_policy {
    retention_duration_seconds = 5184000 # 60 days; cannot be bypassed early
  }

  lifecycle_rule {
    condition {
      days_since_noncurrent_time = 365
      num_newer_versions         = 5
    }
    action {
      type = "Delete"
    }
  }

  depends_on = [google_project_service.apis]
}

# -----------------------------------------------------------------------------
# Artifact Registry (stays within the 0.5 GB Always Free tier)
# -----------------------------------------------------------------------------
resource "google_artifact_registry_repository" "calibre_web" {
  location               = var.region
  repository_id          = "calibre-web"
  description            = "Calibre-Web scale-to-zero container image"
  format                 = "DOCKER"
  cleanup_policy_dry_run = false

  cleanup_policies {
    id     = "delete-untagged"
    action = "DELETE"
    condition {
      tag_state  = "UNTAGGED"
      older_than = "86400s" # 1 day
    }
  }

  cleanup_policies {
    id     = "keep-recent-two"
    action = "KEEP"
    most_recent_versions {
      keep_count = 2
    }
  }

  depends_on = [google_project_service.apis]
}

# -----------------------------------------------------------------------------
# Dedicated least-privilege runtime service account
# -----------------------------------------------------------------------------
resource "google_service_account" "calibre_web" {
  account_id   = "calibre-web"
  display_name = "Calibre-Web Cloud Run service account"
  depends_on   = [google_project_service.apis]
}

resource "google_storage_bucket_iam_member" "calibre_web_object_user" {
  bucket = google_storage_bucket.calibre.name
  role   = "roles/storage.objectUser"
  member = "serviceAccount:${google_service_account.calibre_web.email}"
}

# -----------------------------------------------------------------------------
# Cloud Run Gen2 service with native GCS FUSE mount
# -----------------------------------------------------------------------------
resource "google_cloud_run_v2_service" "calibre_web" {
  name                = "calibre-web"
  location            = var.region
  ingress             = "INGRESS_TRAFFIC_ALL"
  deletion_protection = false
  depends_on = [
    google_project_service.apis,
    google_storage_bucket_iam_member.calibre_web_object_user,
  ]

  template {
    service_account       = google_service_account.calibre_web.email
    execution_environment = "EXECUTION_ENVIRONMENT_GEN2"
    timeout               = "300s"

    scaling {
      min_instance_count = 0
      max_instance_count = 1
    }

    containers {
      image = local.image

      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
        # Keep CPU allocated between requests so the 30s DB flusher (and
        # optional Send-to-Kindle background threads) keep running.
        cpu_idle = false
      }

      env {
        name  = "GCS_MOUNT_DIR"
        value = "/mnt/gcs"
      }
      env {
        name  = "LOCAL_DB_DIR"
        value = "/tmp/db"
      }
      env {
        name  = "LOCAL_CONFIG_DIR"
        value = "/tmp/config"
      }

      ports {
        container_port = 8080
      }

      startup_probe {
        initial_delay_seconds = 2
        period_seconds        = 2
        failure_threshold     = 30
        http_get {
          path = "/healthz"
          port = 8080
        }
      }

      volume_mounts {
        name       = "calibre-gcs"
        mount_path = "/mnt/gcs"
      }
    }

    volumes {
      name = "calibre-gcs"
      gcs {
        bucket        = google_storage_bucket.calibre.name
        read_only     = false
        mount_options = ["implicit-dirs=true"]
      }
    }
  }
}

# Public invoker so KOReader OPDS (HTTP Basic Auth) and Kobo Sync can reach the
# service without a Google login wall. Calibre-Web enforces its own auth.
resource "google_cloud_run_v2_service_iam_member" "public_invoker" {
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_service.calibre_web.name
  role     = "roles/run.invoker"
  member   = "allUsers"
}

# Optional custom domain mapping. Requires the domain to be verified for the
# Google account first: `gcloud domains verify <domain>` (or Search Console).
resource "google_cloud_run_domain_mapping" "calibre" {
  count    = var.custom_domain == "" ? 0 : 1
  name     = var.custom_domain
  location = var.region
  project  = var.project_id

  metadata {
    namespace = var.project_id
  }

  spec {
    route_name = google_cloud_run_v2_service.calibre_web.name
  }

  depends_on = [google_cloud_run_v2_service_iam_member.public_invoker]
}

output "service_url" {
  description = "Public HTTPS URL of Calibre-Web"
  value       = google_cloud_run_v2_service.calibre_web.uri
}

output "bucket_name" {
  description = "GCS bucket holding books, databases, and highlights"
  value       = google_storage_bucket.calibre.name
}

output "image_repository" {
  description = "Artifact Registry Docker repository prefix to tag and push images to"
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.calibre_web.repository_id}"
}

output "service_account_email" {
  description = "Runtime service account used by Cloud Run"
  value       = google_service_account.calibre_web.email
}

output "custom_domain_url" {
  description = "Custom domain URL when custom_domain is set"
  value       = var.custom_domain == "" ? "" : "https://${var.custom_domain}"
}

output "custom_domain_dns_records" {
  description = "DNS records to add at your DNS provider for the custom domain mapping"
  value       = var.custom_domain == "" ? [] : try(google_cloud_run_domain_mapping.calibre[0].status[0].resource_records, [])
}
