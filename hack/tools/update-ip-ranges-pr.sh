#!/usr/bin/env bash

# Copyright 2026 The Kubernetes Authors.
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

# Refresh cloud IP ranges and open or update a PR with any changes.
set -o errexit -o nounset -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." &> /dev/null && pwd -P)"
cd "${REPO_ROOT}"

REPO="kubernetes/registry.k8s.io"
BASE_BRANCH="main"
BRANCH="${BRANCH:-auto-update-ip-ranges}"
DATA_DIR="pkg/net/cloudcidrs/internal/ranges2go/data"
GENERATED_FILE="pkg/net/cloudcidrs/zz_generated_range_data.go"

if ! command -v gh >/dev/null 2>&1; then
    >&2 echo "gh (GitHub CLI) is required: https://cli.github.com/"
    exit 1
fi

# In Prow, load the mounted token; locally, gh uses GH_TOKEN or `gh auth login`.
if [[ -r "${GITHUB_TOKEN_PATH:-/etc/github-token/token}" ]]; then
    GH_TOKEN="$(tr -d '\r\n' < "${GITHUB_TOKEN_PATH:-/etc/github-token/token}")"
    export GH_TOKEN
fi

gh_user="$(gh api user --jq .login)"

hack/make-rules/codegen.sh
hack/make-rules/verify-generated.sh

if git diff --quiet -- "${GENERATED_FILE}"; then
    echo "No cloud IP range changes detected."
    exit 0
fi

today="$(date -u +%Y-%m-%d)"
title="chore: refresh cloud IP ranges (${today})"
body="Refresh AWS, GCP, and Azure cloud IP ranges via \`make codegen\`."
if [[ "${SKIP_REVIEW:-false}" == "true" ]]; then
    body+=$'\n\n/label skip-review'
fi

git add -- "${DATA_DIR}" "${GENERATED_FILE}"
git commit -m "${title}"

# GitHub's create-fork endpoint is idempotent and returns existing renamed forks (e.g. oci-proxy).
fork="$(gh api -X POST "repos/${REPO}/forks" --jq .full_name)"
if ! gh repo view "${fork}" >/dev/null 2>&1; then
    sleep 5
fi

git -c credential.helper='' -c credential.helper='!gh auth git-credential' \
    push --force --no-follow-tags "https://github.com/${fork}.git" "HEAD:refs/heads/${BRANCH}"

existing_pr="$(gh pr list --repo "${REPO}" --base "${BASE_BRANCH}" --head "${BRANCH}" \
    --json number,headRepositoryOwner \
    --jq ".[] | select(.headRepositoryOwner.login == \"${gh_user}\") | .number" \
    | head -n 1)"

if [[ -n "${existing_pr}" ]]; then
    gh pr edit "${existing_pr}" --repo "${REPO}" --title "${title}" --body "${body}"
else
    gh pr create --repo "${REPO}" --base "${BASE_BRANCH}" --head "${gh_user}:${BRANCH}" \
        --title "${title}" --body "${body}"
fi
