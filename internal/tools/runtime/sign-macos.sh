#!/bin/sh
# Signs snowglobe-vm (ad hoc) with the com.apple.security.hypervisor entitlement, without which
# Hypervisor.framework refuses to make a VM and a kernel's CPUs stay with the JIT (src/hw.rs).
# After any strip: stripping drops the signature.
#
#   sh sign-macos.sh [PATH]   (default target/release/snowglobe-vm)
set -eu
here=$(cd "$(dirname "$0")" && pwd)
bin=${1:-$here/target/release/snowglobe-vm}
codesign --sign - --force --entitlements "$here/hypervisor.entitlements" "$bin"
codesign --display --entitlements - "$bin" 2>/dev/null | grep -q com.apple.security.hypervisor
echo "signed $bin with com.apple.security.hypervisor"
