#!/usr/bin/env bash
# This host's network with all UDP except DNS dropped, in a container of its own.
cd "$(dirname "$0")"
export DOCKER_HOST=unix:///var/run/docker.sock
docker image inspect ps-block >/dev/null 2>&1 || printf 'FROM alpine\nRUN apk add -q iptables ca-certificates\n' | docker build -q -t ps-block - >&2
exec docker run --rm -i --cap-add NET_ADMIN -v "$PWD/bin:/b:ro" ps-block sh -c \
  'iptables -A OUTPUT -p udp ! --dport 53 -j DROP && exec "$@"' sh "$@"
