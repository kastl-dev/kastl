#!/bin/sh
# Builds a static e2fsck inside the pinned builder container. It is installed into every VM
# image, so the guest agent can check the root and data disks even if the image has no
# e2fsprogs. The guest runs it, never the host: the disks are written by the untrusted VM.
# Mounts: /downloads (tarball from fetch-tarball.sh, ro), /scripts (ro), /build (sources), /out (assets).
# Environment: VERSION, SHA256 (pinned checksum of e2fsprogs-$VERSION.tar.xz).
set -eu

# See build-kernel.sh: long commands run in the background so Ctrl+C stops them.
trap 'trap - INT TERM; echo "==> Interrupted" >&2; kill -INT 0 2>/dev/null; exit 130' INT TERM
run() {
	"$@" &
	wait $!
}

: "${VERSION:?}" "${SHA256:?}"

tarball="/downloads/e2fsprogs-$VERSION.tar.xz"
if [ ! -f "$tarball" ]; then
	echo "ERROR: $tarball missing, run 'task third-party:fetch:e2fsprogs'" >&2
	exit 1
fi

echo "==> Verifying $tarball"
actual=$(sha256sum "$tarball" | cut -d' ' -f1)
if [ "$actual" != "$SHA256" ]; then
	echo "ERROR: sha256 $actual does not match pinned $SHA256" >&2
	exit 1
fi

echo "==> Installing build dependencies"
run apk add --no-cache build-base linux-headers xz >/dev/null

# Always a fresh tree: the build takes well under a minute.
src="/build/e2fsprogs-$VERSION"
rm -rf /build/e2fsprogs-*
echo "==> Extracting sources"
run tar -xJf "$tarball" -C /build

echo "==> Configuring"
cd "$src"
# The private libuuid/libblkid of e2fsprogs are linked in (alpine's util-linux-dev is not
# installed). No NLS, no shared libraries, no tools besides e2fsck are needed.
run ./configure --quiet \
	--prefix=/usr --sysconfdir=/etc \
	--disable-nls --disable-elf-shlibs --disable-fuse2fs --disable-defrag --disable-imager \
	--disable-uuidd --disable-debugfs --disable-e2initrd-helper --disable-tdb \
	LDFLAGS=-static

echo "==> Building e2fsck"
run make -s -j"$(nproc)" libs
run make -s -j"$(nproc)" -C e2fsck e2fsck

install -m 0755 e2fsck/e2fsck /out/e2fsck
strip /out/e2fsck
# A dynamic executable has a program interpreter; it would not run in arbitrary images.
if readelf -l /out/e2fsck | grep -q INTERP; then
	echo "ERROR: /out/e2fsck is not statically linked" >&2
	exit 1
fi
/out/e2fsck -V
echo "==> e2fsck: $(du -h /out/e2fsck | cut -f1)"
