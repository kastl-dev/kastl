#!/bin/sh
# Downloads a kernel.org release tarball (.tar.xz with a .tar.sign over the uncompressed tar)
# into DEST and verifies it, unless a file with the pinned SHA256 is already there. Used for
# the Linux kernel and e2fsprogs. The tarballs are not committed; only their pins in
# third_party/Taskfile.yml are.
#
# Checks of every download (all must pass, otherwise nothing is stored):
#   1. SHA256 of the .tar.xz matches the pin (skipped with PIN=1, see below).
#   2. Good GPG signature (.tar.sign over the uncompressed tar) by one of the pinned primary key
#      fingerprints. Keys come from SIGNER_KEY_URLS into an empty, temporary keyring; only the
#      fingerprint pin is trusted, not the key server. Never by a revoked key; by a key that
#      has expired since only together with the SHA256 pin (not with PIN=1).
#   3. The tarball was created from the pinned commit (git archive pax header).
# A cached file is used only if its SHA256 matches the pin; the build containers check the
# SHA256 once more before extracting.
#
# PIN=1 (task third-party:pin, when bumping a version) runs checks 2 and 3 without a SHA256
# pin, stores nothing and prints the SHA256 to pin.
#
# Environment:
#   NAME                 tarball base name, e.g. linux-6.18.68 (also the prefix of the
#                        tarballs of other versions removed from DEST: "${NAME%-*}-*")
#   URL                  directory URL holding $NAME.tar.xz and $NAME.tar.sign
#   COMMIT               expected commit of the release tag
#   SHA256               expected SHA256 of $NAME.tar.xz (not used with PIN=1)
#   SIGNER_KEY_URLS      space separated HTTPS URLs of armored public keys
#   SIGNER_FINGERPRINTS  space separated allowed primary key fingerprints
#   DEST                 directory receiving the tarball (build/downloads)
#   PIN                  1: verify signature and commit only, print the SHA256
set -eu

: "${NAME:?}" "${URL:?}" "${COMMIT:?}" "${SIGNER_KEY_URLS:?}" "${SIGNER_FINGERPRINTS:?}" "${DEST:?}"
PIN=${PIN:-}
if [ "$PIN" != 1 ]; then
	: "${SHA256:?}"
fi

for tool in curl gpg xz git sha256sum; do
	if ! command -v "$tool" >/dev/null; then
		echo "ERROR: $tool is required to download and verify $NAME.tar.xz" >&2
		exit 1
	fi
done

target="$DEST/$NAME.tar.xz"
if [ "$PIN" != 1 ] && [ -f "$target" ] && [ "$(sha256sum "$target" | cut -d' ' -f1)" = "$SHA256" ]; then
	echo "==> $NAME.tar.xz already downloaded"
	exit 0
fi

# HTTPS only, also after redirects.
fetch() {
	curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 -o "$1" "$2"
}

mkdir -p "$DEST"
work=$(mktemp -d "$DEST/.$NAME.XXXXXX")
trap 'rm -rf "$work"' EXIT

echo "==> Downloading $NAME.tar.xz"
fetch "$work/$NAME.tar.xz" "$URL/$NAME.tar.xz"
fetch "$work/$NAME.tar.sign" "$URL/$NAME.tar.sign"

actual=$(sha256sum "$work/$NAME.tar.xz" | cut -d' ' -f1)
if [ "$PIN" != 1 ]; then
	echo "==> Verifying SHA256"
	if [ "$actual" != "$SHA256" ]; then
		echo "ERROR: sha256 $actual of $NAME.tar.xz does not match pinned $SHA256" >&2
		exit 1
	fi
fi

echo "==> Verifying GPG signature"
export GNUPGHOME="$work/gnupg"
mkdir -m 700 "$GNUPGHOME"
for url in $SIGNER_KEY_URLS; do
	fetch "$work/key.asc" "$url"
	gpg --batch --quiet --import "$work/key.asc" 2>/dev/null
done
# gpg reads the decompressed tar from stdin; a failing xz makes the signature check fail.
status=$(xz -cd "$work/$NAME.tar.xz" | gpg --batch --status-fd 1 --verify "$work/$NAME.tar.sign" - 2>/dev/null) || {
	echo "ERROR: invalid signature on $NAME.tar" >&2
	exit 1
}
# gpg exits 0 and reports VALIDSIG also for a signature by a revoked or expired key, so the
# signature status is checked as well. Exactly one signature is expected, and it must be
# GOODSIG. EXPKEYSIG (the key has expired since) is accepted only together with the SHA256
# pin: a release pinned earlier stays buildable after a key expires, but a new pin (PIN=1)
# needs a currently valid key. REVKEYSIG, EXPSIG, BADSIG and ERRSIG are always rejected.
sigs=$(echo "$status" | awk '$2 ~ /^(GOODSIG|EXPKEYSIG|REVKEYSIG|EXPSIG|BADSIG|ERRSIG)$/ {print $2}')
case "$sigs" in
GOODSIG) ;;
EXPKEYSIG)
	if [ "$PIN" = 1 ]; then
		echo "ERROR: $NAME.tar is signed by an expired key; a new pin needs a valid key" >&2
		exit 1
	fi
	echo "    note: the signing key has expired since (the SHA256 pin matched)"
	;;
*)
	echo "ERROR: $NAME.tar signature status '$(echo "$sigs" | paste -sd ' ' -)', want exactly one GOODSIG" >&2
	exit 1
	;;
esac
# VALIDSIG ends with the primary key fingerprint (also for signatures by a subkey). Several
# lines never equal a single pinned fingerprint.
signer=$(echo "$status" | awk '$2 == "VALIDSIG" {print $NF}')
ok=0
for fpr in $SIGNER_FINGERPRINTS; do
	[ "$signer" = "$fpr" ] && ok=1
done
if [ "$ok" != 1 ]; then
	echo "ERROR: $NAME.tar signed by unexpected key '$signer'" >&2
	exit 1
fi
echo "    signed by $signer"

echo "==> Verifying commit"
tarcommit=$(xz -cd "$work/$NAME.tar.xz" | git get-tar-commit-id)
if [ "$tarcommit" != "$COMMIT" ]; then
	echo "ERROR: tarball was created from '$tarcommit', expected pinned $COMMIT" >&2
	exit 1
fi
echo "    commit $tarcommit matches pin"

if [ "$PIN" = 1 ]; then
	echo "==> Verified $NAME.tar.xz; pin its SHA256 in third_party/Taskfile.yml:"
	echo "    $actual"
	exit 0
fi

# Tarballs of other versions are removed; only the pinned one is kept.
prefix=${NAME%-*}
find "$DEST" -maxdepth 1 -name "$prefix-*.tar.xz" ! -name "$NAME.tar.xz" -delete
chmod 0644 "$work/$NAME.tar.xz"
mv "$work/$NAME.tar.xz" "$target"
echo "==> Done: $(du -h "$target" | cut -f1)"
