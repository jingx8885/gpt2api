#!/usr/bin/env bash

start_compose() {
  docker compose --env-file "${ENV_FILE}" -f "${COMPOSE_FILE}" -f "${START_COMPOSE_FILE}" "$@"
}

start_stack() {
  start_log ""
  start_log "Starting Docker Compose stack..."
  start_compose up -d --build

  start_log ""
  start_log "Refreshing local Nginx gateway..."
  start_compose up -d --no-deps --force-recreate nginx
}

start_stop_stack() {
  start_warn "Stopping KleinAI local stack..."
  start_compose down
}

start_cleanup() {
  local exit_code="${1:-130}"

  if [[ "${START_CLEANED_UP}" == true ]]; then
    exit "${exit_code}"
  fi
  START_CLEANED_UP=true
  trap - INT TERM HUP

  echo ""
  start_warn "收到退出信号，正在停止 KleinAI 本地服务栈..."
  start_stop_stack || true
  exit "${exit_code}"
}

start_install_signal_handlers() {
  trap 'start_cleanup 130' INT
  trap 'start_cleanup 143' TERM HUP
}

start_wait_for_ctrl_c() {
  if [[ "${START_WAIT_FOR_CTRL_C}" != true ]]; then
    return 0
  fi

  echo ""
  start_log "KleinAI 本地服务栈正在前台守护，按 Ctrl+C 停止所有容器。"
  while true; do
    sleep 86400 &
    wait $! || true
  done
}
