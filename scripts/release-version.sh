#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
root_pkg="$root/package.json"
web_pkg="$root/apps/web/package.json"
web_lock="$root/apps/web/package-lock.json"

command="${1:-}"
case "$command" in
  get)
    python3 - "$root_pkg" "$web_pkg" "$web_lock" <<'PY'
import json
import sys

versions = []
for path in sys.argv[1:]:
    with open(path, encoding="utf-8") as handle:
        data = json.load(handle)
    versions.append(data.get("version"))
    if path.endswith("package-lock.json"):
        versions.append((data.get("packages") or {}).get("", {}).get("version"))
if len(set(versions)) != 1 or not versions[0]:
    raise SystemExit(f"version mismatch: {versions}")
print(versions[0])
PY
    ;;
  set)
    [ $# -eq 2 ] || { echo "usage: $0 set <version>" >&2; exit 2; }
    python3 - "$2" "$root_pkg" "$web_pkg" "$web_lock" <<'PY'
import json
import os
import shutil
import sys
import tempfile

new_version = sys.argv[1]
for path in sys.argv[2:]:
    with open(path, encoding="utf-8") as handle:
        data = json.load(handle)
    if "version" in data:
        data["version"] = new_version
    if path.endswith("package-lock.json"):
        packages = data.setdefault("packages", {})
        packages.setdefault("", {})["version"] = new_version
    target_dir = os.path.dirname(os.path.abspath(path))
    fd, tmp_path = tempfile.mkstemp(prefix=".version-", suffix=".tmp", dir=target_dir)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(json.dumps(data, indent=2, ensure_ascii=False) + "\n")
        shutil.copymode(path, tmp_path)
        os.replace(tmp_path, path)
    except Exception:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
        raise
PY
    ;;
  *)
    echo "usage: $0 get | $0 set <version>" >&2
    exit 2
    ;;
esac
