#!/bin/sh
# Builds the guest kernel inside the pinned builder container.
# Mounts: /downloads (tarball from fetch-tarball.sh, ro), /linux (config and patches/*.patch, ro),
#         /build (sources and build dir), /out (assets),
#         /nvidia (driver runfile, ro; see build-nvidia.sh).
# Environment: VERSION, SHA256 (pinned checksum of linux-$VERSION.tar.xz),
#              CONFIG_ONLY=1 to only generate and verify the config (written to /out/kernel.config),
#              NVIDIA_VERSION, NVIDIA_SHA256 for the GPU bundle (build-nvidia.sh).
set -eu

# Ctrl+C reaches the container only as a signal to PID 1 (this script, via podman's signal
# proxy). The kernel delivers it to PID 1 only if a handler is installed, and a shell runs
# traps only after the current foreground command finishes. Long commands therefore run in
# the background via run(), and the trap stops the whole process group (make, cc, cargo).
trap 'trap - INT TERM; echo "==> Interrupted" >&2; kill -INT 0 2>/dev/null; exit 130' INT TERM
run() {
	"$@" &
	wait $!
}

: "${VERSION:?}" "${SHA256:?}"

arch=$(uname -m)
if [ "$arch" != "x86_64" ]; then
	echo "ERROR: kernel build for $arch is not supported yet" >&2
	exit 1
fi

tarball="/downloads/linux-$VERSION.tar.xz"
if [ ! -f "$tarball" ]; then
	echo "ERROR: $tarball missing, run 'task third-party:fetch:kernel'" >&2
	exit 1
fi

echo "==> Verifying $tarball"
actual=$(sha256sum "$tarball" | cut -d' ' -f1)
if [ "$actual" != "$SHA256" ]; then
	echo "ERROR: sha256 $actual does not match pinned $SHA256" >&2
	exit 1
fi

echo "==> Installing build dependencies"
run apk add --no-cache build-base flex bison perl elfutils-dev openssl openssl-dev bc linux-headers diffutils findutils xz patch zstd squashfs-tools >/dev/null

# The extracted tree is reused as long as the set of patches is unchanged; any change
# re-extracts, so patches are never applied twice or left over after removal.
patches=$(find /linux/patches -name '*.patch' 2>/dev/null | sort)
patch_sum=$(for p in $patches; do sha256sum "$p"; done | sha256sum | cut -d' ' -f1)
src="/build/linux-$VERSION"
if [ ! -f "$src/.extracted" ] || [ "$(cat "$src/.extracted")" != "$patch_sum" ]; then
	echo "==> Extracting sources"
	rm -rf /build/linux-*
	run tar -xJf "$tarball" -C /build
	for p in $patches; do
		echo "==> Applying $(basename "$p")"
		# -i, not stdin: run() starts the command in the background, which reads /dev/null.
		run patch -d "$src" -p1 --forward --quiet -i "$p"
	done
	echo "$patch_sum" >"$src/.extracted"
fi

echo "==> Configuring kernel (allnoconfig + /linux/x86_64.config)"
rm -rf /build/out
mkdir -p /build/out
run make -C "$src" O=/build/out KCONFIG_ALLCONFIG=/linux/x86_64.config allnoconfig >/dev/null

# Kconfig silently drops options with unmet dependencies: verify the result.
missing=0
for opt in $(sed -n 's/^\(CONFIG_[A-Z0-9_]*\)=y$/\1/p' /linux/x86_64.config); do
	if ! grep -q "^$opt=y$" /build/out/.config; then
		echo "ERROR: $opt=y requested but not enabled (unmet dependency?)" >&2
		missing=1
	fi
done
for opt in $(sed -n 's/^# \(CONFIG_[A-Z0-9_]*\) is not set$/\1/p' /linux/x86_64.config); do
	if grep -q "^$opt=" /build/out/.config; then
		echo "ERROR: $opt must be disabled" >&2
		missing=1
	fi
done
if [ "$missing" != 0 ]; then
	exit 1
fi
echo "    all $(grep -c '=y$' /linux/x86_64.config) requested options enabled"
if [ "${CONFIG_ONLY:-}" = 1 ]; then
	cp /build/out/.config /out/kernel.config
	exit 0
fi

echo "==> Building vmlinux"
# "modules" builds no in-tree module (none is enabled) but writes Module.symvers, which the
# NVIDIA modules are linked against.
run make -C "$src" O=/build/out -j"$(nproc)" vmlinux modules

# The build created a module signing key (certs/signing_key.pem, CONFIG_MODULE_SIG_KEY) whose
# certificate is built into vmlinux. The NVIDIA modules are signed with it, then the private
# key is deleted: no other module can be signed for this kernel later.
# Deleted also if the GPU bundle build fails.
trap 'rm -f /build/out/certs/signing_key.pem' EXIT
echo "==> Building the GPU bundle"
KERNEL_SRC="$src" KERNEL_OUT=/build/out /scripts/build-nvidia.sh
rm -f /build/out/certs/signing_key.pem

# The symbol table is only needed for debugging (the unstripped vmlinux stays in /build/out);
# program headers and the PVH entry note cloud-hypervisor boots from are kept. Saves ~2 MB.
strip --strip-all -o /out/vmlinux.tmp /build/out/vmlinux
for view in -n -lW; do
	if [ "$(readelf "$view" /build/out/vmlinux)" != "$(readelf "$view" /out/vmlinux.tmp)" ]; then
		echo "ERROR: strip changed the program headers or notes of vmlinux (readelf $view)" >&2
		rm -f /out/vmlinux.tmp
		exit 1
	fi
done
if ! readelf -n /out/vmlinux.tmp | grep -q '^ *Xen '; then
	echo "ERROR: vmlinux has no Xen PVH entry note" >&2
	rm -f /out/vmlinux.tmp
	exit 1
fi
chmod 0644 /out/vmlinux.tmp
mv /out/vmlinux.tmp /out/vmlinux
# du would show the allocated size: the stripped file is sparse (zero-filled alignment gaps).
echo "==> Kernel: $(($(wc -c </out/vmlinux) / 1024 / 1024)) MiB (stripped)"
