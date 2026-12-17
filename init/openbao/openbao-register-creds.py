#!/usr/bin/env python3
"""
AI-App Credential Registration

Decrypts ~/.aiapp/credentials.yaml.enc in memory and registers the
credentials into the OpenBao KV v2 secret engine, where AI-App reads them.

Follows cb-tumblebug's init/openbao/openbao-register-creds.py: the same
encrypted file format and the same order of looking for the decryption key.

Usage:
  uv run openbao-register-creds.py                      # Interactive
  uv run openbao-register-creds.py -y                   # Non-interactive
  uv run openbao-register-creds.py --key-file PATH      # Use key file for decryption
"""

import argparse
import json
import os
import subprocess
import sys
from getpass import getpass

import requests
import yaml
from colorama import Fore, Style
from colorama import init as colorama_init

# Initialize colorama
colorama_init(autoreset=True)

# Argument parsing

parser = argparse.ArgumentParser(
    description="Register AI-App credentials into OpenBao.",
    formatter_class=argparse.RawDescriptionHelpFormatter,
    epilog="""
Examples:
  %(prog)s                                # Interactive
  %(prog)s -y                             # Non-interactive (auto-confirm)
  %(prog)s --key-file /path/to/keyfile    # Use key file for decryption
    """,
)
parser.add_argument(
    "-y",
    "--yes",
    action="store_true",
    help="Automatically proceed without confirmation prompts",
)
parser.add_argument(
    "--key-file",
    type=str,
    default=None,
    help="Path to decryption key file (default: ~/.aiapp/.tmp_enc_key, then AIAPP_CRED_KEY, then prompt)",
)
parser.add_argument(
    "--init-output",
    type=str,
    default=None,
    help="Path to the OpenBao init output holding the root token (default: ~/.aiapp/openbao-init.json)",
)
args = parser.parse_args()

# Configuration

VAULT_ADDR = os.getenv("VAULT_ADDR", "http://localhost:8201")

# KV v2 path configuration
# Mount: "secret" (default KV v2 mount)
# Prefix: "aiapp" (the only path the AI-App token can read)
# CLI usage:  bao kv get secret/aiapp/dockerhub
# API path:   /v1/secret/data/aiapp/{source}  ("data" is KV v2 API convention)
KV_MOUNT = "secret"
SECRET_PREFIX = "aiapp"

# Only this holder is registered: AI-App reads one set of credentials.
HOLDER = "admin"

CRED_PATH = os.getenv("AIAPP_CRED_PATH") or os.path.join(os.path.expanduser("~"), ".aiapp")
ENC_FILE = os.path.join(CRED_PATH, "credentials.yaml.enc")
KEY_FILE = os.path.join(CRED_PATH, ".tmp_enc_key")
INIT_OUTPUT = args.init_output or os.path.join(CRED_PATH, "openbao-init.json")

# Decryption key from the environment (cb-tumblebug uses MULTI_INIT_PWD).
KEY_ENV = "AIAPP_CRED_KEY"


# Helper functions


def load_write_token():
    """Token used to write: VAULT_WRITE_TOKEN if set, else the root token saved by openbao-init.sh.

    VAULT_TOKEN in .env is the read-only token of AI-App and cannot write.
    """
    token = os.getenv("VAULT_WRITE_TOKEN", "")
    if token:
        return token
    if os.path.isfile(INIT_OUTPUT):
        try:
            with open(INIT_OUTPUT) as f:
                return json.load(f).get("root_token", "")
        except (OSError, ValueError):
            return ""
    return ""


def check_openbao_status():
    """Check OpenBao seal status. Returns (initialized, sealed) or exits on error."""
    try:
        resp = requests.get(f"{VAULT_ADDR}/v1/sys/seal-status", timeout=5)
        resp.raise_for_status()
        data = resp.json()
        return data["initialized"], data["sealed"]
    except requests.RequestException:
        print(Fore.RED + f"Cannot reach OpenBao at {VAULT_ADDR}.")
        print(Fore.YELLOW + "Start it with docker compose, then run openbao-init.sh.")
        sys.exit(1)


