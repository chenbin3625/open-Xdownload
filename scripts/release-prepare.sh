#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
version="${1:?version required}"
cd "$root"

echo "[release] installing web dependencies"
npm ci --prefix apps/web

echo "[release] building embedded web assets for $version"
npm run build:embedded

test -f internal/webui/dist/index.html
