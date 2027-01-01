//! Tandem's Iroh transport helper.
//!
//! The Go daemon owns identity, authorization and state. It starts this process and writes
//! one JSON `Config` line on stdin; closing stdin stops the helper. Events go to stdout, one
//! JSON object per line. Each QUIC stream is one Unix-socket connection that starts with a
//! JSON line and then carries raw bytes, so Go sees an ordinary net.Conn:
//!   dial:   Go connects to `dial_socket`, sends `Dial`, reads `{"ok":true}` or `{"error":…}`
//!   accept: the helper connects to `accept_socket` and sends `{"peer":…,"alpn":…}`
//! `dial_socket` also takes `DhtRequest`s, one per connection, which only get a JSON line back:
//! `{"nodes":n}` for a put, `{"payload":hex or null}` for a get, or `{"error":…}`.
use std::{collections::HashMap, net::SocketAddr, path::PathBuf, sync::Arc, time::Duration};

use futures_lite::StreamExt;
use iroh::{
    Endpoint, EndpointAddr, EndpointId, RelayConfig, RelayMap, RelayMode, RelayUrl, SecretKey,
    TransportAddr, Watcher,
    endpoint::{Connection, PortmapperConfig, RecvStream, SendStream, presets},
};
use mainline::{Dht, MutableItem};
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
    relays: Vec<RelayUrl>,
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

/// One operation on the BitTorrent Mainline DHT. `payload` is a signed BEP 44 item as pkarr
/// relays take it: signature (64 bytes), sequence number (8, big-endian), value.
#[derive(Deserialize)]
struct DhtRequest {
    dht: DhtOp,
    key: String,
    #[serde(default)]
    payload: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "lowercase")]
enum DhtOp {
    Put,
    Get,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum Request {
    Dial(Dial),
    Dht(DhtRequest),
}

const DHT_BOOTSTRAP: [&str; 3] =
    ["router.bittorrent.com:6881", "dht.transmissionbt.com:6881", "dht.libtorrent.org:25401"];

/// Runs a request on a DHT node of its own: one that kept running on a public address would
/// start to serve the DHT to others.
async fn dht(req: DhtRequest) -> Result<serde_json::Value, Error> {
    let key: [u8; 32] = hex::decode(&req.key)?.try_into().map_err(|_| "bad DHT key")?;
    let dht = Dht::builder().bootstrap(&DHT_BOOTSTRAP).build()?.as_async();
    match req.dht {
        DhtOp::Put => {
            let p = hex::decode(&req.payload)?;
            let (sig, rest) = p.split_first_chunk::<64>().ok_or("short DHT payload")?;
            let (seq, value) = rest.split_first_chunk::<8>().ok_or("short DHT payload")?;
            let item = MutableItem::new_signed_unchecked(key, *sig, value, i64::from_be_bytes(*seq), None);
            let put = tokio::time::timeout(Duration::from_secs(30), dht.put_mutable(item, None));
            let stored = put.await.map_err(|_| "the DHT did not answer in time")??;
            Ok(json!({"nodes": stored.stored_at}))
        }
        DhtOp::Get => {
            let mut items = dht.get_mutable(&key, None, None);
            let found = tokio::time::timeout(Duration::from_secs(10), items.next()).await;
            if let Ok(Some(i)) = found {
                let payload = [&i.signature()[..], &i.seq().to_be_bytes(), i.value()].concat();
                return Ok(json!({"payload": hex::encode(payload)}));
            }
            // Silence means "not there" only from nodes that were reached.
            let reached = tokio::time::timeout(Duration::from_secs(5), dht.bootstrapped()).await;
            if !reached.unwrap_or(false) {
                return Err("no DHT node answers".into());
            }
            Ok(json!({"payload": null}))
        }
    }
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
    accept_socket: PathBuf,
    /// One connection per (peer, ALPN), whichever side made it, so a peer that can only dial
    /// out is still reachable. The slot lock makes concurrent dials share it.
    conns: Mutex<HashMap<(EndpointId, String), Slot>>,
}

impl Node {
    async fn slot(&self, peer: EndpointId, alpn: &str) -> Slot {
        self.conns.lock().await.entry((peer, alpn.to_string())).or_default().clone()
    }

    async fn open(self: &Arc<Self>, dial: Dial) -> Result<(SendStream, RecvStream), Error> {
        let id: EndpointId = dial.addr.id.parse()?;
        let slot = self.slot(id, &dial.alpn).await;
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
        ).await.map_err(|_| "no answer from the peer")??;
        self.serve(conn.clone());
        let stream = conn.open_bi().await?;
        *slot = Some(conn);
        Ok(stream)
    }

