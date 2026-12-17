#!/bin/bash

RED='\033[0;31m'
LGREEN='\033[1;32m'
PURPLE='\033[0;35m'
NC='\033[0m' # No Color

SCRIPT_DIR=$(cd $(dirname "$0") && pwd)

CONF_PATH="$SCRIPT_DIR"
TEMPLATE_FILE_NAME="template.credentials.yaml"

CRED_FILE_NAME="credentials.yaml"
CRED_PATH="${AIAPP_CRED_PATH:-$HOME/.aiapp}"
if [ ! -d "$CRED_PATH" ]; then
    mkdir -p "$CRED_PATH"
    chmod 700 "$CRED_PATH"
fi

echo
echo ==========================================================
echo "[Info]"
echo ==========================================================
echo -e "This script generates ${RED}${CRED_FILE_NAME}${NC} file for AI-App credentials"
echo
echo -e "- Copy template ${CONF_PATH}/${LGREEN}${TEMPLATE_FILE_NAME} ${NC}"
echo -e "-   to ${CRED_PATH}/${RED}${CRED_FILE_NAME} ${NC}"
echo

while true; do
    read -p 'Do you want to proceed ? (y/n) : ' CHECKPROCEED
    case $CHECKPROCEED in
    [Yy]*)
        break
        ;;
    [Nn]*)
        echo
        echo "Stop $0 See you soon :)"
        exit 1
        ;;
    *)
        echo "Please answer yes or no."
        ;;
    esac
done

echo
echo -e "Copying.. (if you don't want overwrite, type ${RED}[n] or [no]${NC}) ${RED}"
cp -i ${CONF_PATH}/${TEMPLATE_FILE_NAME} ${CRED_PATH}/${CRED_FILE_NAME}
chmod 600 ${CRED_PATH}/${CRED_FILE_NAME}
echo -e "${NC}"
# Only the template is shown. A file that was kept may hold an account
# already, which must not be printed.
if cmp -s ${CONF_PATH}/${TEMPLATE_FILE_NAME} ${CRED_PATH}/${CRED_FILE_NAME}; then
    echo -e "Current contents of ${CRED_PATH}/${RED}${CRED_FILE_NAME} ${PURPLE}"
    cat ${CRED_PATH}/${CRED_FILE_NAME}
    echo -e "${NC}"
else
    echo -e "${CRED_PATH}/${RED}${CRED_FILE_NAME}${NC} was kept as it is. Its contents are not shown."
fi

echo
echo ==========================================================
echo "[What's next]"
echo ==========================================================
echo -e "Edit ${RED}${CRED_FILE_NAME} ${NC}file to add your credentials, then run encCredential.sh"
echo
echo -e "Ex) vi ${CRED_PATH}/${RED}${CRED_FILE_NAME} ${NC}"
echo -e "Ex) nano ${CRED_PATH}/${RED}${CRED_FILE_NAME} ${NC}"
echo