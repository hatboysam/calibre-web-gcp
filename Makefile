SHELL := /bin/bash
.DEFAULT_GOAL := help

PROJECT ?=
REGION ?= us-central1
PREFIX ?=
DOMAIN ?=
TF_DIR := infra
TFVARS := $(TF_DIR)/terraform.tfvars

GO ?= go
GCLOUD ?= gcloud
DOCKER ?= docker
TF := terraform -chdir=$(TF_DIR)

.PHONY: help setup tfvars init bootstrap push deploy plan apply domain check test fmt validate destroy

help:
	@echo "Calibre-Web on Google Cloud (scale-to-zero)"
	@echo ""
	@echo "First-time setup:"
	@echo "  make setup PROJECT=<gcp-project-id> PREFIX=<unique-prefix>"
	@echo "  Optional: REGION=us-central1 (default)"
	@echo ""
	@echo "After changing code:"
	@echo "  make deploy          Build/push the image and apply Terraform"
	@echo "  make plan            Show Terraform changes"
	@echo "  make apply           Apply Terraform only"
	@echo ""
	@echo "Custom domain (verify the domain with 'gcloud domains verify <domain>' first):"
	@echo "  make domain DOMAIN=calibre.example.com"
	@echo ""
	@echo "Development:"
	@echo "  make check           Run Go tests and Terraform validation"
	@echo ""
	@echo "Teardown (empty the bucket first):"
	@echo "  make destroy"

# Create infra/terraform.tfvars on first run; reuse it on later runs.
tfvars:
	@if [ -f $(TFVARS) ]; then \
		echo "Using existing $(TFVARS)"; \
	else \
		if [ -z "$(PROJECT)" ] || [ -z "$(PREFIX)" ]; then \
			echo "PROJECT and PREFIX are required for first-time setup." >&2; \
			echo "Example: make setup PROJECT=my-project PREFIX=my-unique-prefix" >&2; \
			exit 1; \
		fi; \
		printf 'project_id    = "%s"\nregion        = "%s"\nname_prefix   = "%s"\nimage         = ""\ncustom_domain = "%s"\n' \
			"$(PROJECT)" "$(REGION)" "$(PREFIX)" "$(DOMAIN)" > $(TFVARS); \
		echo "Wrote $(TFVARS)"; \
	fi

init: tfvars
	$(TF) init -input=false

# First apply only the APIs + Artifact Registry, since Cloud Run needs an image.
bootstrap: init
	$(TF) apply -auto-approve -input=false -var-file=terraform.tfvars \
		-target=google_artifact_registry_repository.calibre_web

push:
	@P="$(PROJECT)"; R="$(REGION)"; \
	if [ -f $(TFVARS) ]; then \
		P=$$(sed -nE 's/^[[:space:]]*project_id[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' $(TFVARS) | head -1); \
		R=$$(sed -nE 's/^[[:space:]]*region[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' $(TFVARS) | head -1); \
	fi; \
	if [ -z "$$P" ]; then echo "No project found. Run make setup PROJECT=... PREFIX=... first." >&2; exit 1; fi; \
	R="$${R:-us-central1}"; \
	IMAGE="$$R-docker.pkg.dev/$$P/calibre-web/calibre-web:latest"; \
	$(GCLOUD) auth configure-docker "$$R-docker.pkg.dev" --quiet; \
	$(DOCKER) buildx build --platform linux/amd64 -t "$$IMAGE" --push ./container; \
	echo "Pushed $$IMAGE"

deploy: bootstrap push
	$(TF) apply -auto-approve -input=false -var-file=terraform.tfvars
	@echo ""
	@echo "Service URL: $$($(TF) output -raw service_url)"

setup: deploy

plan: init
	$(TF) plan -input=false -var-file=terraform.tfvars

apply: init
	$(TF) apply -auto-approve -input=false -var-file=terraform.tfvars
	@echo ""
	@echo "Service URL: $$($(TF) output -raw service_url)"

domain: init
	@if [ -z "$(DOMAIN)" ]; then \
		echo "Usage: make domain DOMAIN=calibre.example.com" >&2; \
		exit 1; \
	fi
	@if grep -qE '^[[:space:]]*custom_domain[[:space:]]*=' $(TFVARS); then \
		sed -i.bak -E 's|^[[:space:]]*custom_domain[[:space:]]*=.*|custom_domain = "$(DOMAIN)"|' $(TFVARS); \
		rm -f $(TFVARS).bak; \
	else \
		echo 'custom_domain = "$(DOMAIN)"' >> $(TFVARS); \
	fi
	$(TF) apply -auto-approve -input=false -var-file=terraform.tfvars
	@echo ""
	@echo "Add these DNS records at your DNS provider (Cloudflare: DNS only / grey cloud):"
	@$(TF) output custom_domain_dns_records

test:
	cd container && $(GO) test ./...

fmt:
	$(TF) fmt -check -recursive

validate:
	$(TF) init -backend=false -input=false
	$(TF) validate

check: test fmt validate

destroy: init
	@echo "Note: the GCS bucket must be empty before Terraform can destroy it."
	$(TF) destroy -auto-approve -input=false -var-file=terraform.tfvars
