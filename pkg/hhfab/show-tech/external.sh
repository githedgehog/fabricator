#!/bin/bash
# Copyright 2025 Hedgehog
# SPDX-License-Identifier: Apache-2.0

# show-tech.sh: Collect diagnostics from a VLAB virtual external node.
# It is a Flatcar server VM that runs FRR as a docker container ("frr",
# quay.io/frrouting/frr) via frr.service. There is no host vtysh, so run it
# inside the container. This captures the BGP speaker state that the plain
# server show-tech omits. Best-effort: every command is allowed to fail.
set +e

# FRR has no host vtysh wrapper; exec into the frr container.
vtysh() { docker exec frr vtysh "$@"; }

OUTPUT_FILE="/tmp/show-tech.log"

: > "$OUTPUT_FILE"

# ---------------------------
# Basic System / Network
# ---------------------------
{
  echo "=== System Information ==="
  uname -a
  cat /etc/os-release
  echo -e "\n=== Interfaces (ip -br addr) ==="
  ip -br addr
  echo -e "\n=== Routes (all tables) ==="
  ip route show table all
  echo -e "\n=== Neighbors (ARP/ND) ==="
  ip neigh
} >> "$OUTPUT_FILE" 2>&1

# ---------------------------
# Flow state + counters
# ---------------------------
# Collected early: an unanswered SYN stays in the connection tracking table for
# 120 s, a flow closed by RST only for 10 s.
{
  echo -e "\n=== flow state collection time ==="
  date -u +"%Y-%m-%dT%H:%M:%S.%3NZ"
  echo -e "\n=== conntrack -L ==="
  sudo conntrack -L -o ktimestamp
  echo -e "\n=== conntrack -S ==="
  sudo conntrack -S
  echo -e "\n=== iptables-save -c ==="
  sudo iptables-save -c
  echo -e "\n=== Interface Statistics (ip -s -s link) ==="
  ip -s -s link show
  echo -e "\n=== NIC Statistics (ethtool -S, nonzero only) ==="
  for dev in /sys/class/net/*/device; do
    [ -e "$dev" ] || continue
    nic=$(basename "$(dirname "$dev")")
    echo "--- $nic ---"
    ethtool -S "$nic" | awk -F: 'NF==2 && $2+0 != 0 {print}'
  done
  echo -e "\n=== Protocol counters (nstat -as) ==="
  nstat -as
} >> "$OUTPUT_FILE" 2>&1

# ---------------------------
# FRR container + service
# ---------------------------
{
  echo -e "\n=== docker ps -a ==="
  docker ps -a
  echo -e "\n=== frr.service / frr-reload.service status ==="
  systemctl status --no-pager frr.service frr-reload.service
  echo -e "\n=== journalctl -u frr.service (last 300) ==="
  journalctl -u frr.service --no-pager -n 300
  echo -e "\n=== docker logs frr (last 300) ==="
  docker logs --tail 300 frr
  echo -e "\n=== /var/run/frr/frr.log (last 300) ==="
  # frr.conf sets "log file /var/run/frr/frr.log debug" inside the container;
  # that path is owned by the container's frr user, so a host-side tail hits
  # Permission denied even when the path exists on the host. Read it via
  # docker exec instead, same as the vtysh wrapper above.
  docker exec frr tail -n 300 /var/run/frr/frr.log
} >> "$OUTPUT_FILE" 2>&1

# ---------------------------
# BGP state (via the vtysh wrapper -> docker exec frr vtysh)
# ---------------------------
{
  echo -e "\n=== show bgp summary ==="
  vtysh -c "show bgp summary"
  echo -e "\n=== show bgp vrf all summary ==="
  vtysh -c "show bgp vrf all summary"
  echo -e "\n=== show bgp vrf all neighbors ==="
  vtysh -c "show bgp vrf all neighbors"
  # The zebra route ages in "show ip route vrf all" are relative to the
  # collection instant; they show how long ago Zebra last updated the route,
  # not when a BGP prefix first arrived. For a stable BGP-learned route the
  # two coincide, so it bounds the arrival time. The kernel table above has
  # no timestamps, frr.log carries no per-UPDATE lines, and the compact BGP
  # table below has no ages, it only lists the paths.
  echo -e "\n=== collection time ==="
  date -u +"%Y-%m-%dT%H:%M:%S.%3NZ"
  echo -e "\n=== show ip route vrf all ==="
  vtysh -c "show ip route vrf all"
  echo -e "\n=== show bgp vrf all ipv4 unicast ==="
  vtysh -c "show bgp vrf all ipv4 unicast"
  echo -e "\n=== running-config ==="
  vtysh -c "show running-config"
} >> "$OUTPUT_FILE" 2>&1

# ---------------------------
# Listeners: is anything answering BGP on :179?
# ---------------------------
{
  echo -e "\n=== ss -tlnp ==="
  ss -tlnp
  echo -e "\n=== :179 listeners ==="
  ss -tlnp | grep -E ':179( |$)' || echo "(nothing listening on :179)"
} >> "$OUTPUT_FILE" 2>&1

# ---------------------------
# FRR config files
# ---------------------------
{
  for f in /etc/frr/frr.conf /etc/frr/daemons /etc/frr/vtysh.conf; do
    echo -e "\n=== $f ==="
    cat "$f"
  done
} >> "$OUTPUT_FILE" 2>&1
