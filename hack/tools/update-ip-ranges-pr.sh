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

# Refresh cloud IP ranges via codegen and open/update a PR with any changes.
# Intended to run weekly on k8s-infra-prow-build-trusted, or manually by a maintainer.

set -o errexit -o nounset -o pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." &> /dev/null && pwd -P)"
cd "${REPO_ROOT}"

# Optional git author/committer overrides (defaults to local git config).
readonly GIT_NAME="${GIT_NAME:-}"
readonly GIT_EMAIL="${GIT_EMAIL:-}"

# GitHub user and token path used to push to the fork and open PRs.
# If GITHUB_USER is unset, it is resolved from the token via `gh api user`.
# If GITHUB_TOKEN_PATH is unset, /etc/github-token/token, GH_TOKEN,
# GITHUB_TOKEN, and `gh auth token` are checked in order.
GITHUB_USER="${GITHUB_USER:-}"
readonly GITHUB_TOKEN_PATH="${GITHUB_TOKEN_PATH:-}"
readonly DEFAULT_PROW_TOKEN_PATH="/etc/github-token/token"

# Fork repository and branch to push updates to.
FORK_GITHUB_USER="${FORK_GITHUB_USER:-}"
readonly FORK_GITHUB_REPO="${FORK_GITHUB_REPO:-registry.k8s.io}"
readonly FORK_BRANCH="${FORK_BRANCH:-auto-update-ip-ranges}"
readonly FORK_REMOTE_NAME="${FORK_REMOTE_NAME:-ip-ranges-fork}"

# Base repository and branch to target with the PR.
readonly BASE_GITHUB_USER="${BASE_GITHUB_USER:-kubernetes}"
readonly BASE_GITHUB_REPO="${BASE_GITHUB_REPO:-registry.k8s.io}"
readonly BASE_BRANCH="${BASE_BRANCH:-main}"

# When true, include `/label skip-review` in the PR body for Tide auto-merge.
readonly SKIP_REVIEW="${SKIP_REVIEW:-false}"
# When true, run codegen and verification without committing, pushing, or opening a PR.
readonly DRY_RUN="${DRY_RUN:-false}"

readonly DATA_DIR="pkg/net/cloudcidrs/internal/ranges2go/data"
readonly GENERATED_FILE="pkg/net/cloudcidrs/zz_generated_range_data.go"
FORK_REMOTE_URL="${FORK_REMOTE_URL:-}"

TMP_DIR=""
TOKEN_FILE=""
ASKPASS_SCRIPT=""
RESOLVED_GITHUB_TOKEN=""
ADDED_REMOTE="false"

cleanup() {
    if [[ "${ADDED_REMOTE}" == "true" ]]; then
        git remote remove "${FORK_REMOTE_NAME}" 2>/dev/null || true
    fi
    if [[ -n "${TMP_DIR}" ]]; then
        rm -rf "${TMP_DIR}"
    fi
}
trap 'cleanup' EXIT

resolve_github_token() {
    if [[ -n "${GITHUB_TOKEN_PATH}" ]]; then
        if [[ ! -r "${GITHUB_TOKEN_PATH}" ]]; then
            >&2 echo "ERROR: GitHub token file is not readable: ${GITHUB_TOKEN_PATH}"
            exit 1
        fi
        RESOLVED_GITHUB_TOKEN="$(tr -d '\r\n' < "${GITHUB_TOKEN_PATH}")"
        if [[ -z "${RESOLVED_GITHUB_TOKEN}" ]]; then
            >&2 echo "ERROR: GitHub token file is empty: ${GITHUB_TOKEN_PATH}"
            exit 1
        fi
        return 0
    fi

    if [[ -r "${DEFAULT_PROW_TOKEN_PATH}" ]]; then
        RESOLVED_GITHUB_TOKEN="$(tr -d '\r\n' < "${DEFAULT_PROW_TOKEN_PATH}")"
        if [[ -z "${RESOLVED_GITHUB_TOKEN}" ]]; then
            >&2 echo "ERROR: GitHub token file is empty: ${DEFAULT_PROW_TOKEN_PATH}"
            exit 1
        fi
        return 0
    fi

    if [[ -n "${GH_TOKEN:-}" ]]; then
        RESOLVED_GITHUB_TOKEN="${GH_TOKEN}"
        return 0
    fi

    if [[ -n "${GITHUB_TOKEN:-}" ]]; then
        RESOLVED_GITHUB_TOKEN="${GITHUB_TOKEN}"
        return 0
    fi

    if RESOLVED_GITHUB_TOKEN="$(gh auth token 2>/dev/null)" && [[ -n "${RESOLVED_GITHUB_TOKEN}" ]]; then
        return 0
    fi

    >&2 echo "ERROR: no GitHub token found; authenticate with 'gh auth login', set GH_TOKEN/GITHUB_TOKEN, or set GITHUB_TOKEN_PATH"
    exit 1
}

