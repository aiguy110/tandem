#!/usr/bin/env bash
# Network lab for the Iroh spike: two hosts behind separate NATs and a relay between them.
#   a 192.168.1.2 -- nata 10.0.0.2 --+-- relay 10.0.0.1 (relay.test)
#   b 192.168.2.2 -- natb 10.0.0.3 --+   (a2 is a second network a can move to: 10.0.0.4)
# Usage: sudo ./lab.sh up|down; then: sudo ip netns exec iroh-a …
set -euo pipefail
N="iroh-net iroh-a iroh-b iroh-nata iroh-natb iroh-nata2"
down() { for n in $N; do ip netns pids "$n" 2>/dev/null | xargs -r kill 2>/dev/null || true; ip netns del "$n" 2>/dev/null || true; done; rm -rf /etc/netns/iroh-a /etc/netns/iroh-b /etc/netns/iroh-net; }
wire() { ip link add "$2" netns "$1" type veth peer name "$4" netns "$3"; ip -n "$1" link set "$2" up; ip -n "$3" link set "$4" up; }
nat() { # ns public lan
  wire "$1" wan iroh-net "p-${1#iroh-}"; ip -n iroh-net link set "p-${1#iroh-}" master br0
  ip -n "$1" addr add "$2/24" dev wan
  ip netns exec "$1" sysctl -qw net.ipv4.ip_forward=1
  ip netns exec "$1" nft -f - <<NFT
table ip nat {
  chain post {
    type nat hook postrouting priority 100
    oifname "wan" masquerade${SYMMETRIC:+ random,fully-random}
  }
}
table ip filter {
  # As on a real router. Accepting these would also record a flow that takes the port the
  # inside host is punching from.
  chain incoming {
    type filter hook input priority 0
    iifname "wan" ct state new drop
  }
  chain forwarding {
    type filter hook forward priority 0
    iifname "wan" ct state new drop
  }
}
NFT
}
host() { # host nat iface subnet
  wire "$1" "$3" "$2" lan; ip -n "$2" addr add "$4.1/24" dev lan; ip -n "$1" addr add "$4.2/24" dev "$3"
}
case "$1" in
down) down ;;
up)
  down
  for n in $N; do ip netns add "$n"; ip -n "$n" link set lo up; done
  ip -n iroh-net link add br0 type bridge; ip -n iroh-net link set br0 up; ip -n iroh-net addr add 10.0.0.1/24 dev br0
  nat iroh-nata 10.0.0.2; nat iroh-natb 10.0.0.3; nat iroh-nata2 10.0.0.4
  host iroh-a iroh-nata eth0 192.168.1; host iroh-b iroh-natb eth0 192.168.2; host iroh-a iroh-nata2 eth1 192.168.3
  ip -n iroh-a link set eth1 down
  ip -n iroh-a route add default via 192.168.1.1; ip -n iroh-b route add default via 192.168.2.1
  for h in iroh-a iroh-b iroh-net; do mkdir -p /etc/netns/$h; echo "10.0.0.1 relay.test" >/etc/netns/$h/hosts; echo "nameserver 10.0.0.1" >/etc/netns/$h/resolv.conf; done ;;
esac
