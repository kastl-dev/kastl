#!/bin/sh
# Fetches a signed git tag, verifies its signature and pinned commit, and exports the
# tree (without .git) into a vendor directory. Called by third_party/Taskfile.yml, which holds the pins.
#
# Environment:
#   REPO      git URL
#   TAG       tag name
#   COMMIT    expected commit hash the tag points to
#   DEST      target directory (replaced)
#   SIG_TYPE  gpg | ssh
#   For gpg:  SIGNER_EMAILS        space separated emails (keys fetched via WKD)
#             SIGNER_FINGERPRINTS  space separated allowed primary key fingerprints
#   For ssh:  SIGNER_PRINCIPAL     signer identity (email)
#             SIGNER_KEY           allowed public key ("ssh-ed25519 AAAA...")
set -eu

: "${REPO:?}" "${TAG:?}" "${COMMIT:?}" "${DEST:?}" "${SIG_TYPE:?}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "==> Fetching $TAG from $REPO"
git init -q "$work/repo"
git -C "$work/repo" fetch -q --depth 1 --no-tags "$REPO" "refs/tags/$TAG:refs/tags/$TAG"

echo "==> Verifying signature of $TAG ($SIG_TYPE)"
case "$SIG_TYPE" in
gpg)
	: "${SIGNER_EMAILS:?}" "${SIGNER_FINGERPRINTS:?}"
	export GNUPGHOME="$work/gnupg"
	mkdir -m 700 "$GNUPGHOME"
	# shellcheck disable=SC2086 # Intentional word splitting of the email list.
	gpg --batch --quiet --auto-key-locate clear,wkd --locate-keys $SIGNER_EMAILS >/dev/null
	status=$(git -C "$work/repo" verify-tag --raw "$TAG" 2>&1) || {
		echo "$status" >&2
		echo "ERROR: invalid signature on $TAG" >&2
		exit 1
	}
	# VALIDSIG ends with the primary key fingerprint.
	signer=$(echo "$status" | awk '$2 == "VALIDSIG" {print $NF}')
	ok=0
	for fpr in $SIGNER_FINGERPRINTS; do
		[ "$signer" = "$fpr" ] && ok=1
	done
	if [ "$ok" != 1 ]; then
		echo "ERROR: $TAG signed by unexpected key '$signer'" >&2
		exit 1
	fi
	echo "    signed by $signer"
	;;
ssh)
	: "${SIGNER_PRINCIPAL:?}" "${SIGNER_KEY:?}"
	echo "$SIGNER_PRINCIPAL namespaces=\"git\" $SIGNER_KEY" >"$work/allowed_signers"
	git -C "$work/repo" -c gpg.ssh.allowedSignersFile="$work/allowed_signers" verify-tag "$TAG" 2>&1 || {
		echo "ERROR: invalid signature on $TAG" >&2
		exit 1
	}
	;;
*)
	echo "ERROR: unknown SIG_TYPE $SIG_TYPE" >&2
	exit 1
	;;
esac

actual=$(git -C "$work/repo" rev-parse "$TAG^{commit}")
if [ "$actual" != "$COMMIT" ]; then
	echo "ERROR: $TAG points to $actual, expected pinned $COMMIT" >&2
	exit 1
fi
echo "    commit $actual matches pin"

echo "==> Exporting to $DEST"
rm -rf "$DEST"
mkdir -p "$DEST"
git -C "$work/repo" archive --format=tar "$TAG" | tar -x -C "$DEST"
# Nested .gitignore files would hide vendored files from this repository.
find "$DEST" -name .gitignore -type f -delete

cat >"$DEST/.vendor-info" <<INFO
repo=$REPO
tag=$TAG
commit=$COMMIT
signature=$SIG_TYPE
INFO
echo "==> Done: $(du -sh "$DEST" | cut -f1)"
