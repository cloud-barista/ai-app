#!/usr/bin/env bash
# ==============================================================================
# # openbao-unseal.sh — Unseal OpenBao after container restart (persistent mode)
# ==============================================================================
#
# In persistent mode, OpenBao starts in a sealed state after every restart.
# This script checks the API for the actual state and acts accordingly:
#
#   Not initialized   → guide user to run openbao-init.sh
#   Already unsealed  → nothing to do
#   Sealed            → read unseal key from init output and unseal
#
# Usage:
#   ./openbao-unseal.sh
# ==============================================================================
#
# Help handling
if [[ "${1:-}" == "-h" ]] || [[ "${1:-}" == "--help" ]]; then
    echo "OpenBao Unseal Script"
    echo ""
    echo "Usage: openbao-unseal.sh [INIT_OUTPUT]"
    echo ""
    echo "Unseals a previously initialized OpenBao instance using"
    echo "stored unseal keys and provides usage hints."
    echo ""
    echo "Arguments:"
    echo "  INIT_OUTPUT     Path to initialization secrets (default: ~/.aiapp/openbao-init.json)"
    exit 0
fi

set -euo pipefail

VAULT_ADDR="${VAULT_ADDR:-http://localhost:8201}"

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color


# Unseal key and root token. Kept in the AI-App credential folder, outside the repository.
CRED_PATH="${AIAPP_CRED_PATH:-$HOME/.aiapp}"
if [ -z "${INIT_OUTPUT:-}" ]; then
    if [ "$#" -ge 1 ]; then
        INIT_OUTPUT="$1"
    else
        INIT_OUTPUT="${CRED_PATH}/openbao-init.json"
    fi
fi

echo -e "${YELLOW}[openbao-unseal]${NC} VAULT_ADDR=${VAULT_ADDR}"

# Wait for OpenBao to be reachable

echo -n "Waiting for OpenBao to be reachable..."
for i in $(seq 1 30); do
    if curl -sf "${VAULT_ADDR}/v1/sys/seal-status" -o /dev/null 2>/dev/null; then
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

# ── Check current state via API (source of truth) ────────────────────

SEAL_STATUS=$(curl -sf "${VAULT_ADDR}/v1/sys/seal-status")
INITIALIZED=$(echo "$SEAL_STATUS" | python3 -c "import sys,json; print(json.load(sys.stdin).get('initialized', False))" 2>/dev/null || echo "false")
SEALED=$(echo "$SEAL_STATUS" | python3 -c "import sys,json; print(json.load(sys.stdin).get('sealed', True))" 2>/dev/null || echo "true")

# State: Not initialized
if [ "$INITIALIZED" = "False" ] || [ "$INITIALIZED" = "false" ]; then
    echo -e "${YELLOW}[openbao-unseal]${NC} OpenBao is not yet initialized."
    echo "  Run openbao-init.sh first."
    exit 1
fi

# State: Already unsealed
if [ "$SEALED" = "False" ] || [ "$SEALED" = "false" ]; then
    echo -e "${GREEN}[openbao-unseal]${NC} OpenBao is already unsealed. Nothing to do."
    exit 0
fi

# State: Sealed — need unseal key from init output
if [ ! -f "$INIT_OUTPUT" ]; then
    echo -e "${RED}[openbao-unseal]${NC} OpenBao is sealed but ${INIT_OUTPUT} not found." >&2
    echo "  Cannot unseal without the key file." >&2
    exit 1
fi

# Unseal

UNSEAL_KEY=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["keys"][0])' "$INIT_OUTPUT" 2>/dev/null \
    || grep -o '"keys":\["[^"]*"' "$INIT_OUTPUT" | sed 's/"keys":\["//' | sed 's/"$//')

if [ -z "$UNSEAL_KEY" ]; then
    echo -e "${RED}Error: Could not extract unseal key from ${INIT_OUTPUT}${NC}" >&2
    exit 1
fi

echo -e "${YELLOW}[openbao-unseal]${NC} Unsealing..."

# The key is given on stdin: an argument would show in the process list.
UNSEAL_RESPONSE=$(printf '{"key": "%s"}' "$UNSEAL_KEY" | curl -sf -X POST "${VAULT_ADDR}/v1/sys/unseal" \
    -H "Content-Type: application/json" \
    -d @-)

SEALED=$(echo "$UNSEAL_RESPONSE" | python3 -c "import sys,json; print(json.load(sys.stdin).get('sealed', True))" 2>/dev/null || echo "true")

if [ "$SEALED" = "False" ] || [ "$SEALED" = "false" ]; then
    echo -e "${GREEN}[openbao-unseal]${NC} OpenBao is now unsealed and ready!"
else
    echo -e "${RED}[openbao-unseal]${NC} Unseal may require additional keys." >&2
    echo "  Check status: curl ${VAULT_ADDR}/v1/sys/seal-status" >&2
    exit 1
fi
