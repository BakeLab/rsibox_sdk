#!/bin/sh
set -eu

PORT="${1:-8888}"
WORKSPACE="${2:-/root/workspace}"
INSTALL_MODE="${3:-auto}"
SERVER_KIND="${4:-server}"
EXPLICIT_PYTHON="${5:-}"

case "$PORT" in
  ''|*[!0-9]*)
    echo "Invalid Jupyter port: $PORT" >&2
    exit 1
    ;;
esac
if [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
  echo "Jupyter port out of range: $PORT" >&2
  exit 1
fi

case "$WORKSPACE" in
  /*) ;;
  *)
    echo "Jupyter workspace must be an absolute path: $WORKSPACE" >&2
    exit 1
    ;;
esac

if [ "$INSTALL_MODE" != "auto" ] && [ "$INSTALL_MODE" != "no-install" ]; then
  echo "Invalid install mode: $INSTALL_MODE" >&2
  exit 1
fi

if [ "$SERVER_KIND" != "server" ] && [ "$SERVER_KIND" != "lab" ]; then
  echo "Invalid server kind: $SERVER_KIND" >&2
  exit 1
fi

if [ -n "$EXPLICIT_PYTHON" ]; then
  case "$EXPLICIT_PYTHON" in
    /*) ;;
    *)
      echo "Python path must be absolute: $EXPLICIT_PYTHON" >&2
      exit 1
      ;;
  esac
fi

STATE_DIR="/run/rsibox-jupyter"
mkdir -p "$STATE_DIR"
chmod 700 "$STATE_DIR"

TOKEN_FILE="$STATE_DIR/port-${PORT}.token"
LOG_FILE="$STATE_DIR/port-${PORT}.log"
PID_FILE="$STATE_DIR/port-${PORT}.pid"
LOCK_FILE="$STATE_DIR/port-${PORT}.lock"

exec 9>"$LOCK_FILE"
if command -v flock >/dev/null 2>&1; then
  flock -x 9
fi

valid_hex_token() {
  tok="$1"
  case "$tok" in
    *[!0-9a-f]*) return 1 ;;
  esac
  [ "${#tok}" -eq 64 ]
}

check_health() {
  probe_token="$1"
  if command -v curl >/dev/null 2>&1; then
    code="$(
      printf 'header = "Authorization: token %s"\n' "$probe_token" |
        curl -sS --config - --connect-timeout 2 --max-time 5 -o /dev/null -w '%{http_code}' "http://127.0.0.1:${PORT}/api/status" 2>/dev/null || true
    )"
    [ "$code" = "200" ]
    return $?
  fi
  if command -v python3 >/dev/null 2>&1; then
    RSIBOX_PROBE_TOKEN="$probe_token" RSIBOX_PROBE_PORT="$PORT" python3 -c '
import os, sys, urllib.request
req = urllib.request.Request(
    "http://127.0.0.1:" + os.environ["RSIBOX_PROBE_PORT"] + "/api/status",
    headers={"Authorization": "token " + os.environ["RSIBOX_PROBE_TOKEN"]},
)
try:
    with urllib.request.urlopen(req, timeout=5) as resp:
        sys.exit(0 if resp.status == 200 else 1)
except Exception:
    sys.exit(1)
'
    return $?
  fi
  return 1
}

# Idempotent re-attach: reuse an existing healthy server and its token without
# disturbing active kernels or GPU memory allocations.
if [ -r "$TOKEN_FILE" ]; then
  EXISTING_TOKEN="$(tr -d '\r\n' < "$TOKEN_FILE")"
  if valid_hex_token "$EXISTING_TOKEN" && check_health "$EXISTING_TOKEN"; then
    mkdir -p "$WORKSPACE"
    printf '\nRSIBOX_JUPYTER_READY {"token":"%s","reused":true}\n' "$EXISTING_TOKEN"
    exit 0
  fi
fi

IMPORT_CHECK='import jupyter_server, ipykernel'
SERVER_MODULE='jupyter_server'
if [ "$SERVER_KIND" = "lab" ]; then
  IMPORT_CHECK='import jupyter_server, jupyterlab, ipykernel'
  SERVER_MODULE='jupyterlab'
fi

python_ready() {
  py="$1"
  [ -x "$py" ] && "$py" -c "$IMPORT_CHECK" >/dev/null 2>&1
}

VENV_DIR="/opt/rsibox-jupyter/venv"
SELECTED_PYTHON=""

find_jupyter_python() {
  if [ -n "$EXPLICIT_PYTHON" ]; then
    if python_ready "$EXPLICIT_PYTHON"; then
      SELECTED_PYTHON="$EXPLICIT_PYTHON"
      return 0
    fi
    return 1
  fi
  for cand in "$VENV_DIR/bin/python" "/usr/bin/python" "$(command -v python3 2>/dev/null || true)"; do
    if [ -n "$cand" ] && python_ready "$cand"; then
      SELECTED_PYTHON="$cand"
      return 0
    fi
  done
  return 1
}

install_pip_packages() {
  target_py="$1"
  if command -v uv >/dev/null 2>&1; then
    if [ "$SERVER_KIND" = "lab" ]; then
      uv pip install --python "$target_py" jupyter-server jupyterlab ipykernel >&2
    else
      uv pip install --python "$target_py" jupyter-server ipykernel >&2
    fi
    return $?
  fi
  if [ "$SERVER_KIND" = "lab" ]; then
    "$target_py" -m pip install --no-cache-dir jupyter-server jupyterlab ipykernel >&2
  else
    "$target_py" -m pip install --no-cache-dir jupyter-server ipykernel >&2
  fi
}

if ! find_jupyter_python; then
  if [ "$INSTALL_MODE" = "no-install" ]; then
    echo "Required Jupyter packages are not installed in this Box; rerun without --no-install to install them" >&2
    exit 1
  fi
  if [ -n "$EXPLICIT_PYTHON" ]; then
    if [ ! -x "$EXPLICIT_PYTHON" ]; then
      echo "Explicit Python interpreter is not executable: $EXPLICIT_PYTHON" >&2
      exit 1
    fi
    echo "Installing Jupyter packages into $EXPLICIT_PYTHON..." >&2
    install_pip_packages "$EXPLICIT_PYTHON"
  elif [ -f /etc/arch-release ] && command -v pacman >/dev/null 2>&1; then
    echo "Installing Arch Jupyter packages..." >&2
    pacman -Sy --noconfirm >&2
    if [ "$SERVER_KIND" = "lab" ]; then
      pacman -S --needed --noconfirm -- jupyter-server jupyterlab python-ipykernel >&2
    else
      pacman -S --needed --noconfirm -- jupyter-server python-ipykernel >&2
    fi
  else
    echo "Installing Jupyter packages into $VENV_DIR..." >&2
    mkdir -p "$(dirname "$VENV_DIR")"
    if command -v uv >/dev/null 2>&1; then
      uv venv "$VENV_DIR" >&2
      install_pip_packages "$VENV_DIR/bin/python"
    elif command -v python3 >/dev/null 2>&1; then
      if python3 -m venv "$VENV_DIR" >&2 2>/dev/null; then
        install_pip_packages "$VENV_DIR/bin/python"
      else
        if [ "$SERVER_KIND" = "lab" ]; then
          python3 -m pip install --break-system-packages --no-cache-dir jupyter-server jupyterlab ipykernel >&2
        else
          python3 -m pip install --break-system-packages --no-cache-dir jupyter-server ipykernel >&2
        fi
      fi
    else
      echo "Neither uv nor python3 is installed in this Box; cannot install Jupyter" >&2
      exit 1
    fi
  fi
  if ! find_jupyter_python; then
    echo "Jupyter package installation completed, but Python could not import required modules" >&2
    exit 1
  fi
fi

if command -v openssl >/dev/null 2>&1; then
  TOKEN="$(openssl rand -hex 32)"
else
  TOKEN="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n\r\t')"
fi
if ! valid_hex_token "$TOKEN"; then
  echo "Failed to generate a 256-bit random hex token" >&2
  exit 1
fi

TMP_TOKEN="$STATE_DIR/.port-${PORT}.token.$$"
printf '%s\n' "$TOKEN" > "$TMP_TOKEN"
chmod 600 "$TMP_TOKEN"
mv -f "$TMP_TOKEN" "$TOKEN_FILE"

mkdir -p "$WORKSPACE"
: > "$LOG_FILE"
chmod 600 "$LOG_FILE"

launch_server() {
  set -- "$SELECTED_PYTHON" -m "$SERVER_MODULE" \
    --ServerApp.ip=127.0.0.1 \
    "--ServerApp.port=$PORT" \
    --ServerApp.port_retries=0 \
    --ServerApp.open_browser=False \
    --ServerApp.allow_remote_access=True \
    --ServerApp.allow_root=True \
    --ServerApp.websocket_ping_interval=30000 \
    "--ServerApp.root_dir=$WORKSPACE" \
    --ServerApp.disable_check_xsrf=False
  if command -v setsid >/dev/null 2>&1; then
    JUPYTER_TOKEN="$TOKEN" setsid "$@" </dev/null >>"$LOG_FILE" 2>&1 9>&- &
  else
    JUPYTER_TOKEN="$TOKEN" nohup "$@" </dev/null >>"$LOG_FILE" 2>&1 9>&- &
  fi
  SERVER_PID=$!
  printf '%s\n' "$SERVER_PID" > "$PID_FILE"
}

launch_server

ATTEMPTS=0
MAX_ATTEMPTS=60
while [ "$ATTEMPTS" -lt "$MAX_ATTEMPTS" ]; do
  if check_health "$TOKEN"; then
    printf '\nRSIBOX_JUPYTER_READY {"token":"%s","reused":false}\n' "$TOKEN"
    exit 0
  fi
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "Jupyter exited before becoming ready:" >&2
    tail -n 40 "$LOG_FILE" >&2 || true
    exit 1
  fi
  ATTEMPTS=$((ATTEMPTS + 1))
  sleep 1
done

echo "Timed out waiting for Jupyter on 127.0.0.1:${PORT}:" >&2
tail -n 40 "$LOG_FILE" >&2 || true
exit 1
