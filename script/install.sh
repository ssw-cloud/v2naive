#!/usr/bin/env bash
set -euo pipefail

REPO_URL="${REPO_URL:-https://github.com/ssw-cloud/v2naive.git}"
REPO_BRANCH="${REPO_BRANCH:-main}"
REPO_SLUG="${REPO_SLUG:-ssw-cloud/v2naive}"
INSTALL_DIR="${INSTALL_DIR:-/opt/v2naive}"
SRC_DIR="${SRC_DIR:-${INSTALL_DIR}/src}"
BIN_PATH="${BIN_PATH:-${INSTALL_DIR}/v2naive}"
CADDY_BIN_PATH="${CADDY_BIN_PATH:-${INSTALL_DIR}/caddy}"
CONFIG_DIR="${CONFIG_DIR:-/etc/v2naive}"
CONFIG_PATH="${CONFIG_PATH:-${CONFIG_DIR}/config.yml}"
SERVICE_NAME="${SERVICE_NAME:-v2naive}"
SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}.service"
LOG_DIR="${LOG_DIR:-/var/log/v2naive}"
LOGROTATE_PATH="/etc/logrotate.d/${SERVICE_NAME}"
STATE_DIR="${STATE_DIR:-/var/lib/v2naive}"
RELEASE_VERSION="${RELEASE_VERSION:-latest}"
GO_VERSION="${GO_VERSION:-1.26.9}"
MIN_GO_VERSION="${MIN_GO_VERSION:-1.26.0}"
XCADDY_VERSION="${XCADDY_VERSION:-v0.4.7}"
GO_BIN=""
BUILD_FROM_SOURCE=0
ENGINE="${ENGINE:-caddy}"
UPGRADE_ONLY=0
UNINSTALL_ONLY=0
PURGE=0
GITHUB_AUTH_TOKEN="${V2NAIVE_GITHUB_TOKEN:-${GITHUB_TOKEN:-}}"

API_HOST=""
API_KEY=""
NODE_IDS=()

usage() {
  cat <<'EOF'
Usage:
  bash install.sh --api-host https://panel.example.com --node-id 1 --api-key your-token
  bash install.sh --api-host https://panel.example.com --node-id 1,2,3 --api-key your-token
  bash install.sh --upgrade
  bash install.sh --uninstall

Optional flags:
  --upgrade
  --uninstall
  --purge
  --node-id ID[,ID...]
  --node-ids ID[,ID...]
  --version TAG
  --engine caddy|legacy
  --build-from-source
  --repo-url URL
  --repo-branch BRANCH
  --install-dir PATH
  --config-path PATH
  --service-name NAME
  --go-version VERSION

Private repository:
  Set V2NAIVE_GITHUB_TOKEN to a GitHub token with repo read access.
EOF
}

log() {
  echo "[v2naive] $*"
}

fail() {
  echo "[v2naive] ERROR: $*" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || fail "missing command: $1"
}

version_ge() {
  local current="$1"
  local minimum="$2"
  [[ "$(printf '%s\n%s\n' "$minimum" "$current" | sort -V | head -n1)" == "$minimum" ]]
}

github_curl() {
  local url="$1"
  local output="$2"
  local args=(-fL --connect-timeout 15 --retry 3)
  if [[ -n "$GITHUB_AUTH_TOKEN" ]]; then
    args+=(-H "Authorization: Bearer ${GITHUB_AUTH_TOKEN}")
    args+=(-H "X-GitHub-Api-Version: 2022-11-28")
  fi
  curl "${args[@]}" "$url" -o "$output"
}

