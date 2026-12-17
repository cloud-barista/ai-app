#!/usr/bin/env bash
# ==============================================================================
# # openbao-init.sh — One-time initialization for OpenBao persistent mode
# ==============================================================================
#
# This script initializes a fresh OpenBao instance, saves the unseal keys
# and root token, then automatically unseals the server.
#
# Prerequisites:
#   - OpenBao container must be running in persistent mode (sealed state)
#   - VAULT_ADDR must be reachable from the host (OpenBao endpoint)
#
# Output:
#   - ~/.aiapp/openbao-init.json  (unseal key + root token — keep this safe!)
#   - .env updated with VAULT_TOKEN (a read-only token for AI-App, not the root token)
#
# Usage:
#   ./openbao-init.sh
#
# ==============================================================================

#
# Help handling
if [[ "${1:-}" == "-h" ]] || [[ "${1:-}" == "--help" ]]; then
    echo "OpenBao Initialization Script"
    echo ""
    echo "Usage: openbao-init.sh [ENV_FILE] [INIT_OUTPUT]"
    echo ""
    echo "Initializes a fresh OpenBao instance, saves the unseal key and"
    echo "root token, unseals the server, and issues a read-only token for AI-App."
    echo "Run it again to issue a new AI-App token (the token expires)."
    echo ""
    echo "Arguments:"
    echo "  ENV_FILE        Path to .env file to update with VAULT_TOKEN (default: .env of the project)"
    echo "  INIT_OUTPUT     Path to save initialization secrets (default: ~/.aiapp/openbao-init.json)"
    exit 0
fi

set -euo pipefail

VAULT_ADDR="${VAULT_ADDR:-http://localhost:8201}"

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# AI-App reads only this path, with a token that can do nothing else.
AIAPP_POLICY_NAME="aiapp-read"
AIAPP_SECRET_PATH="secret/data/aiapp/*"

# set_env_var FILE KEY VALUE — add or replace KEY=VALUE. (sed -i differs between GNU and BSD.)
set_env_var() {
    local file="$1" key="$2" value="$3" tmp
    mkdir -p "$(dirname "$file")"
    touch "$file"
    if grep -q "^${key}=" "$file"; then
        tmp=$(mktemp)
        # Shell builtins only: the value is a token, and an argument of awk
        # or sed would show in the process list.
        local line
        while IFS= read -r line || [ -n "$line" ]; do
            case "$line" in
                "${key}="*) printf '%s=%s\n' "$key" "$value" ;;
                *) printf '%s\n' "$line" ;;
            esac
        done < "$file" > "$tmp"
        cat "$tmp" > "$file"
        rm -f "$tmp"
    else
        echo "${key}=${value}" >> "$file"
    fi
    # The file holds a token now, whatever mode it was created with.
    chmod 600 "$file"
}

# vault_curl TOKEN CURL_ARGS... — curl with the token header read from stdin,
# so that the token is not an argument in the process list.
vault_curl() {
    local token="$1"
    shift
    printf 'header = "X-Vault-Token: %s"\n' "$token" | curl -K - "$@"
}

# ensure_kv ROOT_TOKEN — enable the KV v2 engine at secret/ unless it is there.
# Run on every call of this script, so that a first run cut short before this
# step is completed by the next one.
ensure_kv() {
    local root_token="$1" mounts
    echo -e "${YELLOW}[openbao-init]${NC} Verifying KV v2 secret engine at secret/..."
    mounts=$(vault_curl "$root_token" -sf "${VAULT_ADDR}/v1/sys/mounts" 2>/dev/null || echo "{}")
    if echo "$mounts" | grep -q '"secret/"'; then
        echo -e "${GREEN}[openbao-init]${NC} KV v2 secret engine is available at secret/"
    else
        echo -e "${YELLOW}[openbao-init]${NC} Enabling KV v2 secret engine at secret/..."
        vault_curl "$root_token" -sf -X POST "${VAULT_ADDR}/v1/sys/mounts/secret" \
            -H "Content-Type: application/json" \
            -d '{"type": "kv", "options": {"version": "2"}}' > /dev/null
        echo -e "${GREEN}[openbao-init]${NC} KV v2 enabled at secret/"
    fi
}

