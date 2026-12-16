#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PY_DIR="$ROOT/python"
DIST_DIR="${RSIBOX_DIST_DIR:-$ROOT/dist}"

mkdir -p "$DIST_DIR"

HOST_OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
HOST_RAW_ARCH="$(uname -m)"
case "$HOST_RAW_ARCH" in
  x86_64|amd64) HOST_ARCH="amd64" ;;
  arm64|aarch64) HOST_ARCH="arm64" ;;
  *) HOST_ARCH="$HOST_RAW_ARCH" ;;
esac

TARGET_OS="${BB_GOOS:-$HOST_OS}"
TARGET_ARCH="${BB_GOARCH:-$HOST_ARCH}"
EXPECTED_VERSION="$(sed -n 's/^version = "\(.*\)"/\1/p' "$PY_DIR/pyproject.toml" | head -n1)"

echo "==> Building rsibox wheel for ${TARGET_OS}/${TARGET_ARCH} (version ${EXPECTED_VERSION}) into ${DIST_DIR}"

# Build the wheel into an isolated temp directory first so we know the exact output file.
TMP_BUILD="$(mktemp -d)"
trap 'rm -rf "$TMP_BUILD" "$PY_DIR/.rsibox-go-build"' EXIT

if command -v uv >/dev/null 2>&1; then
  BB_GOOS="$TARGET_OS" BB_GOARCH="$TARGET_ARCH" \
    uv build --wheel --out-dir "$TMP_BUILD" "$PY_DIR"
else
  PYTHON_BIN="${PYTHON:-python3}"
  "$PYTHON_BIN" -m venv "$TMP_BUILD/build-venv"
  "$TMP_BUILD/build-venv/bin/pip" install --quiet --upgrade pip build hatchling
  BB_GOOS="$TARGET_OS" BB_GOARCH="$TARGET_ARCH" \
    "$TMP_BUILD/build-venv/bin/python" -m build --wheel --no-isolation --outdir "$TMP_BUILD" "$PY_DIR"
fi

WHEEL_PATH="$(find "$TMP_BUILD" -maxdepth 1 -name 'rsibox-*.whl' | head -n1)"
if [ -z "$WHEEL_PATH" ]; then
  echo "error: no wheel produced in $TMP_BUILD" >&2
  exit 1
fi

cp "$WHEEL_PATH" "$DIST_DIR/"
BUILT_WHEEL="$DIST_DIR/$(basename "$WHEEL_PATH")"
echo "==> Built wheel: $BUILT_WHEEL"

# Verify wheel contents include both native CLI scripts and the Python SDK.
echo "==> Verifying wheel archive entries"
PYTHON_BIN="${PYTHON:-$(command -v python3.11 || command -v python3)}"
"$PYTHON_BIN" - "$BUILT_WHEEL" "$TARGET_OS" <<'PY'
import sys, zipfile
whl, target_os = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(whl) as zf:
    names = zf.namelist()
expected_scripts = (
    ("rsibox.exe", "rsi.cmd") if target_os == "windows" else ("rsibox", "rsi")
)
for script in expected_scripts:
    if not any(n.endswith(f".data/scripts/{script}") for n in names):
        raise SystemExit(f"missing {script} in wheel: {names}")
if "rsibox/__init__.py" not in names:
    raise SystemExit(f"missing rsibox/__init__.py in wheel: {names}")
for license_file in ("LICENSE", "THIRD_PARTY_NOTICES"):
    if not any(n.endswith(f".dist-info/licenses/{license_file}") for n in names):
        raise SystemExit(f"missing {license_file} in wheel")
print(f"wheel archive OK ({len(names)} entries)")
PY

# Run full install + CLI + SDK smoke test whenever target is executable on this host.
CAN_RUN=0
if [ "$TARGET_OS" = "$HOST_OS" ]; then
  if [ "$TARGET_ARCH" = "$HOST_ARCH" ] || { [ "$HOST_OS" = "darwin" ] && [ "$TARGET_ARCH" = "universal2" ]; }; then
    CAN_RUN=1
  fi
fi

if [ "$CAN_RUN" -eq 1 ]; then
  echo "==> Smoke-testing $BUILT_WHEEL in an isolated virtualenv"
  SMOKE_VENV="$TMP_BUILD/smoke-venv"
  if command -v uv >/dev/null 2>&1; then
    uv venv --quiet "$SMOKE_VENV" --python "$PYTHON_BIN"
    uv pip install --quiet --python "$SMOKE_VENV/bin/python" "$BUILT_WHEEL"
  else
    "$PYTHON_BIN" -m venv "$SMOKE_VENV"
    "$SMOKE_VENV/bin/pip" install --quiet "$BUILT_WHEEL"
  fi

  GOT_RSIBOX="$("$SMOKE_VENV/bin/rsibox" version)"
  GOT_RSI="$("$SMOKE_VENV/bin/rsi" --version)"
  if [ "$GOT_RSIBOX" != "$EXPECTED_VERSION" ]; then
    echo "error: rsibox version = '$GOT_RSIBOX', expected '$EXPECTED_VERSION'" >&2
    exit 1
  fi
  if [ "$GOT_RSI" != "$EXPECTED_VERSION" ]; then
    echo "error: rsi --version = '$GOT_RSI', expected '$EXPECTED_VERSION'" >&2
    exit 1
  fi
  (
    cd "$TMP_BUILD"
    "$SMOKE_VENV/bin/python" -I -c "import rsibox; assert rsibox.__version__ == '$EXPECTED_VERSION', rsibox.__version__; print('python SDK OK:', rsibox.__version__)"
  )
  echo "==> Smoke test PASSED (rsibox=$GOT_RSIBOX, rsi=$GOT_RSI)"
else
  echo "==> Skipping execution smoke-test (cross-compiled ${TARGET_OS}/${TARGET_ARCH} on ${HOST_OS}/${HOST_ARCH})"
fi
