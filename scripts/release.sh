#!/bin/sh
# release.sh packages an already-built universal binary (make universal) into
#   dist/stalewatch-<version>-darwin-universal.tar.gz
#   dist/stalewatch-<version>-darwin-universal.tar.gz.sha256
# and prints the sha256 for the Homebrew formula
# (packaging/homebrew/stalewatch.rb.template).
#
# It never uploads, tags or pushes anything. Run it via `make dist`.
#
# Signing and notarization are placeholders: they need an Apple Developer ID
# Application certificate and a notarytool keychain profile, which this
# project does not have yet. When the owner has them, the steps are:
#
#   1. Sign with the hardened runtime:
#        codesign --force --options runtime --timestamp \
#          --sign "Developer ID Application: <OWNER NAME> (<TEAM ID>)" dist/stalewatch
#   2. Zip and submit for notarization (command-line binaries cannot be
#      stapled; Gatekeeper checks the ticket online):
#        ditto -c -k dist/stalewatch dist/stalewatch.zip
#        xcrun notarytool submit dist/stalewatch.zip \
#          --keychain-profile "<NOTARYTOOL PROFILE>" --wait
#   3. Verify: codesign --verify --strict --verbose=2 dist/stalewatch
#
# Set STALEWATCH_SIGN_IDENTITY to run step 1 here; notarization stays manual.
set -eu

version="${1:?usage: release.sh <version>}"
bin="dist/stalewatch"
[ -x "$bin" ] || { echo "release.sh: $bin missing; run make universal first" >&2; exit 1; }

if [ -n "${STALEWATCH_SIGN_IDENTITY:-}" ]; then
	codesign --force --options runtime --timestamp --sign "$STALEWATCH_SIGN_IDENTITY" "$bin"
else
	echo "release.sh: not signing (STALEWATCH_SIGN_IDENTITY unset); the binary is unsigned" >&2
fi

name="stalewatch-${version}-darwin-universal"
stage="dist/${name}"
rm -rf "$stage"
mkdir -p "$stage"
cp "$bin" "$stage/stalewatch"
cp README.md LICENSE SECURITY.md "$stage/"
tar -C dist -czf "dist/${name}.tar.gz" "$name"
rm -rf "$stage"
(cd dist && shasum -a 256 "${name}.tar.gz" > "${name}.tar.gz.sha256")
echo "built dist/${name}.tar.gz"
cat "dist/${name}.tar.gz.sha256"
