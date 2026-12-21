#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
version="${1:?version required}"
tag="${2:?tag required}"
outdir="${3:?output directory required}"
app="open-xdownload"

: "${COMMIT:?COMMIT is required}"
: "${DATE:?DATE is required}"
: "${SOURCE_DATE_EPOCH:?SOURCE_DATE_EPOCH is required}"

cd "$root"
test -f internal/webui/dist/index.html || {
  echo "embedded web assets are missing; run scripts/release-prepare.sh first" >&2
  exit 1
}

mkdir -p "$outdir"
outdir="$(cd "$outdir" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

targets=(
  "linux amd64 tar.gz"
  "linux arm64 tar.gz"
  "darwin amd64 tar.gz"
  "darwin arm64 tar.gz"
  "windows amd64 zip"
  "windows arm64 zip"
)

for spec in "${targets[@]}"; do
  read -r goos goarch archive <<<"$spec"
  ext=""
  [ "$goos" = "windows" ] && ext=".exe"
  package="$work/package-$goos-$goarch"
  mkdir -p "$package"
  echo "[release] building $goos/$goarch"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath \
    -ldflags="-s -w -X main.version=$tag -X main.commit=$COMMIT -X main.date=$DATE" \
    -o "$package/$app$ext" ./cmd/server
  cp README.md "$package/"

  name="$app-$goos-$goarch.$archive"
  find "$package" -exec touch -d "@$SOURCE_DATE_EPOCH" {} +
  if [ "$archive" = "tar.gz" ]; then
    (cd "$package" && tar --sort=name --mtime="@$SOURCE_DATE_EPOCH" --owner=0 --group=0 --numeric-owner -cf - . | gzip -n -9 > "$outdir/$name")
  else
    rm -f "$outdir/$name"
    (cd "$package" && TZ=UTC zip -X -q -r "$outdir/$name" .)
  fi
  (cd "$outdir" && sha256sum "$name" > "$name.sha256")
done

echo "[release] built $(find "$outdir" -maxdepth 1 -type f | wc -l) files for $version"