# issue_aiapp_token ROOT_TOKEN — write the read-only policy, create a token with it,
# and put the token in .env as VAULT_TOKEN.
issue_aiapp_token() {
    local root_token="$1" response token
    vault_curl "$root_token" -sf -X PUT "${VAULT_ADDR}/v1/sys/policies/acl/${AIAPP_POLICY_NAME}" \
        -H "Content-Type: application/json" \
        -d "{\"policy\": \"path \\\"${AIAPP_SECRET_PATH}\\\" { capabilities = [\\\"read\\\"] }\"}" > /dev/null
    response=$(vault_curl "$root_token" -sf -X POST "${VAULT_ADDR}/v1/auth/token/create" \
        -H "Content-Type: application/json" \
        -d "{\"policies\": [\"${AIAPP_POLICY_NAME}\"], \"no_parent\": true, \"display_name\": \"ai-app\"}")
    token=$(echo "$response" | python3 -c "import sys,json; print(json.load(sys.stdin)['auth']['client_token'])")
    if [ -z "$token" ]; then
        echo -e "${RED}Error: could not create the AI-App token${NC}" >&2
        return 1
    fi
    set_env_var "${ENV_FILE}" VAULT_TOKEN "$token"
    echo -e "${GREEN}[openbao-init]${NC} Issued a read-only token (policy ${AIAPP_POLICY_NAME}) and wrote VAULT_TOKEN to ${ENV_FILE}"
    echo "$response" | python3 -c "import sys,json; a=json.load(sys.stdin)['auth']; print('  Token lifetime: %d hours. Run this script again before it expires.' % (a['lease_duration'] // 3600))"
}


# .env that docker compose reads. Default: .env of the git project, else of the current folder.
if [ -z "${ENV_FILE:-}" ]; then
    if [ "$#" -ge 1 ]; then
        ENV_FILE="$1"
    else
        PROJECT_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || pwd)
        ENV_FILE="${PROJECT_ROOT}/.env"
    fi
fi

# Unseal key and root token. Kept in the AI-App credential folder, outside the repository.
CRED_PATH="${AIAPP_CRED_PATH:-$HOME/.aiapp}"
if [ -z "${INIT_OUTPUT:-}" ]; then
    if [ "$#" -ge 2 ]; then
        INIT_OUTPUT="$2"
    else
        INIT_OUTPUT="${CRED_PATH}/openbao-init.json"
    fi
fi

echo -e "${YELLOW}[openbao-init]${NC} VAULT_ADDR=${VAULT_ADDR}"

# Pre-flight checks

# Wait for OpenBao to be reachable
echo -n "Waiting for OpenBao to be reachable..."
for i in $(seq 1 30); do
    if curl -sf "${VAULT_ADDR}/v1/sys/health" -o /dev/null 2>/dev/null || \
       curl -sf "${VAULT_ADDR}/v1/sys/seal-status" -o /dev/null 2>/dev/null; then
        echo -e " ${GREEN}OK${NC}"
        break
    fi
    echo -n "."
    sleep 1
    if [ "$i" -eq 30 ]; then
        echo -e " ${RED}FAILED${NC}"
        echo "Error: OpenBao is not reachable at ${VAULT_ADDR}" >&2
        exit 1
    fi
done

# Check if already initialized
INIT_STATUS=$(curl -sf "${VAULT_ADDR}/v1/sys/seal-status" | grep -o '"initialized":[a-z]*' | cut -d: -f2)
if [ "$INIT_STATUS" = "true" ]; then
    echo -e "${YELLOW}[openbao-init]${NC} OpenBao is already initialized."
    # Issue a new AI-App token with the saved root token — covers a recreated .env
    # and an expired token.
    if [ -f "$INIT_OUTPUT" ]; then
        SEALED=$(curl -sf "${VAULT_ADDR}/v1/sys/seal-status" | python3 -c "import sys,json; print(json.load(sys.stdin).get('sealed', True))" 2>/dev/null || echo "True")
        if [ "$SEALED" != "False" ]; then
            echo -e "${RED}[openbao-init]${NC} OpenBao is sealed. Run openbao-unseal.sh first."
            exit 1
        fi
        ROOT_TOKEN=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["root_token"])' "$INIT_OUTPUT" 2>/dev/null || true)
        if [ -n "${ROOT_TOKEN:-}" ]; then
            ensure_kv "$ROOT_TOKEN"
            issue_aiapp_token "$ROOT_TOKEN"
        fi
    else
        echo -e "${RED}[openbao-init]${NC} Cannot issue a token: ${INIT_OUTPUT} not found."
        echo "  If the root token is lost, reset OpenBao (destroys stored secrets):"
        echo "    docker compose down, then delete the OpenBao data folder"
    fi
    exit 0
fi

# Initialize

