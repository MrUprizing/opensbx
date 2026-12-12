#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -m)" != arm64 ]]; then
  echo "Apple Container requires Apple Silicon." >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# The Swift interpreter itself may lack the entitlement even on capable hardware.
cat > "$work/probe.swift" <<'SWIFT'
import Foundation
import Virtualization

let supported = VZVirtualMachine.isSupported
print("VZVirtualMachine.isSupported=\(supported)")
guard supported else {
    do {
        try VZVirtualMachineConfiguration().validate()
    } catch {
        print("Virtualization.framework diagnostic: \(error as NSError)")
    }
    exit(1)
}
SWIFT

cat > "$work/entitlements.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
    <key>com.apple.security.virtualization</key>
    <true/>
</dict>
</plist>
PLIST

xcrun swiftc "$work/probe.swift" -o "$work/probe"
codesign --force --sign - --entitlements "$work/entitlements.plist" "$work/probe"
codesign --verify --strict "$work/probe"
if ! "$work/probe"; then
  echo "The signed probe cannot use virtualization. Select a capable Apple Silicon host via OPENSBX_APPLE_RUNNER." >&2
  exit 1
fi
