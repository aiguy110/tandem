#!/usr/bin/env bash
# Two real networks: this host (home NAT) and `outpost` (AWS). Results: $OUT/<name>.jsonl
set -u
cd "$(dirname "$0")"; OUT=${OUT:-/tmp/ps/out}; mkdir -p "$OUT"
PK=https://relay.pkarr.org PB=https://pkarr.pubky.org IR=https://dns.iroh.link/pkarr
L() { "bin/$@"; }; R() { ssh outpost "/tmp/ps/$*"; }
batch() { # name publisher finder count size
  local n=$1 pub=$2 find=$3; bin/phrase make -n $4 -size $5 > $OUT/$n.rec
  $pub lookup put cold < $OUT/$n.rec > $OUT/$n.put.dht.jsonl 2>/dev/null
  $find lookup get cold < $OUT/$n.rec > $OUT/$n.get.dht.jsonl 2>/dev/null
  $find phrase get -relay $PK < $OUT/$n.rec > $OUT/$n.get.pk.jsonl
  $find phrase get -relay $PB < $OUT/$n.rec > $OUT/$n.get.pb.jsonl
}
relay() { # name url publisher finder count
  local n=$1 url=$2 pub=$3 find=$4; bin/phrase make -n $5 > $OUT/$n.rec
  $pub phrase put -relay $url < $OUT/$n.rec > $OUT/$n.put.jsonl
  $find phrase get -relay $url < $OUT/$n.rec > $OUT/$n.get.same.jsonl
  [ $url = $IR ] || $find lookup get cold < $OUT/$n.rec > $OUT/$n.get.dht.jsonl 2>/dev/null
}
bin/phrase make -n 30 > $OUT/age.rec; L lookup put cold < $OUT/age.rec > $OUT/age.put.jsonl 2>/dev/null
( T0=$(date +%s); for m in 0 15 30 60 90 120; do
  s=$(( T0 + m*60 - $(date +%s) )); [ $s -gt 0 ] && sleep $s
  R lookup get cold < $OUT/age.rec > $OUT/age.get.$m.jsonl 2>/dev/null; done; echo "age done" ) &
batch home2aws L R 50 0; batch aws2home R L 50 0; batch big L R 10 872
relay pk $PK L R 20; relay pb $PB L R 20; relay ir $IR L R 20
echo "batches done"; wait