git_with_auth() {
  if [[ -n "$GITHUB_AUTH_TOKEN" && "$REPO_URL" == https://github.com/* ]]; then
    git -c "http.https://github.com/.extraheader=AUTHORIZATION: bearer ${GITHUB_AUTH_TOKEN}" "$@"
    return
  fi
  git "$@"
}

trim() {
  local value="$1"
  value="${value#"${value%%[![:space:]]*}"}"
  value="${value%"${value##*[![:space:]]}"}"
  printf '%s' "$value"
}

node_id_exists() {
  local candidate="$1"
  local existing
  for existing in "${NODE_IDS[@]:-}"; do
    [[ -n "$existing" ]] || continue
    if [[ "$existing" == "$candidate" ]]; then
      return 0
    fi
  done
  return 1
}

add_node_ids() {
  local raw="$1"
  local item
  local -a parts=()
  IFS=',' read -r -a parts <<<"$raw"
  for item in "${parts[@]}"; do
    item="$(trim "$item")"
    [[ -n "$item" ]] || continue
    [[ "$item" =~ ^[0-9]+$ ]] || fail "invalid node id: ${item}"
    [[ "$item" -gt 0 ]] || fail "invalid node id: ${item}"
    if ! node_id_exists "$item"; then
      NODE_IDS+=("$item")
    fi
  done
}

node_ids_csv() {
  local joined=""
  local node_id
  for node_id in "${NODE_IDS[@]:-}"; do
    [[ -n "$node_id" ]] || continue
    if [[ -n "$joined" ]]; then
      joined+=","
    fi
    joined+="$node_id"
  done
  printf '%s' "$joined"
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --api-host)
        API_HOST="${2:-}"
        shift 2
        ;;
      --node-id|--node-ids)
        add_node_ids "${2:-}"
        shift 2
        ;;
      --api-key)
        API_KEY="${2:-}"
        shift 2
        ;;
      --repo-url)
        REPO_URL="${2:-}"
        shift 2
        ;;
      --version)
        RELEASE_VERSION="${2:-}"
        shift 2
        ;;
      --build-from-source)
        BUILD_FROM_SOURCE=1
        shift 1
        ;;
      --upgrade)
        UPGRADE_ONLY=1
        shift 1
        ;;
      --uninstall)
        UNINSTALL_ONLY=1
        shift 1
        ;;
      --purge)
        PURGE=1
        shift 1
        ;;
      --engine)
        ENGINE="${2:-}"
        shift 2
        ;;
      --repo-branch)
        REPO_BRANCH="${2:-}"
        shift 2
        ;;
      --install-dir)
        INSTALL_DIR="${2:-}"
        SRC_DIR="${INSTALL_DIR}/src"
        BIN_PATH="${INSTALL_DIR}/v2naive"
        CADDY_BIN_PATH="${INSTALL_DIR}/caddy"
        shift 2
        ;;
      --config-path)
        CONFIG_PATH="${2:-}"
        CONFIG_DIR="$(dirname "$CONFIG_PATH")"
        shift 2
        ;;
      --service-name)
        SERVICE_NAME="${2:-}"
        SERVICE_PATH="/etc/systemd/system/${SERVICE_NAME}.service"
        shift 2
        ;;
      --go-version)
        GO_VERSION="${2:-}"
        shift 2
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        fail "unknown argument: $1"
        ;;
    esac
  done

  if [[ "$UNINSTALL_ONLY" -eq 1 ]]; then
    return
  fi

  if [[ "$UPGRADE_ONLY" -eq 1 ]]; then
    [[ -f "$CONFIG_PATH" ]] || fail "--upgrade requires existing config: ${CONFIG_PATH}"
  else
    [[ -n "$API_HOST" ]] || fail "--api-host is required"
    [[ "${#NODE_IDS[@]}" -gt 0 ]] || fail "--node-id is required"
    [[ -n "$API_KEY" ]] || fail "--api-key is required"
  fi
  case "$ENGINE" in
    caddy|legacy)
      ;;
    *)
      fail "--engine must be caddy or legacy"
      ;;
  esac
}

uninstall_service() {
  need_cmd systemctl
  if systemctl list-unit-files "${SERVICE_NAME}.service" >/dev/null 2>&1 || [[ -f "$SERVICE_PATH" ]]; then
    systemctl disable --now "$SERVICE_NAME" >/dev/null 2>&1 || true
  fi
  rm -f "$SERVICE_PATH"
  systemctl daemon-reload
  systemctl reset-failed "$SERVICE_NAME" >/dev/null 2>&1 || true
}

