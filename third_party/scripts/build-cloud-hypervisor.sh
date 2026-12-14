#!/bin/sh
# Builds a static cloud-hypervisor inside the pinned Rust builder container.
# Mounts: /src (vendored source, ro), /build (cargo home and target dir), /out (assets).
# Crates are fetched from crates.io and verified against the checksums in Cargo.lock (--locked).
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

arch=$(uname -m)
target="$arch-unknown-linux-musl"

echo "==> Installing build dependencies"
run apk add --no-cache musl-dev >/dev/null

export CARGO_HOME=/build/cargo-home
export CARGO_TARGET_DIR=/build/target

echo "==> Building cloud-hypervisor ($target)"
cd /src
run cargo build --release --locked --bin cloud-hypervisor --target "$target"

install -m 0755 "$CARGO_TARGET_DIR/$target/release/cloud-hypervisor" /out/cloud-hypervisor
/out/cloud-hypervisor --version
echo "==> cloud-hypervisor: $(du -h /out/cloud-hypervisor | cut -f1)"
