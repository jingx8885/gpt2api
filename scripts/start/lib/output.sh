#!/usr/bin/env bash

start_print_header() {
  start_log "=============================================="
  start_log " KleinAI one-click local stack"
  start_log "=============================================="
}

start_print_help() {
  cat <<EOF
KleinAI 本地完整服务栈启动脚本

使用方法:
  ./scripts/start.sh [选项]

选项:
  --help, -h       显示帮助
  --detach         启动后立即退出，不监听 Ctrl+C
  --no-wait        等价于 --detach
  --stop           停止本地服务栈后退出
  --provider-status 只检查当前 provider 模式，不启动或修改任何服务

默认行为:
  启动完整 Docker Compose 服务栈后保持前台运行。
  按 Ctrl+C 会执行 docker compose down，停止 MySQL、Redis、后端、前端和 Nginx。
EOF
}

start_provider_mode_for_key() {
  local key="$1"
  local default="$2"
  local raw

  if raw="$(start_env_file_value "${key}")" && [[ -n "${raw}" ]]; then
    start_provider_effective_mode "${raw}"
    return 0
  fi
  start_provider_effective_mode "${default}"
}

start_print_provider_row() {
  local label="$1"
  local key="$2"
  local default="$3"
  local raw
  local source
  local effective
  local lower

  if raw="$(start_env_file_value "${key}")"; then
    if [[ -z "${raw}" ]]; then
      raw="${default}"
      source="空值，按默认 ${default}"
    else
      source="来自 ${ENV_FILE}"
    fi
  else
    raw="${default}"
    source="未配置但默认 ${default}"
  fi

  effective="$(start_provider_effective_mode "${raw}")"
  lower="$(printf '%s' "${raw}" | tr '[:upper:]' '[:lower:]')"
  if [[ "${effective}" == "mock" && "${lower}" != "mock" && "${lower}" != "" ]]; then
    source="配置值 ${raw} 会按 mock 处理"
  fi

  printf '  %s: %s (%s)\n' "${label}" "${effective}" "${source}"
}

start_print_provider_status_body() {
  local gpt_mode
  local grok_mode

  gpt_mode="$(start_provider_mode_for_key KLEIN_PROVIDER_GPT mock)"
  grok_mode="$(start_provider_mode_for_key KLEIN_PROVIDER_GROK mock)"

  echo ""
  echo "Provider 模式:"
  start_print_provider_row "GPT 图片" KLEIN_PROVIDER_GPT mock
  start_print_provider_row "Grok 视频/文字" KLEIN_PROVIDER_GROK mock

  if [[ "${gpt_mode}" != "real" ]]; then
    cat <<EOF
  提醒: /create/image 当前会返回 mock 随机占位图，不会按 prompt 真实生图。
  开启真实图片生成:
    1. 编辑 ${ENV_FILE}
    2. 设置 KLEIN_PROVIDER_GPT=real
    3. 设置 KLEIN_GPT_BASE_URL=https://api.openai.com
    4. 重启服务: ./scripts/start.sh --stop && ./scripts/start.sh --detach
EOF
  else
    echo "  GPT 图片已启用真实 provider；仍需要账号池中有可用 GPT 账号。"
  fi

  if [[ "${grok_mode}" != "real" ]]; then
    echo "  Grok 视频/文字当前仍是 mock 或未启用真实 provider。"
  fi
}

start_print_provider_status() {
  start_log "Provider status"
  if [[ -f "${ENV_FILE}" ]]; then
    echo "Env file: ${ENV_FILE}"
  else
    echo "Env file: ${ENV_FILE} (missing; using compose defaults)"
  fi
  start_print_provider_status_body
}

start_print_summary() {
  start_log ""
  start_log "Stack started."
  start_compose ps
  start_print_provider_status_body

  cat <<EOF

访问地址:
  用户端        http://127.0.0.1:17080
                普通用户注册/登录、创建 API Key。不要用 admin/admin123 登录这里。
  管理后台      http://127.0.0.1:17088
                默认管理员 admin / admin123，登录后请立即修改密码。
  OpenAI API   http://127.0.0.1:17200/v1
  健康检查      http://127.0.0.1:17200/v1/health
  ChatGPT Token http://127.0.0.1:1455
                本地 OAuth helper，随 start.sh 启停，授权后把 token JSON 保存到桌面。

常用命令:
  ./scripts/start.sh --detach
  ./scripts/start.sh --stop
  ./scripts/start.sh --provider-status
  docker compose --env-file ${ENV_FILE} -f ${COMPOSE_FILE} -f ${START_COMPOSE_FILE} ps
  docker compose --env-file ${ENV_FILE} -f ${COMPOSE_FILE} -f ${START_COMPOSE_FILE} logs -f chatgpt-refresh-token
  docker compose --env-file ${ENV_FILE} -f ${COMPOSE_FILE} -f ${START_COMPOSE_FILE} logs -f openai
  docker compose --env-file ${ENV_FILE} -f ${COMPOSE_FILE} -f ${START_COMPOSE_FILE} up -d --no-deps --force-recreate nginx
  docker compose --env-file ${ENV_FILE} -f ${COMPOSE_FILE} -f ${START_COMPOSE_FILE} down

说明:
  ${ENV_FILE} 已被 Git 忽略，仅用于本地启动。
  本地启动使用 deploy/nginx-start 的 HTTP-only Nginx 配置，不依赖生产证书。
  如果端口页面反向或 /admin/api 返回 502，先执行上面的 force-recreate nginx 命令刷新本地网关。
  真实生产上线前必须替换密码、域名、TLS 证书、CORS 和 provider 配置。
EOF
}
