#!/bin/sh

set -eu

credential_helper=$GITEA_CREDENTIAL_HELPER
ssh_command=$GITEA_SSH_COMMAND
ca_bundle=$GITEA_CA_BUNDLE

if command -v git >/dev/null 2>&1; then
  if [ "${GITEA_REFRESH_GIT_ACCESS:-false}" != true ]; then
    git config --global user.name "$GITEA_GIT_USER_NAME"
    git config --global user.email "$GITEA_GIT_USER_EMAIL"
    git config --global --add safe.directory "$GITEA_WORKSPACE"
  fi
  git config --global --replace-all "credential.$GITEA_URL.helper" ''
  git config --global --add "credential.$GITEA_URL.helper" "$credential_helper"
  git config --global core.sshCommand "$ssh_command"
  case ${GITEA_URL:-} in
  https://*) git config --global "http.$GITEA_URL/.sslCAInfo" "$ca_bundle" ;;
  http://*) git config --global --unset-all "http.$GITEA_URL/.sslCAInfo" 2>/dev/null || true ;;
  esac
  exit 0
fi

[ "${GITEA_REFRESH_GIT_ACCESS:-false}" != true ] || exit 0

quote_git_config_value() {
  case $1 in
  *'
'*)
    echo "Git configuration value contains a newline" >&2
    exit 1
    ;;
  esac
  printf '"%s"' "$(printf '%s' "$1" | sed 's/[\\"]/\\&/g')"
}

{
  printf '\n[user]\n\tname = %s\n' "$(quote_git_config_value "$GITEA_GIT_USER_NAME")"
  printf '\temail = %s\n' "$(quote_git_config_value "$GITEA_GIT_USER_EMAIL")"
  printf '[safe]\n\tdirectory = %s\n' "$(quote_git_config_value "$GITEA_WORKSPACE")"
  printf '[credential %s]\n\thelper =\n\thelper = %s\n' "$(quote_git_config_value "$GITEA_URL")" "$(quote_git_config_value "$credential_helper")"
  printf '[core]\n\tsshCommand = %s\n' "$(quote_git_config_value "$ssh_command")"
  case ${GITEA_URL:-} in
  https://*) printf '[http %s]\n\tsslCAInfo = %s\n' "$(quote_git_config_value "$GITEA_URL/")" "$(quote_git_config_value "$ca_bundle")" ;;
  esac
} >>"$HOME/.gitconfig"
