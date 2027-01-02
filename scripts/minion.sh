#!/bin/sh
# Private Linux installer; also works as `curl ... | sh -s -- [--stay]`.
set -eu
umask 077

fail() { printf 'minion: %s\n' "$*" >&2; exit 1; }

# Validate options before downloading; the phrase is never an option.
need_key=false
for option do
    if "$need_key"; then
        [ -n "$option" ] || fail '--home-key needs a key'
        need_key=false
        continue
    fi
    case "$option" in
        --stay|--home-key=*) ;;
        --home-key) need_key=true ;;
        *) fail 'usage: sh -s -- [--stay] [--home-key KEY]' ;;
    esac
done
if "$need_key"; then fail '--home-key needs a key'; fi

[ "$(uname -s)" = Linux ] || fail 'Linux is required'
case "$(uname -m)" in
    x86_64) arch=amd64; musl=/lib/ld-musl-x86_64.so.1 ;;
    aarch64) arch=arm64; musl=/lib/ld-musl-aarch64.so.1 ;;
    *) fail 'supported architectures are amd64 and arm64' ;;
esac
if (ldd --version 2>&1 || :) | grep -qi musl; then
    libc=musl
elif command -v getconf >/dev/null 2>&1 && getconf GNU_LIBC_VERSION >/dev/null 2>&1; then
    libc=glibc
elif [ -x "$musl" ]; then
    libc=musl
else
    fail 'could not identify glibc or musl'
fi
for tool in curl sha256sum gzip mktemp; do
    command -v "$tool" >/dev/null 2>&1 || fail "$tool is required; install it using your system package manager"
done
case "${HOME:-}" in /*) ;; *) fail 'HOME must be an absolute path' ;; esac
install_home=$(CDPATH='' cd "$HOME" && pwd -P) || fail 'could not resolve HOME'
[ "$install_home" != / ] || fail 'HOME must not be /'

base=https://github.com/aiguy110/tandem/releases
fetch() { curl -qfsSL --proto '=https' --proto-redir '=https' "$@"; }
latest=$(fetch -I -o /dev/null -w '%{url_effective}' "$base/latest") || fail 'could not resolve the latest release'
case "$latest" in "$base/tag/"*) tag=${latest#"$base/tag/"} ;; *) fail 'unexpected latest release URL' ;; esac
case "$tag" in ''|*[!A-Za-z0-9._+-]*) fail 'unexpected latest release tag' ;; esac
case "$tag" in v[0-9]*) ;; *) fail 'unexpected latest release tag' ;; esac

# Until exec, only this script owns the directory. The private Tandem process
# takes over cleanup on approval failure, explicit stop, dismissal or expiry.
dir=$(mktemp -d "$install_home/.tandem-minion.XXXXXXXXXX") || fail 'could not create a private installation directory'
trap 'rm -rf -- "$dir"' 0
trap 'exit 1' HUP INT TERM

download() {
    asset=$1
    url=$base/download/$tag/$asset
    fetch -o "$dir/$asset" "$url" && fetch -o "$dir/$asset.sha256" "$url.sha256" ||
        fail "release $tag does not provide $asset and its checksum"
    read -r expected rest < "$dir/$asset.sha256" || fail "invalid checksum for $asset"
    case "$expected" in ''|*[!0-9a-f]*) fail "invalid checksum for $asset" ;; esac
    [ "${#expected}" -eq 64 ] || fail "invalid checksum for $asset"
    actual=$(sha256sum < "$dir/$asset") || fail "could not hash $asset"
    [ "${actual%% *}" = "$expected" ] || fail "checksum mismatch for $asset"
    rm -- "$dir/$asset.sha256"
}

tandem_asset=tandem_linux_$arch
omp_asset=omp_linux_${arch}_${libc}.gz
download "$tandem_asset"
download "$omp_asset"
mv -- "$dir/$tandem_asset" "$dir/tandem"
gzip -dc "$dir/$omp_asset" > "$dir/omp" || fail 'could not decompress omp'
rm -- "$dir/$omp_asset"
chmod 700 "$dir/tandem" "$dir/omp"

if [ "$libc" = musl ]; then
    if ! "$musl" --list "$dir/omp" > "$dir/loader.log" 2>&1; then
        cat "$dir/loader.log" >&2
        if grep -Eq 'libstdc\+\+|libgcc' "$dir/loader.log"; then
            fail 'musl omp requires the libstdc++ and libgcc packages (on Alpine: apk add libstdc++ libgcc); this installer does not install packages'
        fi
        fail 'musl omp failed its dynamic loader check'
    fi
    rm -- "$dir/loader.log"
fi

printf 'tandem-minion-v1\n' > "$dir/install"
# The launcher warns before reading /dev/tty (never this script's stdin), or
# acts on the operator's TANDEM_MINION_PHRASE in unattended installs.
exec "$dir/tandem" minion "$@"