ensure_dependencies() {
    if ! command -v git >/dev/null 2>&1; then
        >&2 echo "ERROR: git is required"
        exit 1
    fi

    if [[ "${DRY_RUN}" == "true" ]]; then
        return 0
    fi

    if ! command -v gh >/dev/null 2>&1; then
        >&2 echo "ERROR: GitHub CLI (gh) is required; install it from https://cli.github.com/"
        exit 1
    fi

    if ! git diff --quiet -- "${DATA_DIR}" "${GENERATED_FILE}"; then
        >&2 echo "ERROR: working tree has uncommitted changes in ${DATA_DIR} or ${GENERATED_FILE}"
        exit 1
    fi

    if [[ -z "${GIT_NAME}" && -z "${GIT_AUTHOR_NAME:-}" ]] && ! git config --get user.name >/dev/null 2>&1; then
        >&2 echo "ERROR: git user.name is not configured; set GIT_NAME or configure git user.name"
        exit 1
    fi

    if [[ -z "${GIT_EMAIL}" && -z "${GIT_AUTHOR_EMAIL:-}" ]] && ! git config --get user.email >/dev/null 2>&1; then
        >&2 echo "ERROR: git user.email is not configured; set GIT_EMAIL or configure git user.email"
        exit 1
    fi

    resolve_github_token

    if [[ -z "${GITHUB_USER}" ]]; then
        GITHUB_USER="$(GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh api user --jq .login)"
        if [[ -z "${GITHUB_USER}" ]]; then
            >&2 echo "ERROR: failed to resolve GitHub login from token; set GITHUB_USER"
            exit 1
        fi
    fi

    if [[ -z "${FORK_GITHUB_USER}" ]]; then
        FORK_GITHUB_USER="${GITHUB_USER}"
    fi

    if [[ -z "${FORK_REMOTE_URL}" ]]; then
        FORK_REMOTE_URL="https://github.com/${FORK_GITHUB_USER}/${FORK_GITHUB_REPO}.git"
    fi
}

setup_git_auth() {
    TMP_DIR="$(mktemp -d)"
    chmod 0700 "${TMP_DIR}"

    TOKEN_FILE="${TMP_DIR}/github-token"
    (
        umask 0077
        printf '%s\n' "${RESOLVED_GITHUB_TOKEN}" > "${TOKEN_FILE}"
    )

    ASKPASS_SCRIPT="${TMP_DIR}/git-askpass.sh"
    cat >"${ASKPASS_SCRIPT}" <<'EOF'
#!/usr/bin/env bash
case "${1:-}" in
    *Username*|*username*) printf '%s\n' "${GITHUB_USER}" ;;
    *Password*|*password*) tr -d '\r\n' < "${TOKEN_FILE}"; printf '\n' ;;
esac
EOF
    chmod 0700 "${ASKPASS_SCRIPT}"
}

git_with_auth() {
    env \
        GIT_TERMINAL_PROMPT=0 \
        GIT_ASKPASS="${ASKPASS_SCRIPT}" \
        GITHUB_USER="${GITHUB_USER}" \
        TOKEN_FILE="${TOKEN_FILE}" \
        git "$@"
}

ensure_fork() {
    if GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh repo view "${FORK_GITHUB_USER}/${FORK_GITHUB_REPO}" >/dev/null 2>&1; then
        return 0
    fi

    if [[ "${FORK_GITHUB_USER}" != "${GITHUB_USER}" ]]; then
        >&2 echo "ERROR: fork ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO} does not exist"
        exit 1
    fi

    echo "Fork ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO} not found; creating fork of ${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}..."
    GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh repo fork "${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}" \
        --clone=false \
        --remote=false \
        --fork-name="${FORK_GITHUB_REPO}"

    local attempt
    for attempt in $(seq 1 10); do
        if GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh repo view "${FORK_GITHUB_USER}/${FORK_GITHUB_REPO}" >/dev/null 2>&1; then
            return 0
        fi
        echo "Waiting for fork ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO} to become available (${attempt}/10)..."
        sleep 3
    done

    >&2 echo "ERROR: fork ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO} did not become available in time"
    exit 1
}

setup_fork_remote() {
    if git remote get-url "${FORK_REMOTE_NAME}" >/dev/null 2>&1; then
        git remote set-url "${FORK_REMOTE_NAME}" "${FORK_REMOTE_URL}"
    else
        git remote add "${FORK_REMOTE_NAME}" "${FORK_REMOTE_URL}"
        ADDED_REMOTE="true"
    fi
}

