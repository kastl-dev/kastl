#!/bin/sh
# Builds the GPU bundle: the NVIDIA open kernel modules against the guest kernel just built,
# signed with the kernel's build key, plus GSP firmware and the CUDA, Vulkan/OpenGL and video
# driver userland of the runfile, packed into a squashfs image. Called by build-kernel.sh in the same container,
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
#   lib64/       CUDA, Vulkan, OpenGL/EGL and NVENC/NVDEC libraries with their SONAME links
#   share/vulkan/icd.d/nvidia_icd.json        Vulkan ICD (absolute library path)
#   share/glvnd/egl_vendor.d/10_nvidia.json   EGL vendor of libglvnd (absolute library path)
#   firmware/nvidia/<version>/  GSP firmware (firmware_class.path=/usr/local/nvidia/firmware)
#   modules/     nvidia.ko, nvidia-uvm.ko, nvidia-modeset.ko (signed)
#   kastl-gpu.json driver version and kernel release
# The guest agent links the two JSON files into /etc of the image.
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

# nvidia-modeset: the graphics userland (Vulkan, OpenGL) talks to it through /dev/nvidia-modeset.
# nvidia-drm is not built: the guest kernel has no DRM.
echo "==> Building the open kernel modules"
run make -C "$src/kernel-open" -j"$(nproc)" SYSSRC="$KERNEL_SRC" SYSOUT="$KERNEL_OUT" \
	NV_KERNEL_MODULES="nvidia nvidia-uvm nvidia-modeset" modules >/dev/null

root=/build/gpu-root
rm -rf "$root"
mkdir -p "$root/bin" "$root/lib64" "$root/modules" "$root/firmware/nvidia/$NVIDIA_VERSION" \
	"$root/share/vulkan/icd.d" "$root/share/glvnd/egl_vendor.d"

echo "==> Signing the modules"
for module in nvidia nvidia-uvm nvidia-modeset; do
	# Debug info first: strip after signing would remove the appended signature.
	strip --strip-debug -o "$root/modules/$module.ko" "$src/kernel-open/$module.ko"
	"$KERNEL_OUT/scripts/sign-file" sha512 "$KERNEL_OUT/certs/signing_key.pem" \
		"$KERNEL_OUT/certs/signing_key.x509" "$root/modules/$module.ko"
	if ! tail -c 28 "$root/modules/$module.ko" | grep -q "Module signature appended"; then
		echo "ERROR: $module.ko is not signed" >&2
		exit 1
	fi
done

# Selected from the runfile's .manifest (columns: file, mode, type, arch, [path,] [link target,]
# MODULE:<component>; a link's target is always the second to last column).
#   CUDA, NVML, nvidia-smi: nvml gpgpu gpgpucomp gpgpudbg compiler nvgpucomp tileiraslib
#   Vulkan and OpenGL/EGL:  opengl egl nvalloc, raytracing (Vulkan ray tracing)
#   video:                  nvcuvid (NVDEC), encodeapi (NVENC)
# Left out: the 32-bit libraries, OpenCL, the X server driver, libglvnd itself (GLVND_*,
# GLX_CLIENT_*, EGL_CLIENT_*: the image brings it), libGLX_indirect.so.0 (would take over
# indirect GLX of every X server), the EGL platform libraries for Wayland/GBM/X11 (need
# nvidia-drm), VDPAU, OptiX, NGX, Vulkan SC and the Smooth Motion layer.
echo "==> Collecting the driver userland"
components=" nvml gpgpu gpgpucomp gpgpudbg compiler nvgpucomp tileiraslib opengl egl nvalloc raytracing nvcuvid encodeapi "
awk -v components="$components" '
	$4 != "NATIVE" { next }
	$1 == "libGLX_indirect.so.0" || $1 ~ /^libnvidia-egl-/ { next }
	{
		component = $NF
		sub(/^MODULE:/, "", component)
		if (index(components, " " component " ") == 0) { next }
	}
	$3 ~ /^(CUDA_LIB|UTILITY_LIB|OPENGL_LIB|TLS_LIB|NVCUVID_LIB|ENCODEAPI_LIB)$/ { print "lib", $1; next }
	$3 ~ /^(CUDA_SYMLINK|UTILITY_LIB_SYMLINK|OPENGL_SYMLINK|NVCUVID_LIB_SYMLINK|ENCODEAPI_LIB_SYMLINK)$/ {
		print "link", $1, $(NF-1); next
	}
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
# Every NVIDIA library a bundled library links against must be in the bundle. (Libraries the
# driver opens with dlopen are not listed as NEEDED: the required files below cover those.)
for lib in "$root"/lib64/*.so.*; do
	[ -L "$lib" ] && continue
	for needed in $(readelf -d "$lib" | sed -n 's/.*(NEEDED).*\[\(.*\)\]$/\1/p' |
		grep -E '^lib(nvidia-|nvcuvid|cuda|GLX_nvidia|EGL_nvidia)' || true); do
		if [ ! -e "$root/lib64/$needed" ]; then
			echo "ERROR: ${lib##*/} needs $needed, which is not in the bundle" >&2
			exit 1
		fi
	done
done
# The loader configuration with the absolute library path in the bundle: the libraries are
# found without ldconfig, and no other libGLX_nvidia/libEGL_nvidia of an image is picked up.
# The runfile's files carry the API version of this driver.
icd_json() { # <runfile json> <library> <output>
	sed "s|\"library_path\" *: *\"$2\"|\"library_path\" : \"/usr/local/nvidia/lib64/$2\"|" "$1" >"$3"
	if ! grep -q "\"/usr/local/nvidia/lib64/$2\"" "$3"; then
		echo "ERROR: ${1##*/} does not name $2 (runfile layout changed?)" >&2
		exit 1
	fi
	chmod 0644 "$3"
}
icd_json "$src/nvidia_icd.json" libGLX_nvidia.so.0 "$root/share/vulkan/icd.d/nvidia_icd.json"
icd_json "$src/10_nvidia.json" libEGL_nvidia.so.0 "$root/share/glvnd/egl_vendor.d/10_nvidia.json"
install -m 0755 "$src/nvidia-smi" "$root/bin/nvidia-smi"
for fw in "$src"/firmware/*.bin; do
	install -m 0644 "$fw" "$root/firmware/nvidia/$NVIDIA_VERSION/"
done
# The graphics ones: the Vulkan ICD and what it loads with dlopen (SPIR-V compiler, ray tracing),
# EGL and the GLES libraries libEGL_nvidia loads, the video codecs.
for required in "lib64/libcuda.so.1" "lib64/libnvidia-ml.so.1" "lib64/libnvidia-ptxjitcompiler.so.1" \
	"lib64/libGLX_nvidia.so.0" "lib64/libnvidia-glcore.so.$NVIDIA_VERSION" \
	"lib64/libnvidia-glvkspirv.so.$NVIDIA_VERSION" "lib64/libnvidia-rtcore.so.$NVIDIA_VERSION" \
	"lib64/libnvidia-gpucomp.so.$NVIDIA_VERSION" "lib64/libEGL_nvidia.so.0" \
	"lib64/libGLESv2_nvidia.so.2" "lib64/libnvidia-encode.so.1" "lib64/libnvcuvid.so.1"; do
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
