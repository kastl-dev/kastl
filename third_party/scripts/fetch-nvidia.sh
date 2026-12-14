#!/bin/sh
# Downloads the NVIDIA driver runfile for the GPU bundle into DEST, unless a file with the
# pinned SHA256 is already there. The runfile is not committed (proprietary, ~550 MB); only
# its pin in third_party/Taskfile.yml is.
#
# NVIDIA publishes no signature for the runfile, only a .sha256sum next to it on the same
# server. The pin was taken from there over HTTPS when the version was bumped; this script
# checks the download against the pin and the published checksum against the pin, so a
# changed file or checksum on the server aborts the build.
#
# The runfile also carries the source of the open kernel modules (kernel-open/), which
# build-kernel.sh builds against the guest kernel.
#
# Environment:
#   VERSION  driver version, e.g. 620.73.04
#   URL      base URL holding <VERSION>/NVIDIA-Linux-x86_64-<VERSION>.run
#   SHA256   pinned SHA256 of the runfile
#   DEST     directory receiving the runfile (build/nvidia)
set -eu

: "${VERSION:?}" "${URL:?}" "${SHA256:?}" "${DEST:?}"

name="NVIDIA-Linux-x86_64-$VERSION.run"
target="$DEST/$name"

if [ -f "$target" ] && [ "$(sha256sum "$target" | cut -d' ' -f1)" = "$SHA256" ]; then
	echo "==> $name already downloaded"
	exit 0
fi

mkdir -p "$DEST"
tmp=$(mktemp "$DEST/.$name.XXXXXX")
trap 'rm -f "$tmp"' EXIT

echo "==> Downloading $name"
curl -fL --proto '=https' --tlsv1.2 --retry 3 -o "$tmp" "$URL/$VERSION/$name"
published=$(curl -fsSL --proto '=https' --tlsv1.2 "$URL/$VERSION/$name.sha256sum" | cut -d' ' -f1)

echo "==> Verifying SHA256"
actual=$(sha256sum "$tmp" | cut -d' ' -f1)
if [ "$actual" != "$SHA256" ]; then
	echo "ERROR: sha256 $actual of $name does not match pinned $SHA256" >&2
	exit 1
fi
if [ "$published" != "$SHA256" ]; then
	echo "ERROR: published sha256 '$published' of $name does not match pinned $SHA256" >&2
	exit 1
fi

# Runfiles of other versions are removed; only the pinned one is kept.
find "$DEST" -maxdepth 1 -name 'NVIDIA-Linux-x86_64-*.run' ! -name "$name" -delete
chmod 0644 "$tmp"
mv "$tmp" "$target"
trap - EXIT
echo "==> Done: $(du -h "$target" | cut -f1)"
