#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SPEC="$ROOT/openapi/rsibox.openapi.yaml"
CHECK=0

if [ "${1:-}" = "--check" ]; then
  CHECK=1
fi

run_codegen() {
  echo "==> Generating Go models (go/gen/types.gen.go)"
  (
    cd "$ROOT/go/gen"
    go run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.4.1 \
      -config oapi-codegen.yaml \
      "$SPEC"
  )

  echo "==> Generating TypeScript schema (typescript/src/schema.d.ts)"
  (
    cd "$ROOT/typescript"
    if [ ! -d node_modules ]; then
      npm ci >/dev/null
    fi
    ./node_modules/.bin/openapi-typescript "$SPEC" -o src/schema.d.ts >/dev/null
  )

  echo "==> Generating Python 3.11+ types (python/rsibox/_types.py)"
  node "$ROOT/scripts/gen-python-types.mjs"
}

if [ "$CHECK" -eq 1 ]; then
  TMP_DIR="$(mktemp -d)"
  restore_and_cleanup() {
    if [ -f "$TMP_DIR/types.gen.go" ]; then cp "$TMP_DIR/types.gen.go" "$ROOT/go/gen/types.gen.go"; fi
    if [ -f "$TMP_DIR/schema.d.ts" ]; then cp "$TMP_DIR/schema.d.ts" "$ROOT/typescript/src/schema.d.ts"; fi
    if [ -f "$TMP_DIR/_types.py" ]; then cp "$TMP_DIR/_types.py" "$ROOT/python/rsibox/_types.py"; fi
    rm -rf "$TMP_DIR"
  }
  trap restore_and_cleanup EXIT
  cp "$ROOT/go/gen/types.gen.go" "$TMP_DIR/types.gen.go"
  cp "$ROOT/typescript/src/schema.d.ts" "$TMP_DIR/schema.d.ts"
  cp "$ROOT/python/rsibox/_types.py" "$TMP_DIR/_types.py"

  run_codegen

  DRIFT=0
  for pair in \
    "$TMP_DIR/types.gen.go:$ROOT/go/gen/types.gen.go" \
    "$TMP_DIR/schema.d.ts:$ROOT/typescript/src/schema.d.ts" \
    "$TMP_DIR/_types.py:$ROOT/python/rsibox/_types.py"; do
    old="${pair%%:*}"
    new="${pair##*:}"
    if ! diff -u "$old" "$new"; then
      echo "DRIFT detected in ${new#$ROOT/}" >&2
      DRIFT=1
    fi
  done

  if [ "$DRIFT" -ne 0 ]; then
    echo "Run scripts/generate.sh and commit the updated generated files." >&2
    exit 1
  fi
  echo "Codegen check passed: zero drift."
else
  run_codegen
fi
