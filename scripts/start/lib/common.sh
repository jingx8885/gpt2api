#!/usr/bin/env bash

START_WAIT_FOR_CTRL_C=true
START_STOP_ONLY=false
START_SHOW_HELP=false
START_PROVIDER_STATUS_ONLY=false
START_CLEANED_UP=false

start_init_context() {
  ROOT_DIR="$1"
  DEPLOY_DIR="${ROOT_DIR}/deploy"
  ENV_DIR="${DEPLOY_DIR}/env"
  ENV_FILE="${ENV_DIR}/.env.local"
  COMPOSE_FILE="${DEPLOY_DIR}/docker-compose.yml"
  START_COMPOSE_FILE="${DEPLOY_DIR}/docker-compose.start.yml"
  MIGRATION_INIT="${DEPLOY_DIR}/mysql-init/01-run-migrations.sh"
}

start_log() {
  printf '\033[1;36m%s\033[0m\n' "$*"
}

start_warn() {
  printf '\033[1;33m%s\033[0m\n' "$*"
}

start_die() {
  printf '\033[1;31mERROR: %s\033[0m\n' "$*" >&2
  exit 1
}

start_need_cmd() {
  command -v "$1" >/dev/null 2>&1 || start_die "missing command: $1"
}

start_parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --help|-h)
        START_SHOW_HELP=true
        shift
        ;;
      --detach|--no-wait)
        START_WAIT_FOR_CTRL_C=false
        shift
        ;;
      --stop)
        START_STOP_ONLY=true
        START_WAIT_FOR_CTRL_C=false
        shift
        ;;
      --provider-status)
        START_PROVIDER_STATUS_ONLY=true
        START_WAIT_FOR_CTRL_C=false
        shift
        ;;
      *)
        start_die "unknown option: $1 (use --help)"
        ;;
    esac
  done
}
