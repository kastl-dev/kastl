#!/bin/sh
# Builds the GPU bundle: the NVIDIA open kernel modules against the guest kernel just built,
# signed with the kernel's build key, plus GSP firmware and the CUDA driver userland of the
# runfile, packed into a squashfs image. Called by build-kernel.sh in the same container,
# which deletes the private signing key afterwards: no other module can ever be signed for
# this kernel (CONFIG_MODULE_SIG_FORCE).
#
# Mounts: /nvidia (runfile, ro), /build (kernel source and build dir), /out (assets).
# Environment: NVIDIA_VERSION, NVIDIA_SHA256 (pinned checksum of the runfile),
#              KERNEL_SRC (kernel source dir), KERNEL_OUT (kernel build dir).
#
# Bundle layout (mounted read-only at /usr/local/nvidia in the guest, the path the NVIDIA
# Container Toolkit uses, so CUDA images find the libraries via their LD_LIBRARY_PATH):
#   bin/nvidia-smi
#   lib64/       CUDA driver libraries with their SONAME links
#   firmware/nvidia/<version>/  GSP firmware (firmware_class.path=/usr/local/nvidia/firmware)
#   modules/     nvidia.ko, nvidia-uvm.ko (signed)
#   kastl-gpu.json driver version and kernel release
set -eu

run() {
	"$@" &
	wait $!
}

: "${NVIDIA_VERSION:?}" "${NVIDIA_SHA256:?}" "${KERNEL_SRC:?}" "${KERNEL_OUT:?}"

runfile="/nvidia/NVIDIA-Linux-x86_64-$NVIDIA_VERSION.run"
if [ ! -f "$runfile" ]; then
	echo "ERROR: $runfile missing (task third-party:fetch:nvidia)" >&2
	exit 1
fi

echo "==> Verifying $runfile"
actual=$(sha256sum "$runfile" | cut -d' ' -f1)
if [ "$actual" != "$NVIDIA_SHA256" ]; then
	echo "ERROR: sha256 $actual does not match pinned $NVIDIA_SHA256" >&2
	exit 1
fi

# The runfile is a makeself archive: a shell header followed by a zstd compressed tar. Its
# own extractor runs a bundled glibc zstd, which does not work on Alpine (musl), so the
# payload is unpacked directly. The header names the line where the payload starts.
echo "==> Extracting the runfile"
src=/build/nvidia
rm -rf "$src"
mkdir -p "$src"
skip=$(head -n 20 "$runfile" | sed -n 's/^skip=\([0-9][0-9]*\)$/\1/p')
if [ -z "$skip" ]; then
	echo "ERROR: no payload offset (skip=) in the runfile header" >&2
	exit 1
fi
tail -n +"$skip" "$runfile" | zstd -dq | tar -x -C "$src"

echo "==> Building the open kernel modules"
run make -C "$src/kernel-open" -j"$(nproc)" SYSSRC="$KERNEL_SRC" SYSOUT="$KERNEL_OUT" \
	NV_KERNEL_MODULES="nvidia nvidia-uvm" modules >/dev/null

root=/build/gpu-root
rm -rf "$root"
mkdir -p "$root/bin" "$root/lib64" "$root/modules" "$root/firmware/nvidia/$NVIDIA_VERSION"

echo "==> Signing the modules"
for module in nvidia nvidia-uvm; do
	# Debug info first: strip after signing would remove the appended signature.
	strip --strip-debug -o "$root/modules/$module.ko" "$src/kernel-open/$module.ko"
	"$KERNEL_OUT/scripts/sign-file" sha512 "$KERNEL_OUT/certs/signing_key.pem" \
		"$KERNEL_OUT/certs/signing_key.x509" "$root/modules/$module.ko"
	if ! tail -c 28 "$root/modules/$module.ko" | grep -q "Module signature appended"; then
		echo "ERROR: $module.ko is not signed" >&2
		exit 1
	fi
done

# Only what CUDA, NVML and nvidia-smi need, selected from the runfile's .manifest (columns:
# file, mode, type, arch, path, [link target,] MODULE:<component>). Graphics, OpenCL, Vulkan,
# video codecs and the 32-bit libraries are left out.
echo "==> Collecting the driver userland"
components=" nvml gpgpu gpgpucomp gpgpudbg compiler nvgpucomp tileiraslib "
awk -v components="$components" '
	$4 != "NATIVE" { next }
	{
		component = $NF
		sub(/^MODULE:/, "", component)
		if (index(components, " " component " ") == 0) { next }
	}
	$3 == "CUDA_LIB" || $3 == "UTILITY_LIB" { print "lib", $1; next }
	$3 == "CUDA_SYMLINK" { print "link", $1, $6; next }
' "$src/.manifest" | while read -r kind name target; do
	case "$kind" in
	lib) install -m 0755 "$src/$name" "$root/lib64/$name" ;;
	link) ln -sf "$target" "$root/lib64/$name" ;;
	esac
done
# The manifest lacks some SONAME links (libnvidia-tileiras.so.1 in 620.73.04). ldconfig in the
# guest would try to create them on the read-only bundle ("Can't link"), and the loader looks a
# library up by its SONAME: add every missing one.
for lib in "$root"/lib64/*.so.*; do
	[ -L "$lib" ] && continue
	soname=$(readelf -d "$lib" | sed -n 's/.*(SONAME).*\[\(.*\)\]$/\1/p')
	if [ -n "$soname" ] && [ "$soname" != "${lib##*/}" ] && [ ! -e "$root/lib64/$soname" ]; then
		ln -s "${lib##*/}" "$root/lib64/$soname"
	fi
done
install -m 0755 "$src/nvidia-smi" "$root/bin/nvidia-smi"
for fw in "$src"/firmware/*.bin; do
	install -m 0644 "$fw" "$root/firmware/nvidia/$NVIDIA_VERSION/"
done
for required in "lib64/libcuda.so.1" "lib64/libnvidia-ml.so.1" "lib64/libnvidia-ptxjitcompiler.so.1"; do
	if [ ! -e "$root/$required" ]; then
		echo "ERROR: $required missing in the bundle (runfile layout changed?)" >&2
		exit 1
	fi
done

kernel_release=$(make -s -C "$KERNEL_SRC" O="$KERNEL_OUT" kernelrelease)
printf '{"driverVersion":"%s","kernelRelease":"%s"}\n' "$NVIDIA_VERSION" "$kernel_release" \
	>"$root/kastl-gpu.json"

# Plain modes: the build directory may pass on a setgid bit to the directories.
find "$root" -type d -exec chmod 0755 {} +

echo "==> Packing the bundle"
mkdir -p /out/gpu
rm -f /out/gpu/kastl-gpu.img.tmp
# Fixed owners and times so the image only changes with its content.
run mksquashfs "$root" /out/gpu/kastl-gpu.img.tmp -comp zstd -Xcompression-level 19 -noappend \
	-all-root -mkfs-time 0 -all-time 0 -no-progress -quiet
mv /out/gpu/kastl-gpu.img.tmp /out/gpu/kastl-gpu.img
cp "$root/kastl-gpu.json" /out/gpu/kastl-gpu.json
echo "==> GPU bundle: $(($(wc -c </out/gpu/kastl-gpu.img) / 1024 / 1024)) MiB (driver $NVIDIA_VERSION)"
