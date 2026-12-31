#!/usr/bin/env bash
# Runs the lab scenarios. Usage: sudo ./scenarios.sh <serve impl> <dial impl> [scenario…]
# Run as: sudo -E. Needs driver/spike, and a relay binary at $RELAY with $W/relay.toml.
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"; W="${W:-/tmp/iroh-spike/t}"; RELAY="${RELAY:-/tmp/iroh-spike/relay/bin/iroh-relay}"
SI=$1 DI=$2; shift 2; cd "$W"; rm -f *.log *.json; chown "$SUDO_UID" .
in_ns() { ip netns exec "$1" setpriv --reuid "$SUDO_UID" --regid "$SUDO_GID" --clear-groups env HOME=/tmp SSL_CERT_FILE="$W/ca.pem" "${@:2}"; }
dns_up() { ip netns exec iroh-net python3 "$here/lab-dns.py" & }
relay_up() { ip netns exec iroh-net "$RELAY" -c relay.toml >relay.log 2>&1 & sleep 1; }
relay_down() { pkill -x iroh-relay; }
R="-relay https://relay.test -token labtoken"
opts() { [[ $1 == rust ]] && echo "-ca ca.pem"; }
serve() { rm -f addr.json; in_ns iroh-a "$here/driver/spike" serve -impl $SI -key a.key -addr addr.json $(opts $SI) "$@" >>serve.log 2>&1 & for i in $(seq 150); do sleep 0.1; [[ -n "${NORELAY:-}" ]] && break; jq -e ".relays|length>0" addr.json >/dev/null 2>&1 && break; done; echo "  home relay after ${i}00 ms"; sleep 1; }
dial() { in_ns iroh-b "$here/driver/spike" dial -impl $DI -addr addr.json $(opts $DI) "$@" >dial.log 2>&1; grep -E 'RESULT|BULK|FAIL|last error' dial.log; grep -oE '"?kind\\?":\\"[a-z]+\\".*at=.*' dial.log | tr -d '\\"' | sed -E 's/peer:[0-9a-f]+,//; s/^/  path /'; }
stop() { pkill -x spike; sleep 1; }
fresh() { stop; relay_down; env SYMMETRIC="${1:-}" "$here/lab.sh" up; dns_up; relay_up; : >serve.log; }
s_holepunch() { fresh; serve $R; dial $R -no-direct-hints -for 5s -mb 50; }
s_forced_relay() { fresh; serve $R -relay-only; dial $R -relay-only -for 4s -mb 50; }
s_udp_blocked() { fresh; ip netns exec iroh-nata nft insert rule ip filter forwarding meta l4proto udp drop; ip netns exec iroh-nata nft insert rule ip filter forwarding meta l4proto udp ct original proto-dst 53 accept; serve $R; dial $R -for 4s; }
s_symmetric_nat() { fresh 1; serve $R; dial $R -for 5s; }
s_address_change() { fresh; serve $R
  (sleep 5; echo "  a moves networks at $(date +%T.%3N)" >&2; ip -n iroh-a link set eth1 up; ip -n iroh-a link set eth0 down; ip -n iroh-a route replace default via 192.168.3.1) & dial $R -for 20s; }
s_restart() { fresh; rm -f a.key; serve $R; id1=$(jq -r .id addr.json); cp addr.json old.json
  stop; serve $R; id2=$(jq -r .id addr.json); [[ $id1 == "$id2" ]] && echo "  same endpoint ID" || echo "  ENDPOINT ID CHANGED"
  echo "  old address:  $(jq -c .direct old.json)"; echo "  new address:  $(jq -c .direct addr.json)"
  cp old.json addr.json; dial $R -for 3s; }
s_relay_restart() { fresh; serve $R -relay-only
  (sleep 4; relay_down; sleep 3; echo "  relay back at $(date +%T.%3N)" >&2; relay_up) & dial $R -relay-only -for 20s; }
s_bad_token() { fresh; serve -relay https://relay.test -token wrong; grep -oE 'denied.{0,60}|auth.{0,80}' serve.log | head -2; }
s_custom_and_none() { fresh; serve $R; dial -for 5s -no-direct-hints -relay https://relay.test -token labtoken; }
s_importer_public() { fresh; serve $R
  echo "  importer has only public relays, no token:"; dial -public -relay-only -for 3s
  echo "  importer also given the issuer's relay and token:"; dial -public $R -relay-only -for 3s; }
s_idle() { fresh; for mode in "none" "relay"; do ip netns exec iroh-a timeout 25 tcpdump -nni any not icmp6 and not arp >cap.log 2>/dev/null & sleep 1
  if [[ $mode == none ]]; then serve; else serve $R; fi; sleep 19; stop; echo "  idle 20s, relays=$mode: $(grep -c . cap.log) packets; to: $(grep -oE '> [0-9a-f.:]+' cap.log | sort | uniq -c | sort -rn | head -4 | tr '\n' ' ')"; sleep 3; done; }
for s in "${@:-holepunch}"; do echo "== $s ($SI serves, $DI dials)"; s_$s; done
stop; relay_down; true
"$here/lab.sh" down
