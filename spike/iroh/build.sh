#!/usr/bin/env bash
# Builds the helper for this machine's architecture and embeds it in the driver.
set -euo pipefail
cd "$(dirname "$0")"
target="${TARGET:-$(uname -m)-unknown-linux-musl}"
(cd helper && cargo build --release --locked --target "$target")
mkdir -p driver/bin && cp "helper/target/$target/release/tandem-iroh" driver/bin/
cd driver && CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o spike .
ls -l bin/tandem-iroh spike