def decrypt_credentials(enc_file_path, key):
    """Decrypt credentials.yaml.enc using openssl. The plain text stays in memory."""
    try:
        # The key goes through the environment: an argument would show in
        # the process list of every user of the machine.
        result = subprocess.run(
            ["openssl", "enc", "-aes-256-cbc", "-d", "-pbkdf2", "-in", enc_file_path, "-pass", "env:AIAPP_CRED_OPENSSL_KEY"],
            capture_output=True,
            check=True,
            env={**os.environ, "AIAPP_CRED_OPENSSL_KEY": key},
        )
        return result.stdout.decode("utf-8"), None
    except subprocess.CalledProcessError as e:
        return None, f"Decryption error: {e.stderr.decode('utf-8').strip()}"
    except UnicodeDecodeError:
        return None, "Decryption error: wrong key"


def get_decrypted_content():
    """Decrypt credentials file using key file, environment variable or interactive password.

    Resolution order (same as cb-tumblebug):
      1. --key-file <path>  (explicit CLI argument)
      2. ~/.aiapp/.tmp_enc_key  (convention)
      3. AIAPP_CRED_KEY environment variable
      4. Interactive password prompt (up to 3 attempts)
    """
    # 1. Try explicit --key-file argument
    if args.key_file and os.path.isfile(args.key_file):
        with open(args.key_file) as kf:
            key = kf.read().strip()
        print(Fore.YELLOW + f"Using key from {args.key_file}")
        content, error = decrypt_credentials(ENC_FILE, key)
        if error is None:
            return content, True  # (content, used_key_file)
        print(Fore.RED + error)

    # 2. Try default .tmp_enc_key
    if os.path.isfile(KEY_FILE):
        with open(KEY_FILE) as kf:
            key = kf.read().strip()
        print(Fore.YELLOW + f"Using key from {KEY_FILE}")
        content, error = decrypt_credentials(ENC_FILE, key)
        if error is None:
            return content, True  # (content, used_key_file)
        print(Fore.RED + error)

    # 3. Check environment variable
    env_password = os.environ.get(KEY_ENV)
    if env_password:
        content, error = decrypt_credentials(ENC_FILE, env_password)
        if error is None:
            return content, False  # (content, used_key_file=False)
        print(Fore.YELLOW + f"Warning: Password in {KEY_ENV} failed to decrypt. Falling back to manual prompt.")

    # 4. Prompt for password (up to 3 attempts)
    for attempt in range(1, 4):
        try:
            password = getpass(f"Enter the password for credentials.yaml.enc (attempt {attempt}/3): ")
        except (EOFError, KeyboardInterrupt):
            print(Fore.RED + "\nNo password given. Save the key to the key file or set " + KEY_ENV + ".")
            sys.exit(1)
        content, error = decrypt_credentials(ENC_FILE, password)
        if error is None:
            return content, False  # (content, used_key_file=False)
        print(Fore.RED + error)

    print(Fore.RED + "Failed to decrypt after 3 attempts. Exiting.")
    sys.exit(1)


def register_credential(token, source, credentials):
    """Register the credential of one source (e.g. dockerhub) to OpenBao."""
    if not isinstance(credentials, dict):
        return source, "skip", "No credential values"

    # Keys are stored as written in the YAML. Empty values are left out.
    secret_data = {k: str(v) for k, v in credentials.items() if v}
    if not secret_data:
        return source, "skip", "No credential values"

    # KV v2 write path: /v1/{mount}/data/{prefix}/{name}
    url = f"{VAULT_ADDR}/v1/{KV_MOUNT}/data/{SECRET_PREFIX}/{source}"
    headers = {
        "X-Vault-Token": token,
        "Content-Type": "application/json",
    }
    try:
        resp = requests.post(url, json={"data": secret_data}, headers=headers, timeout=10)
        resp.raise_for_status()
        version = resp.json().get("data", {}).get("version", "?")
        return source, "ok", f"v{version}  ({len(secret_data)} keys)"
    except requests.RequestException as e:
        return source, "fail", str(e).split(":")[0]


