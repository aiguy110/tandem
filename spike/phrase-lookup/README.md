# Invite phrase lookup spike (roadmap 8.1)

Evidence for `docs/federation.md` "Invite phrases"; not for master.

- `phrase/` (Go): key derivation, record building and signing, HTTPS relay PUT/GET with net/http.
- `lookup/` (Rust): the DHT part, as iroh-helper would do it, with the `mainline` crate.
- `run.sh`: batches between this host and `outpost`; `udp-blocked.sh`: UDP dropped except DNS.
- `stats.py <dir>`: success counts and percentiles.

Build: `CGO_ENABLED=0 go build -o ../bin/phrase .` in `phrase/`; `cargo build --release --target
x86_64-unknown-linux-musl` in `lookup/`, then copy the binary to `bin/`. Copy `bin/*` to
`outpost:/tmp/ps/`.
