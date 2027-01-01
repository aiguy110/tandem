//! `lookup put|get cold|warm`: DHT side of the phrase spike. Reads records (JSON lines from
//! `phrase make`) on stdin, writes one result per line. cold = a new DHT node per record, as
//! a host that has just been asked for a lookup; warm = one node for all of them.
use std::{io::BufRead, time::{Duration, Instant}};
use futures_lite::StreamExt;
use mainline::{Dht, MutableItem, async_dht::AsyncDht};
use serde::Deserialize;
use serde_json::json;

#[derive(Deserialize)]
struct Record { n: usize, pubkey: String, payload: String }

/// Without relay.pkarr.org, a default bootstrap node that also answers from its relay cache, so
/// a hit proves that the record is on ordinary DHT nodes.
const BOOTSTRAP: [&str; 3] = ["router.bittorrent.com:6881", "dht.transmissionbt.com:6881", "dht.libtorrent.org:25401"];

fn node() -> AsyncDht { Dht::builder().bootstrap(&BOOTSTRAP).build().expect("dht").as_async() }

#[tokio::main]
async fn main() {
    let args: Vec<String> = std::env::args().collect();
    let (op, cold) = (args[1].as_str(), args[2] == "cold");
    let mut dht = node();
    if !cold { dht.bootstrapped().await; }
    for line in std::io::stdin().lock().lines() {
        let r: Record = serde_json::from_str(&line.unwrap()).unwrap();
        let key: [u8; 32] = hex::decode(&r.pubkey).unwrap().try_into().unwrap();
        let p = hex::decode(&r.payload).unwrap();
        let start = Instant::now();
        if cold { dht = node(); }
        let ms = |s: Instant| s.elapsed().as_millis() as u64;
        let out = match op {
            "put" => {
                let seq = i64::from_be_bytes(p[64..72].try_into().unwrap());
                let item = MutableItem::new_signed_unchecked(key, p[..64].try_into().unwrap(), &p[72..], seq, None);
                match dht.put_mutable(item, None).await {
                    Ok(o) => json!({"ok": true, "stored": format!("{:?}", o.stored_at)}),
                    Err(e) => json!({"ok": false, "error": e.to_string()}),
                }
            }
            _ => {
                let mut s = dht.get_mutable(&key, None, None);
                match tokio::time::timeout(Duration::from_secs(60), s.next()).await {
                    Ok(Some(i)) => json!({"ok": i.value() == &p[72..], "found": true}),
                    Ok(None) => json!({"ok": false, "error": "not found"}),
                    Err(_) => json!({"ok": false, "error": "timeout"}),
                }
            }
        };
        let mut out = out;
        out["n"] = r.n.into();
        out["ms"] = ms(start).into();
        println!("{out}");
    }
    let i = dht.info().await;
    eprintln!("{i:?}");
}
