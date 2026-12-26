# What builds snowglobe-vm for macOS (Apple silicon) on Linux: Rust, zig as the linker (it carries
# macOS's C headers and libSystem), and rcodesign, which signs Mac programs without a Mac.
FROM rust:1.100
ARG TARGETARCH
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends python3-pip >/dev/null && \
    pip install -q --no-cache-dir --break-system-packages ziglang==0.15.2 cargo-zigbuild==0.25.1 && \
    rustup target add aarch64-apple-darwin
RUN case "$TARGETARCH" in \
      arm64) arch=aarch64 sum=4af92c87ddf52f5f2d1258a3b4e56c7dcb8f1b2468df744976c5f139e031961f ;; \
      amd64) arch=x86_64 sum=dbe85cedd8ee4217b64e9a0e4c2aef92ab8bcaaa41f20bde99781ff02e600002 ;; \
    esac && \
    curl -fsSL -o /tmp/r.tar.gz "https://github.com/indygreg/apple-platform-rs/releases/download/apple-codesign%2F0.29.0/apple-codesign-0.29.0-$arch-unknown-linux-musl.tar.gz" && \
    echo "$sum  /tmp/r.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/r.tar.gz -C /usr/local/bin --strip-components=1 --wildcards '*/rcodesign' && rm /tmp/r.tar.gz && \
    rcodesign --version
