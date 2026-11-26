#!/usr/bin/env bash
# Builds an installable Silo plugin package (a zip) for one platform.
#
# The archive layout is fixed by the host: `plugin` (the executable),
# `manifest.json` beside it with the binary's sha256 in its checksum field, and
# every other file the plugin needs — here the Node worker it stages into its
# data directory on first start.
#
# Usage: scripts/package.sh <goos> <goarch> [output-dir]
set -euo pipefail

goos="${1:?usage: package.sh <goos> <goarch> [output-dir]}"
goarch="${2:?usage: package.sh <goos> <goarch> [output-dir]}"
outdir="${3:-dist}"

version="${VERSION:-$(git describe --tags --always 2>/dev/null | sed 's/^v//' || echo 0.0.0-dev)}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

name="silo-plugin-tiny-subtitles-${version}-${goos}-${goarch}"
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

echo "building ${name}"
GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
  go build -trimpath -ldflags "-s -w -X main.version=${version}" -o "${stage}/plugin" .

mkdir -p "${stage}/worker"
cp worker/worker.mjs worker/package.json worker/README.md "${stage}/worker/"

# The host checks the sha256 of the `plugin` binary against the manifest, so
# the checksum has to be computed from the built artifact, not declared.
python3 - "$stage" <<'PY'
import hashlib, json, pathlib, sys
stage = pathlib.Path(sys.argv[1])
checksum = hashlib.sha256((stage / "plugin").read_bytes()).hexdigest()
manifest = json.loads((pathlib.Path("manifest.json")).read_text())
manifest["checksum"] = checksum
(stage / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
print(f"  plugin sha256 {checksum}")
PY

mkdir -p "$outdir"
python3 - "$stage" "${outdir}/${name}.zip" <<'PY'
import pathlib, sys, zipfile
stage, out = pathlib.Path(sys.argv[1]), pathlib.Path(sys.argv[2])
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as archive:
    for path in sorted(stage.rglob("*")):
        if path.is_file():
            archive.write(path, path.relative_to(stage).as_posix())
print(f"  {out}")
PY

( cd "$outdir" && sha256sum "${name}.zip" > "${name}.zip.sha256" )

# The bare binary is what a plugin catalog points at: the host downloads one
# file per platform, not an archive. Its checksum goes beside it so a catalog
# can be built without downloading anything.
cp "$stage/plugin" "$outdir/plugin-${goos}-${goarch}"
( cd "$outdir" && sha256sum "plugin-${goos}-${goarch}" > "plugin-${goos}-${goarch}.sha256" )
echo "wrote ${outdir}/${name}.zip and ${outdir}/plugin-${goos}-${goarch}"
