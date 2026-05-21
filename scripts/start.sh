#!/usr/bin/env bash

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
START_LIB_DIR="${ROOT_DIR}/scripts/start/lib"

source "${START_LIB_DIR}/common.sh"
source "${START_LIB_DIR}/env.sh"
source "${START_LIB_DIR}/preflight.sh"
source "${START_LIB_DIR}/compose.sh"
source "${START_LIB_DIR}/output.sh"

main() {
  start_init_context "${ROOT_DIR}"
  start_parse_args "$@"

  if [[ "${START_SHOW_HELP}" == true ]]; then
    start_print_help
    exit 0
  fi

  if [[ "${START_PROVIDER_STATUS_ONLY}" == true ]]; then
    start_print_provider_status
    exit 0
  fi

  start_require_docker
  start_require_compose_files

  if [[ "${START_STOP_ONLY}" == true ]]; then
    start_stop_stack
    exit 0
  fi

  start_print_header
  start_ensure_env_file
  start_fix_local_permissions
  start_install_signal_handlers
  start_stack
  start_print_summary
  start_wait_for_ctrl_c
}

main "$@"
