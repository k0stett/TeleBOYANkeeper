#!/bin/sh
set -eu

version="${1:-1.1.0}"
tag="${RELEASE_TAG:-v${version}}"
root="teleboyankeeper-${version}"
dist="${DIST_DIR:-dist}"
tar_path="${dist}/${root}.tar"
asset="${tar_path}.gz"

git rev-parse --verify "${tag}^{commit}" >/dev/null
mkdir -p "${dist}"

git archive \
  --format=tar \
  --prefix="${root}/" \
  --output="${tar_path}" \
  "${tag}" \
  README.md SECURITY.md LICENSE .dockerignore .env.example Dockerfile Makefile compose.yaml \
  deploy go.mod go.sum cmd internal vendor

gzip -n -9 -f "${tar_path}"
sha256sum "${asset}"
