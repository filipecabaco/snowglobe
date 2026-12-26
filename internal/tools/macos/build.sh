#!/bin/sh
# Builds snowglobe-vm for macOS on Apple silicon with Docker, on Linux (or a Mac), and signs it (ad
# hoc) with the com.apple.security.hypervisor entitlement, as runtime/sign-macos.sh does on a Mac.
#
#   sh build.sh OUT_DIR   (OUT_DIR/snowglobe-vm; CACHE_DIR keeps the crates and the build)
#
# There is no Apple SDK here: stubs/ names the functions snowglobe-vm calls in the system's
# libraries. Calling another fails the link ("undefined symbol: _name"): add it to its library's.
set -eu
[ $# -eq 1 ] || { echo "usage: sh build.sh OUT_DIR" >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1"
out=$(cd "$1" && pwd)
cache=${CACHE_DIR:-$out/.cache}
mkdir -p "$cache/registry" "$cache/git" "$cache/target"
cache=$(cd "$cache" && pwd)
docker build -q -t snowglobe-vm-macos "$here"
docker run --rm -v "$here/../runtime:/src:ro" -v "$here/stubs:/stubs:ro" -v "$out:/out" \
  -v "$cache/registry:/usr/local/cargo/registry" -v "$cache/git:/usr/local/cargo/git" -v "$cache/target:/target" \
  -e CARGO_TARGET_DIR=/target -e CARGO_NET_GIT_FETCH_WITH_CLI=true -e MACOSX_DEPLOYMENT_TARGET=11.0 \
  -e RUSTFLAGS="-C link-arg=-F/stubs/Frameworks -C link-arg=-L/stubs/lib -C strip=symbols" \
  -e OWNER="$(id -u):$(id -g)" -w /src snowglobe-vm-macos sh -euc '
    cargo zigbuild --release --locked --target aarch64-apple-darwin
    cp /target/aarch64-apple-darwin/release/snowglobe-vm /out/snowglobe-vm
    rcodesign sign --entitlements-xml-file hypervisor.entitlements /out/snowglobe-vm
    # Without the entitlement a kernel stays with the JIT, without a word
    rcodesign print-signature-info /out/snowglobe-vm | grep -q com.apple.security.hypervisor
    chown -R "$OWNER" /out/snowglobe-vm /target /usr/local/cargo/registry /usr/local/cargo/git'
echo "built $out/snowglobe-vm for macOS (arm64)"