    async fn serve_dial(self: Arc<Self>, sock: UnixStream) -> Result<(), Error> {
        let mut sock = BufReader::new(sock);
        let mut line = String::new();
        sock.read_line(&mut line).await?;
        let opened = match serde_json::from_str(&line) {
            Ok(Request::Dial(dial)) => self.open(dial).await,
            Ok(Request::Dht(req)) => {
                let reply = dht(req).await.unwrap_or_else(|e| json!({"error": e.to_string()}));
                sock.write_all(format!("{reply}\n").as_bytes()).await?;
                return Ok(());
            }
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

    async fn accept(self: Arc<Self>) {
        while let Some(incoming) = self.endpoint.accept().await {
            let node = self.clone();
            tokio::spawn(async move {
                let Ok(conn) = incoming.await else { return };
                node.serve(conn.clone());
                let alpn = String::from_utf8_lossy(conn.alpn()).into_owned();
                let slot = node.slot(conn.remote_id(), &alpn).await;
                // The newest one wins: a peer that dials again may have lost the old one
                // without a goodbye.
                *slot.lock().await = Some(conn);
            });
        }
    }

    /// Hands every stream the peer opens on `conn` to Go.
    fn serve(self: &Arc<Self>, conn: Connection) {
        tokio::spawn(report_paths(conn.clone()));
        let node = self.clone();
        tokio::spawn(async move {
            let header = format!("{}\n", json!({
                "peer": conn.remote_id().to_string(),
                "alpn": String::from_utf8_lossy(conn.alpn()),
            }));
            while let Ok((send, recv)) = conn.accept_bi().await {
                let (node, header) = (node.clone(), header.clone());
                tokio::spawn(async move {
                    let Ok(mut sock) = UnixStream::connect(&node.accept_socket).await else { return };
                    if sock.write_all(header.as_bytes()).await.is_ok() {
                        splice(sock, send, recv).await;
                    }
                });
            }
            // Forget the connection unless a newer one took its place.
            let key = (conn.remote_id(), String::from_utf8_lossy(conn.alpn()).into_owned());
            let mut conns = node.conns.lock().await;
            if let Some(slot) = conns.get(&key)
                && slot.try_lock().is_ok_and(|c| c.as_ref().is_none_or(|c| c.close_reason().is_some()))
            {
                conns.remove(&key);
            }
        });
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

/// Reports the path in use whenever it changes. A peer can have several connections, so
/// each event names its own.
async fn report_paths(conn: Connection) {
    let (peer, id) = (conn.remote_id().to_string(), conn.stable_id());
    let mut last = String::new();
    loop {
        if let Some(reason) = conn.close_reason() {
            event(json!({"event": "closed", "peer": peer, "conn": id, "reason": reason.to_string()}));
            return;
        }
        let now = conn.paths().iter().find(|p| p.is_selected()).map(|p| {
            let kind = if p.is_relay() { "relay" } else { "direct" };
            (kind, format!("{:?}", p.remote_addr()), p.rtt().as_micros())
        });
        if let Some((kind, remote, rtt)) = now
            && last != remote
        {
            event(json!({"event": "path", "peer": peer, "conn": id, "kind": kind, "remote": remote, "rtt_us": rtt}));
            last = remote;
        }
        tokio::time::sleep(Duration::from_secs(1)).await;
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
    for url in cfg.relays {
        relays.insert(url.clone(), Arc::new(RelayConfig::from(url)));
    }
    let mode = if relays.is_empty() { RelayMode::Disabled } else { RelayMode::Custom(relays) };
    let key: [u8; 32] = hex::decode(&cfg.secret_key)?.try_into().map_err(|_| "bad secret key")?;

    // Minimal, not N0: the N0 preset publishes this endpoint's address to public DNS.
    let endpoint = Endpoint::builder(presets::Minimal)
        .secret_key(SecretKey::from_bytes(&key))
        .alpns(cfg.alpns.iter().map(|a| a.as_bytes().to_vec()).collect())
        .relay_mode(mode)
        .portmapper_config(PortmapperConfig::Disabled)
        .bind()
        .await?;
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
                    "error": s.last_error().map(|e| e.to_string())}));
            }
        }
    });
    let node = Arc::new(Node {
        endpoint: endpoint.clone(),
        accept_socket: cfg.accept_socket,
        conns: Default::default(),
    });
    tokio::spawn(node.clone().accept());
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
