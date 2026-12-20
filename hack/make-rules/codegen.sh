#!/usr/bin/env bash

# Copyright 2025 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# script to run all codegen
set -o errexit -o nounset -o pipefail

# cd to the repo root
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." &> /dev/null && pwd -P)"
cd "${REPO_ROOT}"

source hack/tools/setup-go.sh

# Resolve the latest weekly Azure Service Tags download URL from Microsoft's
# download page unless overridden via AZURE_SERVICE_TAGS_URL.
resolve_azure_service_tags_url() {
    local download_page_url="https://www.microsoft.com/en-us/download/details.aspx?id=56519"
    local html
    html="$(curl -fsSL --retry 3 "${download_page_url}")"
    local url
    url="$(printf '%s\n' "${html}" \
        | grep -oE 'https://download\.microsoft\.com/download/[^"'\''<>[:space:]]*ServiceTags_Public_[0-9]+\.json' \
        | sort -u \
        | tail -n 1 || true)"
    if [[ -z "${url}" ]]; then
        >&2 echo "ERROR: failed to resolve Azure Service Tags download URL from ${download_page_url}"
        return 1
    fi
    printf '%s\n' "${url}"
}

tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

azure_url="${AZURE_SERVICE_TAGS_URL:-}"
if [[ -z "${azure_url}" ]]; then
    azure_url="$(resolve_azure_service_tags_url)"
fi

echo "Downloading AWS, GCP & Azure IP ranges data..."
echo "Azure Service Tags URL: ${azure_url}"
curl -fsSL --retry 3 -o "${tmpdir}/aws-ip-ranges.json" 'https://ip-ranges.amazonaws.com/ip-ranges.json'
curl -fsSL --retry 3 -o "${tmpdir}/gcp-cloud.json" 'https://www.gstatic.com/ipranges/cloud.json'
curl -fsSL --retry 3 -o "${tmpdir}/azure-service-tags.json" "${azure_url}"

# AWS adds IP ranges for unreleased regions which we want to exclude
EXCLUDED_AWS_REGIONS="me-west-1,sa-west-1,us-south-1" \
OUT_FILE="${tmpdir}/zz_generated_range_data.go" \
DATA_DIR="${tmpdir}" \
    go run ./pkg/net/cloudcidrs/internal/ranges2go

chmod 0644 \
    "${tmpdir}/aws-ip-ranges.json" \
    "${tmpdir}/gcp-cloud.json" \
    "${tmpdir}/azure-service-tags.json" \
    "${tmpdir}/zz_generated_range_data.go"

mv "${tmpdir}/aws-ip-ranges.json" 'pkg/net/cloudcidrs/internal/ranges2go/data/aws-ip-ranges.json'
mv "${tmpdir}/gcp-cloud.json" 'pkg/net/cloudcidrs/internal/ranges2go/data/gcp-cloud.json'
mv "${tmpdir}/azure-service-tags.json" 'pkg/net/cloudcidrs/internal/ranges2go/data/azure-service-tags.json'
mv "${tmpdir}/zz_generated_range_data.go" 'pkg/net/cloudcidrs/zz_generated_range_data.go'