uninstall_v2naive() {
  uninstall_service
  rm -f "$LOGROTATE_PATH"
  rm -rf "$INSTALL_DIR"

  if [[ "$PURGE" -eq 1 ]]; then
    rm -rf "$CONFIG_DIR" "$LOG_DIR" "$STATE_DIR"
    log "uninstalled and purged v2naive"
  else
    log "uninstalled v2naive; kept config, logs and state"
    log "kept config: ${CONFIG_DIR}"
    log "kept logs: ${LOG_DIR}"
    log "kept state: ${STATE_DIR}"
  fi
}

ensure_root() {
  if [[ "${EUID}" -ne 0 ]]; then
    fail "please run as root"
  fi
}

install_packages() {
  if command -v apt-get >/dev/null 2>&1; then
    export DEBIAN_FRONTEND=noninteractive
    apt-get update
    apt-get install -y curl git tar xz-utils ca-certificates
    return
  fi
  if command -v dnf >/dev/null 2>&1; then
    dnf install -y curl git tar xz ca-certificates
    return
  fi
  if command -v yum >/dev/null 2>&1; then
    yum install -y curl git tar xz ca-certificates
    return
  fi
  fail "unsupported package manager"
}

normalize_arch() {
  case "$(uname -m)" in
    x86_64|amd64)
      echo "amd64"
      ;;
    aarch64|arm64)
      echo "arm64"
      ;;
    *)
      fail "unsupported architecture: $(uname -m)"
      ;;
  esac
}

release_url() {
  local asset_name="$1"
  if [[ "$RELEASE_VERSION" == "latest" ]]; then
    echo "https://github.com/${REPO_SLUG}/releases/latest/download/${asset_name}"
    return
  fi
  echo "https://github.com/${REPO_SLUG}/releases/download/${RELEASE_VERSION}/${asset_name}"
}

download_patched_caddy_release() {
  local arch
  arch="$(normalize_arch)"
  local asset_name="v2naive_caddy_linux_${arch}.tar.gz"
  local url
  url="$(release_url "$asset_name")"
  local workdir
  workdir="$(mktemp -d /tmp/v2naive-caddy-release.XXXXXX)"
  local archive="${workdir}/${asset_name}"

  log "downloading patched naive caddy package ${asset_name}"
  if ! github_curl "$url" "$archive"; then
    rm -rf "$workdir"
    return 1
  fi

  tar -xzf "$archive" -C "$workdir"
  [[ -f "${workdir}/caddy" ]] || fail "release archive missing caddy binary"
  mkdir -p "$INSTALL_DIR"
  install -m 0755 "${workdir}/caddy" "$CADDY_BIN_PATH"
  rm -rf "$workdir"
}

download_release_binary() {
  local arch
  arch="$(normalize_arch)"
  local asset_name="v2naive_linux_${arch}.tar.gz"
  local url
  url="$(release_url "$asset_name")"
  local workdir
  workdir="$(mktemp -d /tmp/v2naive-release.XXXXXX)"
  local archive="${workdir}/${asset_name}"

  log "downloading release package ${asset_name}"
  if ! github_curl "$url" "$archive"; then
    rm -rf "$workdir"
    return 1
  fi

  tar -xzf "$archive" -C "$workdir"
  [[ -f "${workdir}/v2naive" ]] || fail "release archive missing v2naive binary"

  mkdir -p "$INSTALL_DIR"
  install -m 0755 "${workdir}/v2naive" "$BIN_PATH"
  rm -rf "$workdir"
}

ensure_go_env() {
  if [[ -z "${HOME:-}" ]]; then
    export HOME="/root"
  fi
  if [[ -z "${GOPATH:-}" ]]; then
    export GOPATH="${HOME}/go"
  fi
  if [[ -z "${GOMODCACHE:-}" ]]; then
    export GOMODCACHE="${GOPATH}/pkg/mod"
  fi
  if [[ -z "${GOCACHE:-}" ]]; then
    export GOCACHE="${HOME}/.cache/go-build"
  fi
  mkdir -p "$GOPATH" "$GOMODCACHE" "$GOCACHE"
}