create_or_update_pr() {
    local pr_title="$1"
    local pr_body="$2"

    local existing_pr
    existing_pr="$(
        GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh pr list \
            --repo "${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}" \
            --state open \
            --base "${BASE_BRANCH}" \
            --head "${FORK_BRANCH}" \
            --limit 10 \
            --json number,headRepositoryOwner \
            --jq ".[] | select((.headRepositoryOwner.login | ascii_downcase) == (\"${FORK_GITHUB_USER}\" | ascii_downcase)) | .number" \
            | head -n 1
    )"

    if [[ -n "${existing_pr}" ]]; then
        echo "Updating existing PR #${existing_pr} in ${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}..."
        GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh pr edit "${existing_pr}" \
            --repo "${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}" \
            --title "${pr_title}" \
            --body "${pr_body}"
    else
        echo "Creating PR for ${FORK_GITHUB_USER}:${FORK_BRANCH} -> ${BASE_GITHUB_USER}:${BASE_BRANCH}..."
        GH_TOKEN="${RESOLVED_GITHUB_TOKEN}" gh pr create \
            --repo "${BASE_GITHUB_USER}/${BASE_GITHUB_REPO}" \
            --base "${BASE_BRANCH}" \
            --head "${FORK_GITHUB_USER}:${FORK_BRANCH}" \
            --title "${pr_title}" \
            --body "${pr_body}"
    fi
}

main() {
    ensure_dependencies

    echo "Refreshing cloud IP ranges..."
    hack/make-rules/codegen.sh
    hack/make-rules/verify-generated.sh

    # Only open a PR when parsed CIDR data actually changes, avoiding churn from
    # upstream metadata-only updates (timestamps, change numbers, unused tags).
    if git diff --quiet -- "${GENERATED_FILE}"; then
        echo "No cloud IP range changes detected in ${GENERATED_FILE}; nothing to do."
        exit 0
    fi

    local today
    today="$(date -u +%Y-%m-%d)"
    local diff_stat
    diff_stat="$(git diff --stat -- "${DATA_DIR}" "${GENERATED_FILE}")"

    if [[ "${DRY_RUN}" == "true" ]]; then
        echo "Detected cloud IP range changes:"
        printf '%s\n' "${diff_stat}"
        echo "DRY_RUN=true; skipping commit, push, and PR creation."
        exit 0
    fi

    if [[ -n "${GIT_NAME}" ]]; then
        export GIT_AUTHOR_NAME="${GIT_NAME}"
        export GIT_COMMITTER_NAME="${GIT_NAME}"
    fi
    if [[ -n "${GIT_EMAIL}" ]]; then
        export GIT_AUTHOR_EMAIL="${GIT_EMAIL}"
        export GIT_COMMITTER_EMAIL="${GIT_EMAIL}"
    fi

    git add -- "${DATA_DIR}" "${GENERATED_FILE}"
    git commit -m "chore: refresh cloud IP ranges (${today})"

    setup_git_auth
    ensure_fork
    setup_fork_remote

    local ls_remote_rc=0
    git_with_auth ls-remote --exit-code --heads "${FORK_REMOTE_NAME}" "${FORK_BRANCH}" >/dev/null || ls_remote_rc=$?
    if [[ "${ls_remote_rc}" -eq 0 ]]; then
        git_with_auth fetch "${FORK_REMOTE_NAME}" "${FORK_BRANCH}"
        if git diff --quiet HEAD FETCH_HEAD; then
            echo "Fork branch ${FORK_GITHUB_USER}:${FORK_BRANCH} already matches HEAD; skipping push."
        else
            echo "Pushing HEAD to ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO}:${FORK_BRANCH}..."
            git_with_auth push --force --no-follow-tags "${FORK_REMOTE_NAME}" "HEAD:refs/heads/${FORK_BRANCH}"
        fi
    elif [[ "${ls_remote_rc}" -eq 2 ]]; then
        echo "Pushing HEAD to new branch ${FORK_GITHUB_USER}/${FORK_GITHUB_REPO}:${FORK_BRANCH}..."
        git_with_auth push --force --no-follow-tags "${FORK_REMOTE_NAME}" "HEAD:refs/heads/${FORK_BRANCH}"
    else
        >&2 echo "ERROR: failed to query ${FORK_REMOTE_URL} (git ls-remote exit code ${ls_remote_rc})"
        exit "${ls_remote_rc}"
    fi

    local pr_title="chore: refresh cloud IP ranges (${today})"
    local pr_body
    pr_body="Automated weekly refresh of AWS, GCP, and Azure cloud IP ranges via \`make codegen\`."
    pr_body+=$'\n\n```\n'"${diff_stat}"$'\n```'
    if [[ "${SKIP_REVIEW}" == "true" ]]; then
        # Trigger Prow's label plugin (restricted to k8s-infra-ci-robot on this
        # repo) so Tide can auto-merge once all presubmits pass.
        pr_body+=$'\n\n/label skip-review'
    fi

    create_or_update_pr "${pr_title}" "${pr_body}"
}

main "$@"
