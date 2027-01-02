#!/bin/sh
# Build and package the X1C-only panda-connect driver module for Linux ARM64.
# Run npm --prefix ui ci first; packaging never installs UI dependencies.
#
# Output layout under $OUT_DIR (default: bin/panda-connect-module):
#   panda-connect/
#     module.yaml
#     panda-connect_linux_arm64
#     ui/{index.js,page.js,camera-view.js,dispatch-view.js,job-plate.js,plates.js,reader.js,upload.js,camera.js,controls.js,dispatch.js,locales/en.json,locales/de.json}
#     checksums.txt
#   panda-connect-<version>.tar.gz   (deterministic gzip tar of the same root entries)
set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

OUT_DIR=${OUT_DIR-bin/panda-connect-module}
MANIFEST=cmd/panda-connect-module/module.yaml

if [ -z "$OUT_DIR" ]; then
	echo "OUT_DIR must not be empty" >&2
	exit 1
fi

MODULE_NAME=$(sed -n 's/^name:[ 	]*//p' "$MANIFEST" | head -n 1)
MODULE_VERSION=$(sed -n 's/^version:[ 	]*//p' "$MANIFEST" | head -n 1)

case "$MODULE_NAME" in
	""|*[!a-z0-9-]*|-*|*-)
		echo "invalid module name in $MANIFEST: $MODULE_NAME" >&2
		exit 1
		;;
esac

case "$MODULE_VERSION" in
	""|*[!0-9.]*|.*|*.|*..*)
		echo "invalid module version in $MANIFEST: $MODULE_VERSION" >&2
		exit 1
		;;
esac

if ! printf '%s\n' "$MODULE_VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
	echo "module version must be MAJOR.MINOR.PATCH: $MODULE_VERSION" >&2
	exit 1
fi

case "$OUT_DIR" in
	-*) OUT_DIR="./$OUT_DIR" ;;
esac

BIN_NAME="${MODULE_NAME}_linux_arm64"
RELEASE_DIR="$OUT_DIR/$MODULE_NAME"
ARCHIVE="$OUT_DIR/${MODULE_NAME}-${MODULE_VERSION}.tar.gz"

# Keep one explicit list for staging, validating existing outputs, checksumming and publishing.
set -- ui/index.js ui/page.js ui/camera-view.js ui/dispatch-view.js ui/job-plate.js ui/plates.js ui/reader.js ui/upload.js ui/camera.js ui/controls.js ui/dispatch.js ui/locales/en.json ui/locales/de.json

check_output() {
	python3 - "$RELEASE_DIR" "$ARCHIVE" "$BIN_NAME" "$@" <<'PY'
import sys
from pathlib import Path

release, archive = map(Path, sys.argv[1:3])
files = {"module.yaml", "checksums.txt", *sys.argv[3:]}
dirs = {"ui", "ui/locales"}


def check_release(directory):
    for entry in directory.iterdir():
        name = entry.relative_to(release).as_posix()
        if entry.is_symlink():
            raise SystemExit(f"refusing to overwrite symlink {entry}")
        if name in dirs and entry.is_dir():
            check_release(entry)
        elif name not in files or not entry.is_file():
            raise SystemExit(f"refusing to overwrite unrelated entry {entry}")


# The UI builder owns its dist tree and may clean it on every build.
if Path("ui/dist").resolve() in release.resolve().parents:
    raise SystemExit("refusing to publish inside ui/dist")
for directory in (release.parent, release):
    if directory.is_symlink() or (directory.exists() and not directory.is_dir()):
        raise SystemExit(f"refusing to replace non-directory {directory}")
if release.exists():
    check_release(release)
if archive.is_symlink() or (archive.exists() and not archive.is_file()):
    raise SystemExit(f"refusing to replace non-regular archive path {archive}")
PY
}
check_output "$@"

# Don't let a stale build tree redirect writes or supply links in place of assets.
check_ui() {
	for dir in ui ui/dist ui/dist/ui ui/dist/ui/locales; do
		if [ -L "$dir" ] || { [ -e "$dir" ] && [ ! -d "$dir" ]; }; then
			echo "invalid UI build directory $dir" >&2
			exit 1
		fi
	done
	for asset do
		file="ui/dist/$asset"
		if [ -L "$file" ] || { [ -e "$file" ] && [ ! -f "$file" ]; }; then
			echo "invalid UI build file $file" >&2
			exit 1
		fi
	done
}
check_ui "$@"
npm_config_offline=true npm --prefix ui run build
check_ui "$@"

mkdir -p "$OUT_DIR"
WORK=$(mktemp -d "$OUT_DIR/.package.XXXXXXXX")
trap 'rm -rf "$WORK"' EXIT INT TERM

STAGE_DIR="$WORK/$MODULE_NAME"
STAGE_ARCHIVE="$WORK/${MODULE_NAME}-${MODULE_VERSION}.tar.gz"
mkdir -p "$STAGE_DIR/ui/locales"
for asset do
	cp "ui/dist/$asset" "$STAGE_DIR/$asset"
	chmod 0644 "$STAGE_DIR/$asset"
done

cp "$MANIFEST" "$STAGE_DIR/module.yaml"
chmod 0644 "$STAGE_DIR/module.yaml"

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
	-trimpath \
	-buildvcs=false \
	-ldflags="-s -w -buildid=" \
	-o "$STAGE_DIR/$BIN_NAME" \
	./cmd/panda-connect-module
chmod 0755 "$STAGE_DIR/$BIN_NAME"

python3 - "$STAGE_DIR" "$STAGE_ARCHIVE" "$BIN_NAME" "$@" <<'PY'
import gzip
import hashlib
import io
import os
import sys
import tarfile

release_dir, archive_path, bin_name = sys.argv[1], sys.argv[2], sys.argv[3]
payload_files = sorted(["module.yaml", bin_name, *sys.argv[4:]])

checksum_lines = []
for name in payload_files:
    with open(os.path.join(release_dir, name), "rb") as f:
        digest = hashlib.sha256(f.read()).hexdigest()
    checksum_lines.append(f"{digest}  {name}\n")

checksum_path = os.path.join(release_dir, "checksums.txt")
with open(checksum_path, "wb") as f:
    f.write("".join(checksum_lines).encode("utf-8"))
os.chmod(checksum_path, 0o644)

all_files = sorted(payload_files + ["checksums.txt"])
with open(archive_path, "wb") as raw:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tf:
            for name in all_files:
                full = os.path.join(release_dir, name)
                with open(full, "rb") as f:
                    data = f.read()
                info = tarfile.TarInfo(name=name)
                info.size = len(data)
                info.mode = 0o755 if name == bin_name else 0o644
                info.uid = 0
                info.gid = 0
                info.uname = ""
                info.gname = ""
                info.mtime = 0
                tf.addfile(info, io.BytesIO(data))
PY

check_output "$@"
mkdir -p "$RELEASE_DIR/ui/locales"
for file in module.yaml "$BIN_NAME" "$@" checksums.txt; do
	mv -f "$STAGE_DIR/$file" "$RELEASE_DIR/$file"
done
mv -f "$STAGE_ARCHIVE" "$ARCHIVE"

echo "Packaged $RELEASE_DIR and $ARCHIVE"
