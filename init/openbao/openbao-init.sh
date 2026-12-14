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
        awk -v k="$key" -v v="$value" 'index($0, k "=") == 1 { print k "=" v; next } { print }' "$file" > "$tmp"
        cat "$tmp" > "$file"
        rm -f "$tmp"
    else
        echo "${key}=${value}" >> "$file"
    fi
}

# issue_aiapp_token ROOT_TOKEN — write the read-only policy, create a token with it,
# and put the token in .env as VAULT_TOKEN.
issue_aiapp_token() {
    local root_token="$1" response token
    curl -sf -X PUT "${VAULT_ADDR}/v1/sys/policies/acl/${AIAPP_POLICY_NAME}" \
        -H "X-Vault-Token: ${root_token}" \
        -H "Content-Type: application/json" \
        -d "{\"policy\": \"path \\\"${AIAPP_SECRET_PATH}\\\" { capabilities = [\\\"read\\\"] }\"}" > /dev/null
    response=$(curl -sf -X POST "${VAULT_ADDR}/v1/auth/token/create" \
        -H "X-Vault-Token: ${root_token}" \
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

echo -e "${YELLOW}[openbao-init]${NC} Initializing OpenBao (1 key share, threshold 1)..."

# Initialize with 1 key share and threshold 1 for simplicity.
# For production, increase key_shares and key_threshold.
INIT_RESPONSE=$(curl -sf -X POST "${VAULT_ADDR}/v1/sys/init" \
    -H "Content-Type: application/json" \
    -d '{"secret_shares": 1, "secret_threshold": 1}')

if [ -z "$INIT_RESPONSE" ]; then
    echo -e "${RED}Error: Initialization failed — empty response${NC}" >&2
    exit 1
fi

# Save init response (contains unseal keys + root token)
mkdir -p "$(dirname "$INIT_OUTPUT")"
chmod 700 "$(dirname "$INIT_OUTPUT")"
umask 077
echo "$INIT_RESPONSE" | python3 -m json.tool > "$INIT_OUTPUT" 2>/dev/null \
    || echo "$INIT_RESPONSE" > "$INIT_OUTPUT"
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

UNSEAL_RESPONSE=$(curl -sf -X POST "${VAULT_ADDR}/v1/sys/unseal" \
    -H "Content-Type: application/json" \
    -d "{\"key\": \"${UNSEAL_KEY}\"}")

SEALED=$(echo "$UNSEAL_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin).get('sealed', True))" 2>/dev/null || echo "true")

if [ "$SEALED" = "False" ] || [ "$SEALED" = "false" ]; then
    echo -e "${GREEN}[openbao-init]${NC} OpenBao is now unsealed and ready!"
else
    echo -e "${RED}[openbao-init]${NC} Unseal may have failed. Check: curl ${VAULT_ADDR}/v1/sys/seal-status" >&2
fi

# Enable KV v2 secret engine

echo -e "${YELLOW}[openbao-init]${NC} Verifying KV v2 secret engine at secret/..."

# In persistent mode, the 'secret/' KV v2 mount is enabled by default.
# Verify it exists.
MOUNTS=$(curl -sf -H "X-Vault-Token: ${ROOT_TOKEN}" "${VAULT_ADDR}/v1/sys/mounts" 2>/dev/null || echo "{}")
if echo "$MOUNTS" | grep -q '"secret/"'; then
    echo -e "${GREEN}[openbao-init]${NC} KV v2 secret engine is available at secret/"
else
    echo -e "${YELLOW}[openbao-init]${NC} Enabling KV v2 secret engine at secret/..."
    curl -sf -X POST "${VAULT_ADDR}/v1/sys/mounts/secret" \
        -H "X-Vault-Token: ${ROOT_TOKEN}" \
        -H "Content-Type: application/json" \
        -d '{"type": "kv", "options": {"version": "2"}}' > /dev/null
    echo -e "${GREEN}[openbao-init]${NC} KV v2 enabled at secret/"
fi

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
