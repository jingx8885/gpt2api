#!/usr/bin/env bash

start_require_docker() {
  start_need_cmd docker
  docker compose version >/dev/null 2>&1 || start_die "docker compose is not available"
}

start_require_compose_files() {
  [[ -f "${COMPOSE_FILE}" ]] || start_die "missing compose file: ${COMPOSE_FILE}"
  [[ -f "${START_COMPOSE_FILE}" ]] || start_die "missing compose override: ${START_COMPOSE_FILE}"
  [[ -f "${MIGRATION_INIT}" ]] || start_die "missing MySQL init script: ${MIGRATION_INIT}"

  if [[ "${START_STOP_ONLY}" == true && ! -f "${ENV_FILE}" ]]; then
    start_die "missing env file: ${ENV_FILE}; nothing to stop"
  fi
}

start_resolve_deploy_path() {
  local raw="$1"

  case "${raw}" in
    /*)
      printf '%s' "${raw}"
      ;;
    ~/*)
      printf '%s/%s' "${HOME}" "${raw#~/}"
      ;;
    *)
      printf '%s/%s' "${DEPLOY_DIR}" "${raw}"
      ;;
  esac
}

start_fix_local_permissions() {
  if [[ ! -x "${MIGRATION_INIT}" ]]; then
    start_warn "Making MySQL init script executable: ${MIGRATION_INIT}"
    chmod +x "${MIGRATION_INIT}" || start_die "failed to chmod +x ${MIGRATION_INIT}"
  fi

  local storage_host_dir
  storage_host_dir="$(start_env_file_value KLEIN_STORAGE_HOST_DIR || printf '../storage')"
  storage_host_dir="$(start_resolve_deploy_path "${storage_host_dir}")"
  mkdir -p "${storage_host_dir}/public" || start_die "failed to create storage dir: ${storage_host_dir}/public"
}