def main():
    print(Style.BRIGHT + Fore.CYAN)
    print("=" * 60)
    print("  AI-App Credential Registration")
    print("=" * 60)
    print(Style.RESET_ALL)

    # Show configuration
    print(Fore.YELLOW + "Configuration")
    print(f" - {Fore.CYAN}VAULT_ADDR:{Fore.RESET} {VAULT_ADDR}")
    print(f" - {Fore.CYAN}CRED_FILE:{Fore.RESET} {ENC_FILE}")
    print(f" - {Fore.CYAN}KEY_FILE:{Fore.RESET} {KEY_FILE}")
    print()

    # Step 1: OpenBao status check
    print(Style.BRIGHT + "── OpenBao Status Check ──" + Style.RESET_ALL)
    initialized, sealed = check_openbao_status()
    if not initialized:
        print(Fore.RED + "OpenBao is not yet initialized.")
        print(Fore.YELLOW + "Run openbao-init.sh first.")
        sys.exit(1)
    if sealed:
        print(Fore.RED + "OpenBao is sealed.")
        print(Fore.YELLOW + "Run openbao-unseal.sh first.")
        sys.exit(1)
    print(Fore.GREEN + "OpenBao is initialized and unsealed. Ready.")
    print()

    # Step 2: Register credentials
    if not os.path.isfile(ENC_FILE):
        print(Fore.RED + f"{ENC_FILE} not found.")
        print(Fore.YELLOW + "Create it with genCredential.sh and encCredential.sh.")
        sys.exit(1)

    print(Style.BRIGHT + "── Credential Registration ──" + Style.RESET_ALL)

    token = load_write_token()
    if not token:
        print(Fore.RED + f"No token to write with: {INIT_OUTPUT} not found and VAULT_WRITE_TOKEN not set.")
        sys.exit(1)

    # If password is needed, it serves as confirmation (skip "proceed?" prompt)
    password_required = not args.key_file and not os.path.isfile(KEY_FILE) and not os.environ.get(KEY_ENV)
    if password_required:
        print(Fore.CYAN + "Enter the credential password to proceed...")
    print(Fore.CYAN + "Decrypting credentials...")
    decrypted_content, used_key_file = get_decrypted_content()
    print(Fore.GREEN + "Decryption successful!")
    print()

    # If key file was used (no password prompt), ask for confirmation
    if used_key_file and not args.yes:
        confirm = input(Fore.CYAN + "Proceed? (y/n): " + Style.RESET_ALL).lower()
        if confirm not in ("y", "yes"):
            print(Fore.GREEN + "Cancelled.")
            sys.exit(0)
        print()

    # Parse YAML
    try:
        data = yaml.safe_load(decrypted_content)
        cred_holders = data.get("credentialholder", {})
        if not cred_holders:
            print(Fore.RED + "No 'credentialholder' found in credentials YAML.")
            sys.exit(1)
    except Exception:
        print(Fore.RED + "Error parsing credentials YAML. Ensure the format is correct.")
        sys.exit(1)

    holder_creds = cred_holders.get(HOLDER)
    if not holder_creds:
        print(Fore.RED + f"No '{HOLDER}' holder found in credentials YAML.")
        sys.exit(1)
    for other in cred_holders:
        if other != HOLDER:
            print(Fore.YELLOW + f"Holder '{other}' is not registered: only '{HOLDER}' is used.")

    print(Fore.CYAN + "Registering credentials to OpenBao...")
    print()

    success_count = 0
    skip_count = 0
    fail_count = 0

    print(f" Holder: {Fore.MAGENTA}{HOLDER}{Style.RESET_ALL}")
    for source, credentials in holder_creds.items():
        name, status, message = register_credential(token, source, credentials)
        if status == "ok":
            print(f"  {Fore.GREEN}OK  {Style.RESET_ALL} {name:12s}  {message}")
            success_count += 1
        elif status == "skip":
            print(f"  {Fore.YELLOW}SKIP{Style.RESET_ALL} {name:12s}  ({message})")
            skip_count += 1
        else:
            print(f"  {Fore.RED}FAIL{Style.RESET_ALL} {name:12s}  {message}")
            fail_count += 1

    print()
    print(
        f"Results: {Fore.GREEN}{success_count} registered{Style.RESET_ALL}, "
        f"{Fore.YELLOW}{skip_count} skipped{Style.RESET_ALL}, "
        f"{Fore.RED}{fail_count} failed{Style.RESET_ALL}"
    )
    print()

    if fail_count > 0:
        print(Fore.RED + "Some credentials failed to register.")
        sys.exit(1)

    # Usage hint
    print("To verify a credential (prints the key names only):")
    print("  source .env")
    print(
        f'  curl -s -H "X-Vault-Token: $VAULT_TOKEN" {VAULT_ADDR}/v1/{KV_MOUNT}/data/{SECRET_PREFIX}/dockerhub '
        "| jq '.data.data | keys'"
    )
    print()


if __name__ == "__main__":
    main()
