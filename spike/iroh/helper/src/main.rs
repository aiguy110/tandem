//! Tandem's Iroh transport helper (spike).
//!
//! The Go daemon owns identity, authorization and state. It starts this process and writes
//! one JSON `Config` line on stdin; closing stdin stops the helper. Events go to stdout, one
//! JSON object per line. Each QUIC stream is one Unix-socket connection that starts with a
//! JSON line and then carries raw bytes, so Go sees an ordinary net.Conn:
//!   dial:   Go connects to `dial_socket`, sends `Dial`, reads `{"ok":true}` or `{"error":…}`
//!   accept: the helper connects to `accept_socket` and sends `{"peer":…,"alpn":…}`
use std::{collections::HashMap, net::SocketAddr, path::PathBuf, sync::Arc, time::Duration};

use iroh::{
    Endpoint, EndpointAddr, EndpointId, RelayConfig, RelayMap, RelayMode, RelayUrl, SecretKey,
    TransportAddr, Watcher,
    endpoint::{Connection, PortmapperConfig, RecvStream, SendStream, presets},
    tls::CaTlsConfig,
};
use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::{
    io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader},
    net::{UnixListener, UnixStream},
    sync::Mutex,
};

type Error = Box<dyn std::error::Error + Send + Sync>;

#[derive(Deserialize)]
struct Config {
    secret_key: String,
    alpns: Vec<String>,
    dial_socket: PathBuf,
    accept_socket: PathBuf,
    #[serde(default)]
    public_relays: bool,
    #[serde(default)]
    relays: Vec<Relay>,
    /// PEM bundle trusted for relay TLS besides the built-in roots.
    #[serde(default)]
    extra_roots_pem: String,
    /// Test only: never use a direct path.
    #[serde(default)]
    relay_only: bool,
    #[serde(default)]
    port_mapping: bool,
}

#[derive(Deserialize)]
struct Relay {
    url: RelayUrl,
    #[serde(default)]
    token: String,
}

#[derive(Serialize, Deserialize)]
struct Address {
    id: String,
    #[serde(default)]
    relays: Vec<RelayUrl>,
    #[serde(default)]
    direct: Vec<SocketAddr>,
}

#[derive(Deserialize)]
struct Dial {
    addr: Address,
    alpn: String,
}

fn event(v: serde_json::Value) {
    println!("{v}");
}

fn address(a: &EndpointAddr) -> Address {
    Address {
        id: a.id.to_string(),
        relays: a.relay_urls().cloned().collect(),
        direct: a.ip_addrs().copied().collect(),
    }
}

type Slot = Arc<Mutex<Option<Connection>>>;

struct Node {
    endpoint: Endpoint,
    /// One connection per (peer, ALPN); the slot lock makes concurrent dials share it.
    conns: Mutex<HashMap<(EndpointId, String), Slot>>,
}

impl Node {
    async fn open(&self, dial: Dial) -> Result<(SendStream, RecvStream), Error> {
        let id: EndpointId = dial.addr.id.parse()?;
        let slot = self.conns.lock().await.entry((id, dial.alpn.clone())).or_default().clone();
        let mut slot = slot.lock().await;
        if let Some(conn) = slot.as_ref() {
            if let Ok(stream) = conn.open_bi().await {
                return Ok(stream);
            }
            *slot = None;
        }
        let addrs = dial.addr.relays.into_iter().map(TransportAddr::Relay)
            .chain(dial.addr.direct.into_iter().map(TransportAddr::Ip));
        let addr = EndpointAddr::from_parts(id, addrs);
        let conn = tokio::time::timeout(
            Duration::from_secs(20),
            self.endpoint.connect(addr, dial.alpn.as_bytes()),
        ).await??;
        tokio::spawn(report_paths(conn.clone()));
        let stream = conn.open_bi().await?;
        *slot = Some(conn);
        Ok(stream)
    }

    async fn serve_dial(self: Arc<Self>, sock: UnixStream) -> Result<(), Error> {
        let mut sock = BufReader::new(sock);
        let mut line = String::new();
        sock.read_line(&mut line).await?;
        let opened = match serde_json::from_str(&line) {
            Ok(dial) => self.open(dial).await,
            Err(e) => Err(e.into()),
        };
        match opened {
            Ok((send, recv)) => {
                sock.write_all(b"{\"ok\":true}\n").await?;
                // Go sends nothing after the header until it has the reply.
                splice(sock.into_inner(), send, recv).await;
            }
            Err(e) => {
                sock.write_all(format!("{}\n", json!({"error": e.to_string()})).as_bytes()).await?;
            }
        }
        Ok(())
    }
}

/// Copies both directions. A clean end becomes a half-close; a failure resets the QUIC
/// stream, so a cut-off body is never mistaken for a complete one.
async fn splice(sock: UnixStream, mut send: SendStream, mut recv: RecvStream) {
    let (mut sr, mut sw) = sock.into_split();
    let out = async {
        match tokio::io::copy(&mut sr, &mut send).await {
            Ok(_) => { send.finish().ok(); }
            Err(_) => { send.reset(1u32.into()).ok(); }
        }
    };
    let inn = async {
        match tokio::io::copy(&mut recv, &mut sw).await {
            Ok(_) => { sw.shutdown().await.ok(); }
            Err(_) => { recv.stop(1u32.into()).ok(); }
        }
    };
    tokio::join!(out, inn);
}

