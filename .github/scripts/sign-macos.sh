#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0

set -euo pipefail

binary="$1"
for name in MACOS_CERTIFICATE_P12_BASE64 MACOS_CERTIFICATE_PASSWORD MACOS_APPLE_ID MACOS_APPLE_ID_PASSWORD MACOS_TEAM_ID; do
  if [ -z "${!name:-}" ]; then
    printf 'secret %s is not set\n' "$name" >&2
    exit 1
  fi
done

work="$(mktemp -d)"
keychain="$work/signing.keychain-db"
keychain_password="$(uuidgen)"
keychains=()
while IFS= read -r line; do
  keychains+=("$line")
done < <(security list-keychains -d user | sed 's/^ *"//; s/"$//')
cleanup() {
  security list-keychains -d user -s "${keychains[@]}"
  security delete-keychain "$keychain" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

printf '%s' "$MACOS_CERTIFICATE_P12_BASE64" | base64 --decode > "$work/certificate.p12"

security create-keychain -p "$keychain_password" "$keychain"
security set-keychain-settings "$keychain"
security unlock-keychain -p "$keychain_password" "$keychain"
security import "$work/certificate.p12" -k "$keychain" -P "$MACOS_CERTIFICATE_PASSWORD" -T /usr/bin/codesign
security set-key-partition-list -S apple-tool:,apple: -s -k "$keychain_password" "$keychain" >/dev/null
security list-keychains -d user -s "$keychain" "${keychains[@]}"

identity="$(security find-identity -v -p codesigning "$keychain" | awk '/Developer ID Application/ { print $2; exit }')"
if [ -z "$identity" ]; then
  printf 'MACOS_CERTIFICATE_P12_BASE64 has no Developer ID Application identity\n' >&2
  exit 1
fi

codesign --force --timestamp --options runtime \
  --identifier ai.wippy.runtime \
  --entitlements "$(dirname "$0")/macos-entitlements.plist" \
  --keychain "$keychain" --sign "$identity" "$binary"
codesign --verify --strict --verbose=2 "$binary"

ditto -c -k --keepParent "$binary" "$work/notarize.zip"
credentials=(--apple-id "$MACOS_APPLE_ID" --password "$MACOS_APPLE_ID_PASSWORD" --team-id "$MACOS_TEAM_ID")
xcrun notarytool submit "$work/notarize.zip" "${credentials[@]}" \
  --wait --timeout 20m --output-format plist > "$work/result.plist"
id="$(plutil -extract id raw "$work/result.plist")"
status="$(plutil -extract status raw "$work/result.plist")"
printf 'notarization %s: %s\n' "$id" "$status"
if [ "$status" != "Accepted" ]; then
  xcrun notarytool log "$id" "${credentials[@]}" >&2 || true
  exit 1
fi