# OpenBao gives the unseal key and the root token once, in the answer to the
# init call, and cannot be asked again. So the place they are saved in is
# tried before the call, and curl writes the answer straight to a file there.
INIT_TMP="${INIT_OUTPUT}.tmp"
umask 077
if ! mkdir -p "$(dirname "$INIT_OUTPUT")" || ! chmod 700 "$(dirname "$INIT_OUTPUT")" || ! : > "$INIT_TMP"; then
    echo -e "${RED}Error: cannot write ${INIT_TMP}. OpenBao was not initialized.${NC}" >&2
    exit 1
fi

echo -e "${YELLOW}[openbao-init]${NC} Initializing OpenBao (1 key share, threshold 1)..."

# Initialize with 1 key share and threshold 1 for simplicity.
# For production, increase key_shares and key_threshold.
if ! curl -sf -X POST "${VAULT_ADDR}/v1/sys/init" \
    -H "Content-Type: application/json" \
    -d '{"secret_shares": 1, "secret_threshold": 1}' -o "$INIT_TMP"; then
    echo -e "${RED}Error: Initialization failed${NC}" >&2
    # An empty file means nothing was received. Anything else is kept: if
    # OpenBao did initialize, it is the only copy of the keys.
    if [ -s "$INIT_TMP" ]; then
        echo -e "${RED}  What was received is kept in ${INIT_TMP}${NC}" >&2
    else
        rm -f "$INIT_TMP"
    fi
    exit 1
fi

INIT_RESPONSE=$(cat "$INIT_TMP")
if [ -z "$INIT_RESPONSE" ]; then
    echo -e "${RED}Error: Initialization failed — empty response${NC}" >&2
    rm -f "$INIT_TMP"
    exit 1
fi

# Save init response (contains unseal keys + root token)
if ! mv "$INIT_TMP" "$INIT_OUTPUT"; then
    echo -e "${RED}Error: OpenBao is initialized, but ${INIT_OUTPUT} could not be written.${NC}" >&2
    echo -e "${RED}  The unseal key and the root token are in ${INIT_TMP}. Move it to ${INIT_OUTPUT} and run this script again.${NC}" >&2
    exit 1
fi
chmod 600 "$INIT_OUTPUT"

# Extract values
UNSEAL_KEY=$(echo "$INIT_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin)['keys'][0])" 2>/dev/null \
    || echo "$INIT_RESPONSE" | grep -o '"keys":\["[^"]*"' | sed 's/"keys":\["//' | sed 's/"$//')
ROOT_TOKEN=$(echo "$INIT_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin)['root_token'])" 2>/dev/null \
    || echo "$INIT_RESPONSE" | grep -o '"root_token":"[^"]*"' | sed 's/"root_token":"//' | sed 's/"$//')

echo -e "${GREEN}[openbao-init]${NC} Initialization successful!"
echo "  Init output saved to: ${INIT_OUTPUT}"
echo ""
echo -e "  ${YELLOW}⚠ IMPORTANT: Keep ${INIT_OUTPUT} safe — it contains your unseal key and root token.${NC}"

# Unseal

echo -e "${YELLOW}[openbao-init]${NC} Unsealing OpenBao..."

# The key is given on stdin: an argument would show in the process list.
UNSEAL_RESPONSE=$(printf '{"key": "%s"}' "$UNSEAL_KEY" | curl -sf -X POST "${VAULT_ADDR}/v1/sys/unseal" \
    -H "Content-Type: application/json" \
    -d @-)

SEALED=$(echo "$UNSEAL_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin).get('sealed', True))" 2>/dev/null || echo "true")

if [ "$SEALED" = "False" ] || [ "$SEALED" = "false" ]; then
    echo -e "${GREEN}[openbao-init]${NC} OpenBao is now unsealed and ready!"
else
    echo -e "${RED}[openbao-init]${NC} Unseal may have failed. Check: curl ${VAULT_ADDR}/v1/sys/seal-status" >&2
fi

# Enable KV v2 secret engine

ensure_kv "$ROOT_TOKEN"

# Read-only token for AI-App

issue_aiapp_token "$ROOT_TOKEN"

# Summary

echo ""
echo "============================================================"
echo "  OpenBao initialization complete!"
echo "============================================================"
echo "  Init File  : ${INIT_OUTPUT}"
echo "  (Please keep this file safe. It contains your Root Token and Unseal Key)"
echo ""
echo "  Next: ./openbao-register-creds.sh  (puts the credentials into OpenBao)"
echo "  After container restart, run:"
echo "    ./openbao-unseal.sh"
echo "=================================================================="