ensure_go() {
  ensure_go_env
  local current=""
  if command -v go >/dev/null 2>&1; then
    current="$(go version | awk '{print $3}' | sed 's/^go//')"
  fi

  if [[ -n "$current" ]] && version_ge "$current" "$MIN_GO_VERSION"; then
    log "using existing Go ${current}"
    GO_BIN="$(command -v go)"
    return
  fi

  local arch
  arch="$(normalize_arch)"
  local tarball="go${GO_VERSION}.linux-${arch}.tar.gz"
  local url="https://go.dev/dl/${tarball}"
  local tmpfile
  tmpfile="$(mktemp /tmp/v2naive-go.XXXXXX.tar.gz)"

  log "installing Go ${GO_VERSION}"
  curl -fsSL "$url" -o "$tmpfile"
  rm -rf /usr/local/go
  tar -C /usr/local -xzf "$tmpfile"
  ln -sf /usr/local/go/bin/go /usr/local/bin/go
  rm -f "$tmpfile"
  need_cmd go
  GO_BIN="$(command -v go)"
}

sync_repo() {
  mkdir -p "$INSTALL_DIR"
  if [[ -d "${SRC_DIR}/.git" ]]; then
    log "updating repository"
    git_with_auth -C "$SRC_DIR" fetch --tags origin
    git_with_auth -C "$SRC_DIR" checkout "$REPO_BRANCH"
    git_with_auth -C "$SRC_DIR" reset --hard "origin/${REPO_BRANCH}"
  else
    rm -rf "$SRC_DIR"
    log "cloning repository"
    git_with_auth clone --depth 1 --branch "$REPO_BRANCH" "$REPO_URL" "$SRC_DIR"
  fi
}

build_binary() {
  log "building v2naive"
  mkdir -p "$INSTALL_DIR"
  (
    cd "$SRC_DIR"
    local version
    local commit
    version="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
    commit="$(git rev-parse HEAD 2>/dev/null || echo unknown)"
    "$GO_BIN" build -trimpath -ldflags="-s -w -X github.com/ssw-cloud/v2naive/internal/version.Version=${version} -X github.com/ssw-cloud/v2naive/internal/version.Commit=${commit}" -o "$BIN_PATH" .
  )
  chmod 0755 "$BIN_PATH"
}

build_naive_caddy() {
  ensure_go
  sync_repo
  local gopath
  local caddy_version_file="${SRC_DIR}/runtime/CADDY_VERSION"
  local caddy_bbr_patch="${SRC_DIR}/runtime/caddy-sing-quic-bbrv1.patch"
  local caddy_idle_patch="${SRC_DIR}/runtime/caddy-read-idle-timeout.patch"
  local caddy_version
  local caddy_source_dir
  gopath="$("$GO_BIN" env GOPATH)"
  [[ -d "${SRC_DIR}/runtime/forwardproxy" ]] || fail "missing local forwardproxy runtime sources"
  [[ -f "$caddy_version_file" ]] || fail "missing Caddy runtime version: ${caddy_version_file}"
  [[ -f "$caddy_bbr_patch" ]] || fail "missing Caddy runtime patch: ${caddy_bbr_patch}"
  [[ -f "$caddy_idle_patch" ]] || fail "missing Caddy runtime patch: ${caddy_idle_patch}"
  caddy_version="$(trim "$(<"$caddy_version_file")")"
  [[ -n "$caddy_version" ]] || fail "empty Caddy runtime version"
  caddy_source_dir="$(mktemp -d /tmp/v2naive-caddy-source.XXXXXX)"

  log "building naive caddy runtime ${caddy_version} with v2.11.7-naive2 patches"
  "$GO_BIN" install "github.com/caddyserver/xcaddy/cmd/xcaddy@${XCADDY_VERSION}"
  if ! git clone --quiet --depth 1 --branch "$caddy_version" https://github.com/caddyserver/caddy.git "$caddy_source_dir"; then
    rm -rf "$caddy_source_dir"
    fail "failed to clone Caddy ${caddy_version}"
  fi
  if ! git -C "$caddy_source_dir" apply --index --unidiff-zero "$caddy_bbr_patch" "$caddy_idle_patch"; then
    rm -rf "$caddy_source_dir"
    fail "failed to apply naive runtime patches to Caddy ${caddy_version}"
  fi
  mkdir -p "$INSTALL_DIR"
  if ! (
    cd "$INSTALL_DIR"
    "${gopath}/bin/xcaddy" build "$caddy_version" \
      --output "$CADDY_BIN_PATH" \
      --replace "github.com/caddyserver/caddy/v2=${caddy_source_dir}" \
      --with github.com/caddyserver/forwardproxy="${SRC_DIR}/runtime/forwardproxy"
  ); then
    rm -rf "$caddy_source_dir"
    fail "failed to build Caddy ${caddy_version}"
  fi
  rm -rf "$caddy_source_dir"
  chmod 0755 "$CADDY_BIN_PATH"
}

