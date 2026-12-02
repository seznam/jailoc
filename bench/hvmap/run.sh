#!/usr/bin/env bash
# Build hvmap with the hypervisor entitlement (as the go-microvm runner is
# signed) and print which file mappings hv_vm_map accepts.
set -euo pipefail
cd "$(dirname "$0")"
out=$(mktemp -d /tmp/hvmap-build.XXXXXX)
trap 'rm -r "$out"' EXIT
cat >"$out/entitlements.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>com.apple.security.hypervisor</key>
    <true/>
</dict>
</plist>
EOF
clang -O2 -Wall -o "$out/hvmap" hvmap.c -framework Hypervisor
codesign --entitlements "$out/entitlements.plist" --force -s - "$out/hvmap"
"$out/hvmap"
