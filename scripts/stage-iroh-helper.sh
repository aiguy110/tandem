#!/usr/bin/env bash
# Build iroh-helper (a static musl binary) for the Go target and stage it where
# internal/iroh embeds it. Skips the build when the staged binary is current.
#
# --optional: a missing Rust toolchain only warns. The daemon then works, but
# cannot create or accept agent invites.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

optional=0
[[ "${1:-}" == "--optional" ]] && optional=1

case "${GOARCH:-$(uname -m)}" in
  amd64|x86_64) target=x86_64-unknown-linux-musl ;;
  arm64|aarch64) target=aarch64-unknown-linux-musl ;;
  *) echo "no Iroh helper for ${GOARCH:-$(uname -m)}" >&2; exit $((1 - optional)) ;;
esac

out=internal/iroh/bin/tandem-iroh
fingerprint="$target $(cat iroh-helper/Cargo.toml iroh-helper/Cargo.lock iroh-helper/src/*.rs | sha256sum | awk '{print $1}')"
if [[ -s "$out" && "$(cat "$out.stamp" 2>/dev/null)" == "$fingerprint" ]]; then
  echo "==> Iroh helper is up to date"
  exit 0
fi

missing() {
  if (( optional )); then
    # Embedding a helper built from other sources would be worse than none.
    rm -f "$out" "$out.stamp"
    echo "==> WARNING: $1; building without the Iroh helper (agent invites will be unavailable)" >&2
    exit 0
  fi
  echo "$1" >&2
  exit 1
}

PATH="$PATH:$HOME/.cargo/bin"
command -v cargo >/dev/null || missing "cargo is not installed (see https://rustup.rs)"
command -v musl-gcc >/dev/null || missing "musl-gcc is not installed (Debian/Ubuntu: apt install musl-tools)"
if command -v rustup >/dev/null && ! rustup target list --installed | grep -qx "$target"; then
  rustup target add "$target" || missing "could not install the Rust target $target"
fi

echo "==> Building the Iroh helper ($target)"
CC_x86_64_unknown_linux_musl=musl-gcc CC_aarch64_unknown_linux_musl=musl-gcc \
  cargo build --locked --release --manifest-path iroh-helper/Cargo.toml --target "$target" \
  || missing "the Iroh helper did not build"
cp "iroh-helper/target/$target/release/tandem-iroh" "$out.tmp"
mv -f "$out.tmp" "$out"
echo "$fingerprint" > "$out.stamp"
ls -l "$out"