install_caddy() {
  if [[ "$ENGINE" != "caddy" ]]; then
    return
  fi
  if [[ "$BUILD_FROM_SOURCE" -eq 0 ]] && download_patched_caddy_release; then
    log "installed patched naive caddy from GitHub release"
    return
  fi
  if [[ "$BUILD_FROM_SOURCE" -eq 0 ]]; then
    log "patched naive caddy release not available, falling back to source build"
  fi
  build_naive_caddy
}

install_binary() {
  if [[ "$BUILD_FROM_SOURCE" -eq 0 ]] && download_release_binary; then
    log "installed from GitHub release"
    return
  fi

  if [[ "$BUILD_FROM_SOURCE" -eq 0 ]]; then
    log "release package not available, falling back to source build"
  fi
  ensure_go
  sync_repo
  build_binary
}

write_config() {
  mkdir -p "$CONFIG_DIR" "$LOG_DIR" "$STATE_DIR"
  touch "${LOG_DIR}/v2naive.log"

  if [[ -f "$CONFIG_PATH" ]]; then
    cp "$CONFIG_PATH" "${CONFIG_PATH}.bak.$(date +%s)"
  fi

  cat >"$CONFIG_PATH" <<EOF
Log:
  Level: info
  Output: ${LOG_DIR}/v2naive.log

Runtime:
  Engine: ${ENGINE}
  CaddyPath: ${CADDY_BIN_PATH}
  WorkingDir: ${STATE_DIR}
  AdminPortBase: 22019

Nodes:
EOF

  local node_id
  for node_id in "${NODE_IDS[@]}"; do
    cat >>"$CONFIG_PATH" <<EOF
  - ApiHost: "${API_HOST}"
    NodeID: ${node_id}
    ApiKey: "${API_KEY}"
    Timeout: 15
    RetryCount: 2
EOF
  done
}

write_service() {
  cat >"$SERVICE_PATH" <<EOF
[Unit]
Description=v2naive service
After=network.target

[Service]
Type=simple
WorkingDirectory=${INSTALL_DIR}
ExecStart=${BIN_PATH} -config ${CONFIG_PATH}
Restart=always
RestartSec=5
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
}

write_logrotate() {
  cat >"$LOGROTATE_PATH" <<EOF
${LOG_DIR}/*.log {
  daily
  rotate 1
  size 50M
  missingok
  notifempty
  copytruncate
}
EOF
}

start_service() {
  need_cmd systemctl
  systemctl daemon-reload
  systemctl enable --now "$SERVICE_NAME"
  systemctl restart "$SERVICE_NAME"
  systemctl --no-pager --full status "$SERVICE_NAME" || true
}

main() {
  parse_args "$@"
  ensure_root
  if [[ "$UNINSTALL_ONLY" -eq 1 ]]; then
    uninstall_v2naive
    return
  fi
  install_packages
  install_binary
  install_caddy
  if [[ "$UPGRADE_ONLY" -eq 0 ]]; then
    write_config
  fi
  write_service
  write_logrotate
  start_service
  if [[ "$UPGRADE_ONLY" -eq 1 ]]; then
    log "upgraded successfully"
  else
    log "installed successfully"
    log "node ids: $(node_ids_csv)"
  fi
  log "config: ${CONFIG_PATH}"
  log "service: ${SERVICE_NAME}"
}

main "$@"