/// Reports the path in use whenever it changes.
async fn report_paths(conn: Connection) {
    let peer = conn.remote_id().to_string();
    let mut last = String::new();
    loop {
        if let Some(reason) = conn.close_reason() {
            event(json!({"event": "closed", "peer": peer, "reason": reason.to_string()}));
            return;
        }
        let now = conn.paths().iter().find(|p| p.is_selected()).map(|p| {
            let kind = if p.is_relay() { "relay" } else { "direct" };
            (kind, format!("{:?}", p.remote_addr()), p.rtt().as_micros())
        });
        if let Some((kind, remote, rtt)) = now
            && last != remote
        {
            event(json!({"event": "path", "peer": peer, "kind": kind, "remote": remote, "rtt_us": rtt}));
            last = remote;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
}

async fn accept(endpoint: Endpoint, socket: PathBuf) {
    while let Some(incoming) = endpoint.accept().await {
        let socket = socket.clone();
        tokio::spawn(async move {
            let Ok(conn) = incoming.await else { return };
            tokio::spawn(report_paths(conn.clone()));
            let header = format!("{}\n", json!({
                "peer": conn.remote_id().to_string(),
                "alpn": String::from_utf8_lossy(conn.alpn()),
            }));
            while let Ok((send, recv)) = conn.accept_bi().await {
                let (socket, header) = (socket.clone(), header.clone());
                tokio::spawn(async move {
                    let Ok(mut sock) = UnixStream::connect(&socket).await else { return };
                    if sock.write_all(header.as_bytes()).await.is_ok() {
                        splice(sock, send, recv).await;
                    }
                });
            }
        });
    }
}

#[tokio::main]
async fn main() -> Result<(), Error> {
    tracing_subscriber::fmt()
        .with_env_filter(tracing_subscriber::EnvFilter::from_default_env())
        .with_writer(std::io::stderr)
        .init();
    let mut stdin = BufReader::new(tokio::io::stdin());
    let mut line = String::new();
    stdin.read_line(&mut line).await?;
    let cfg: Config = serde_json::from_str(&line)?;

    let relays = if cfg.public_relays { RelayMode::Default.relay_map() } else { RelayMap::empty() };
    for r in cfg.relays {
        let mut rc = RelayConfig::from(r.url.clone());
        if !r.token.is_empty() {
            rc = rc.with_auth_token(r.token);
        }
        relays.insert(r.url, Arc::new(rc));
    }
    let mode = if relays.is_empty() { RelayMode::Disabled } else { RelayMode::Custom(relays) };
    let key: [u8; 32] = hex::decode(&cfg.secret_key)?.try_into().map_err(|_| "bad secret key")?;
    let roots = rustls_pemfile::certs(&mut cfg.extra_roots_pem.as_bytes()).collect::<Result<Vec<_>, _>>()?;

    // Minimal, not N0: the N0 preset publishes this endpoint's address to public DNS.
    let mut b = Endpoint::builder(presets::Minimal)
        .secret_key(SecretKey::from_bytes(&key))
        .alpns(cfg.alpns.iter().map(|a| a.as_bytes().to_vec()).collect())
        .relay_mode(mode)
        .ca_tls_config(CaTlsConfig::embedded().with_extra_roots(roots));
    if !cfg.port_mapping {
        b = b.portmapper_config(PortmapperConfig::Disabled);
    }
    if cfg.relay_only {
        b = b.clear_ip_transports();
    }
    let endpoint = b.bind().await?;
    let listener = UnixListener::bind(&cfg.dial_socket)?;
    event(json!({"event": "ready", "addr": address(&endpoint.addr())}));

    let ep = endpoint.clone();
    tokio::spawn(async move {
        let mut w = ep.watch_addr();
        while let Ok(a) = w.updated().await {
            event(json!({"event": "address", "addr": address(&a)}));
        }
    });
    let ep = endpoint.clone();
    tokio::spawn(async move {
        let mut w = ep.home_relay_status();
        while let Ok(list) = w.updated().await {
            for s in list {
                event(json!({"event": "relay", "url": s.url(), "connected": s.is_connected(),
                    "denied": s.auth_denied_reason(), "error": s.last_error().map(|e| e.to_string())}));
            }
        }
    });
    tokio::spawn(accept(endpoint.clone(), cfg.accept_socket));
    let node = Arc::new(Node { endpoint: endpoint.clone(), conns: Default::default() });
    tokio::spawn(async move {
        while let Ok((sock, _)) = listener.accept().await {
            tokio::spawn(node.clone().serve_dial(sock));
        }
    });

    let mut rest = Vec::new();
    stdin.read_to_end(&mut rest).await.ok();
    tokio::time::timeout(Duration::from_secs(3), endpoint.close()).await.ok();
    std::process::exit(0); // the blocking stdin reader would otherwise hold the runtime open
}
