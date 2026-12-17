#!/bin/bash

# Define colors for output
RED='\033[0;31m'
LGREEN='\033[1;32m'
PURPLE='\033[0;35m'
NC='\033[0m' # No Color
CYAN='\033[0;36m'
YELLOW='\033[1;33m'

CRED_FILE_NAME="credentials.yaml"
CRED_PATH="${AIAPP_CRED_PATH:-$HOME/.aiapp}"
FILE_PATH="$CRED_PATH/$CRED_FILE_NAME"
ENCRYPTED_FILE="$FILE_PATH.enc"
TEMP_DECRYPTED_FILE="$FILE_PATH.tmp"
KEY_FILE="$CRED_PATH/.tmp_enc_key"

# Check if OpenSSL is installed
if ! command -v openssl &> /dev/null; then
    echo -e "\n${RED}OpenSSL is not installed. Installation guide:${NC}"
    echo -e "${LGREEN}Ubuntu/Debian:${NC} sudo apt-get install openssl"
    echo -e "${LGREEN}CentOS/RHEL:${NC} sudo yum install openssl"
    echo -e "${LGREEN}Fedora:${NC} sudo dnf install openssl"
    echo -e "${LGREEN}Arch Linux:${NC} sudo pacman -S openssl\n"
    exit 1
fi

# Check if the file is already decrypted
if [ -f "$FILE_PATH" ]; then
    echo -e "\n${RED}The file is already decrypted.${NC}\n"
    exit 0
fi

# Something that is not a file there would take the decrypted file inside it.
if [ -e "$FILE_PATH" ]; then
    echo -e "\n${RED}$FILE_PATH exists and is not a file. Move it away and retry.${NC}\n"
    exit 1
fi

# Check if the encrypted file exists
if [ ! -f "$ENCRYPTED_FILE" ]; then
    echo -e "\n${RED}The encrypted file does not exist: ${CYAN}$ENCRYPTED_FILE${NC}\n"
    exit 1
fi

# Prompt for password or use the key file
if [ -f "$KEY_FILE" ]; then
    AIAPP_CRED_DECRYPT_KEY=$(cat "$KEY_FILE")
    echo -e "\n${YELLOW}Using the temporary key file for decryption: ${CYAN}$KEY_FILE${NC}"
    echo -e "${RED}Warning: It is not recommended to use temporary key file continuously. Please manage the key securely and delete the file after use.${NC}"
else
    read -sp "Enter the password: " PASSWORD
    echo

    if [ -z "$PASSWORD" ]; then
        echo -e "\n${RED}Password is required.${NC}\n"
        exit 1
    fi

    # Use the entered password
    AIAPP_CRED_DECRYPT_KEY=$PASSWORD
fi

# Decrypt the file to a temporary file, suppressing OpenSSL error messages
# The key goes to openssl through the environment, not as an argument.
export AIAPP_CRED_DECRYPT_KEY
DECRYPT_OUTPUT=$(umask 077; openssl enc -aes-256-cbc -d -pbkdf2 -in "$ENCRYPTED_FILE" -out "$TEMP_DECRYPTED_FILE" -pass env:AIAPP_CRED_DECRYPT_KEY 2>&1)

# Check if decryption was successful
if [ $? -eq 0 ]; then
    # The encrypted file is deleted only once the decrypted one is in place.
    if ! mv "$TEMP_DECRYPTED_FILE" "$FILE_PATH" || [ ! -f "$FILE_PATH" ]; then
        echo -e "\n${RED}Could not write $FILE_PATH. The encrypted file is kept.${NC}\n"
        rm -f "$TEMP_DECRYPTED_FILE"
        exit 1
    fi
    rm "$ENCRYPTED_FILE"
    echo -e "\n${LGREEN}File successfully decrypted: ${CYAN}$FILE_PATH${NC}"
    echo -e "(Encrypted file deleted: $ENCRYPTED_FILE)\n"
else
    echo -e "\n${RED}Failed to decrypt the file. Exiting.${NC}\n"
    if [ -f "$KEY_FILE" ]; then
        echo -e "${RED}Failed to decrypt the file using the key file. Please delete the key file and retry with manual password input.${NC}"
    fi
    echo -e "${RED}log: ${DECRYPT_OUTPUT}${NC}\n"
    rm -f "$TEMP_DECRYPTED_FILE"  # Remove the temporary file if decryption failed
    exit 1
fi

