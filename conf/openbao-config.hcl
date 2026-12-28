# OpenBao server configuration for AI-App
#
# This configuration uses file-based persistent storage.
# Data survives container restarts via the Docker volume (openbao-data).
# AI-App initializes and unseals this OpenBao itself.
#
# Reference: https://openbao.org/docs/configuration/

# Persistent storage backend
storage "file" {
  path = "/openbao/data"
}

# TCP listener (TLS disabled for local development)
listener "tcp" {
  address     = "0.0.0.0:8200"
  tls_disable = true
}

# API address for self-reference
api_addr = "http://0.0.0.0:8200"

# Disable mlock for container compatibility
disable_mlock = true

# Enable Web UI (requires UI-enabled binary)
ui = true
