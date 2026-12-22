# show-tech

Diagnostic collection system for VLAB environments. Gathers state from every
node type in parallel and saves it to `show-tech-output/` in the work
directory.

## When it runs

| Situation | Collected? |
|-----------|------------|
| VLAB exits cleanly (pass) | Only if `--force-collect-show-tech` / `HHFAB_VLAB_COLLECT_FORCE=true` |
| VM startup or post-process failure | Only if `--collect` / `HHFAB_VLAB_COLLECT=true` |
| Any on-ready step fails (inspect, connectivity, …) | Only if `--collect` / `HHFAB_VLAB_COLLECT=true` |
| Release test - individual test fails | Only if `--collect` / `HHFAB_VLAB_COLLECT=true` |
| Release test - suite setup fails | Only if `--collect` / `HHFAB_VLAB_COLLECT=true` |

The `--collect` flag (or `HHFAB_VLAB_COLLECT` env var) enables show-tech
collection on failure paths. The `--force-collect-show-tech` flag (or
`HHFAB_VLAB_COLLECT_FORCE` env var) forces show-tech collection on all
exits including success.

## Output layout

```
show-tech-output/
  runner-show-tech.log         # CI runner host diagnostics
  <vm-or-switch-name>-show-tech.log  # one file per device (SSH path)
  <vm-or-switch-name>-console.log    # console fallback if SSH failed

  # release-test per-failure layout:
  <suite-name>/
    <test-name>/
      runner-show-tech.log
      <device>-show-tech.log
      ...
    suite-setup/               # used when the suite itself fails to set up
      ...
```

## Collection method

SSH is the primary path. When SSH is unavailable (e.g. the node never came
up), an `expect` script connects via the QEMU serial console as a fallback.
Console fallback requires `expect` to be installed and credentials set via
`HHFAB_VLAB_SWITCH_USERNAME`/`_PASSWORD` (switches) or
`HHFAB_VLAB_SERVER_USERNAME`/`_PASSWORD` (servers, control, gateway).

All devices are collected in parallel. Switches get a 10-minute timeout;
everything else gets 5 minutes.

Over SSH, each node gets a dedicated clock query (`date -u +%s.%N`) before its
script runs. The runner logs it as `Clock sample` with its own time just before
and just after the query. Each query opens a new SSH connection, so the node's
clock offset is known only within that before/after window, connection setup
included. Timestamps inside the show-tech files are not suitable for this: they
are taken after the runner's own collection has finished.

## What each script collects

### runner.sh - CI runner host

Collected from the Linux host running the QEMU VMs, not from any VM.

- **System resources**: memory (`free`, `/proc/meminfo`), CPU count/model,
  load average, cgroup memory stats (v1 and v2), PSI pressure (memory, CPU,
  I/O)
- **OOM and allocation failure events**: kernel OOM kills plus refused
  allocations (`__vm_enough_memory`, page allocation failures) from `dmesg`
- **Process state**: top memory and CPU consumers, per-QEMU-process RSS/state
- **Disk and I/O**: `df -h`, `iostat`
- **VLAB network plumbing**: `hhmgmt` management bridge and `hhlink*` link
  bridges, all their taps (address, operstate, packet and drop counters),
  bridge port states and forward masks, bridge FDB/VLAN tables, UDP sockets
  used by QEMU netdev links
- **Host networking**: `ip addr/route/neigh`, nftables ruleset, bridge
  netfilter sysctls
- **QEMU health**: QMP `query-status` for every running VM, per-process
  RSS/thread count, KVM/QEMU kernel messages from `dmesg`
- **Devices**: `/dev/kvm`, `/dev/net/tun` presence and permissions

### switch.sh - Cumulus switch

When `nv` is present and `sonic-cli` is not, `switch.sh` collects from Cumulus
instead of running the SONiC sections below. NVUE state comes from `nv`, FRR
state from `vtysh` through passwordless sudo. All `nv` and `vtysh` commands
share a 6-minute budget and the whole script ends by 8 minutes, so the switch
stays inside hhfab's 10-minute limit; commands past either deadline print
"Skipped". After the first `nv` or `vtysh` command that times out, the rest of
that kind are skipped, so a hung nvued or FRR leaves the budget to the other.

- **System and config**: `nv show system` and health, OS version, uptime,
  applied NVUE config, revision history, pending diff, the agent's
  `/etc/hedgehog/last-diff.yaml` and `last-diff-applied.yaml`, FRR running
  config
- **Interfaces and L2**: status, LLDP neighbors, counters, bridge VLANs, VXLAN
  devices, MAC table, bond state from `/proc/net/bonding`
- **BGP, EVPN, BFD and routes**: the FRR views SONiC collects, for all VRFs
- **Platform**: `nv show platform`, environment, transceivers, optic DOM
  readings
- **Kernel**: bridge FDB, neighbors, interface, qdisc, softnet and socket
  statistics, `nstat`, `ethtool -S` per port, top processes
- **Logs and agent**: FRR, nvued and switchd journals, syslog tail,
  hedgehog-agent status and `/var/log/agent.log`

Not collected on Cumulus: QoS/PFC counters, the err-disable timeline and
Broadcom SDK tables, which have no Cumulus counterpart yet.

When SSH fails, the console fallback (`switch-console.exp`) detects Cumulus the
same way and checks management in the `mgmt` VRF, where Cumulus keeps eth0:
its routes, `ssh@mgmt`, a ping to the control node through `mgmt`, plus nvued
status and the recent `nv config history`, since a bad apply is a common way to
lose management.

### switch.sh - SONiC switch

Collected via `sonic-cli` and direct `bcmcmd` (Broadcom SDK).

- **System**: version, uptime
- **Interfaces**: status, error-disabled ports, descriptions, counters, LLDP
  neighbors, transceiver summary/laser status/wattage
- **Running config**: full `show running-configuration`
- **VLANs and VXLAN**: VLAN config/brief, VXLAN interface/VNI/VRF/tunnel/remote
  VTEP/remote MAC mappings, VLAN-VNI and VRF-VNI maps
- **L2**: MAC address table, port-channel summary
- **BGP/EVPN**: IPv4 BGP summary, L2VPN EVPN summary and neighbors, EVPN routes,
  route-maps, BFD peer state and counters; EVPN VNI/MAC/ES detail, ARP cache;
  per-VRF route, ARP, and BGP IPv4 unicast summary and full table (best-path,
  communities, route source - not just the neighbor summary)
- **Kernel and zebra MAC/neighbor state**: kernel bridge FDB and neighbor
  table, and zebra's EVPN MAC (detail), Ethernet Segment (detail) and ARP
  cache views via `docker exec bgp vtysh`, to tell a MAC the ASIC holds from
  one zebra has learned and can originate as a type-2 route
- **Kernel datapath counters**: per-interface stats (`ip -s -s link`), qdisc
  stats, per-CPU softnet backlog drops, packet sockets with their buffer drops
  (`ss -0`), IP/UDP counters (`nstat`), and per-NIC driver stats and GRO/GSO/TSO
  state (`ethtool -S/-k`) for the `ethN` NICs, plus a `top` snapshot. On a
  virtual switch every frame crosses these, and drops there are missing from
  the interface counters
- **Platform**: environment sensors, fan status, firmware, PSU summary, SSD
  health, temperature
- **Broadcom ASIC** (`bcmcmd`): port status, PHY info, L2/L3 tables, ACLs
  (`fp show`), route/ECMP/host tables, VLAN table, trunk table. The route,
  ECMP and host table commands differ by ASIC/SDK generation, so each tries
  its older command first and falls back to the newer one; a command
  rejected by every candidate, or `bcmcmd` missing entirely (VLAB), records
  an explicit marker line instead of the SDK's raw usage/error text
- **Services**: system status brief/full, system logs, hedgehog-agent status
  and logs (`/var/log/agent.log`), Docker container list and last 100 log lines
  per container

### control.sh - control node (k3s)

- **System**: kernel version, OS release, k3s version
- **Date/Time**: `timedatectl` (local and UTC time, clock sync status) at
  collection start
- **Networking**: `ip addr/route/neigh/link`, per-NIC ethtool stats and offload
  settings, ping+ARP+SSH reachability check to every switch listed in the
  `Switch` CRD, disk usage, process list
- **Kubernetes**: nodes (`-o wide`), all pods (`-A -o wide`), pod start and
  Ready transition times, services and EndpointSlices (`-A -o wide`),
  EndpointSlices as YAML with endpoint readiness, events sorted by time
- **Pod detail**: `kubectl describe` + current and previous logs for every pod
  in every namespace
- **Hedgehog CRDs**: `kubectl get` and `kubectl describe` for every
  `*.githedgehog.com` resource across all namespaces
- **Services and logs**: `k3s.service` status, `sshd` status, k3s logs (last
  hour), `systemd-networkd` logs, kernel logs, kernel network messages from
  `dmesg`
- **Link events (upgrade)**: timestamped `ip monitor link address route` trace
  that hhfab records on control nodes while an upgrade runs
  (`/var/log/hh-linkmon.log`), `not recorded` otherwise

### server.sh - server VM (Flatcar Linux)

- **System**: kernel version, OS release
- **Networking**: `networkctl status`, VLAN interfaces (`ip -d link show type
  vlan`), `ip addr`, full and per-table routing (`ip route show table all`)
- **Connectivity**: ping to default gateway, ping to peer server IPs (`-D`,
  each reply line carries its epoch timestamp)
  injected via `PEER_SERVER_IPS` from DHCP allocations (skipped when no
  peer IPs are available)
- **Link detail**: `networkctl list`, `ip -d link show`, bonding configuration
  (`/proc/net/bonding`), MTU, LLDP data, DHCP leases, per-NIC ethtool offload
  settings, per-NIC driver counters (`ethtool -S`, nonzero rows only), systemd
  network unit files
- **Services and time**: `systemd-timesyncd` status, `timedatectl`,
  `sshd` status
- **Logs**: hhnet log (`/var/log/hhnet.log`), SSH journal entries,
  `systemd-networkd` journal, kernel journal and `dmesg` network/bond/VLAN
  messages
- **Misc**: ARP table, listening ports (`ss -tulnp`), DNS resolver
  (`/etc/resolv.conf`, `resolvectl`), bond/802.1q/bridge kernel modules,
  per-interface packet statistics, protocol counters (`netstat -s`, falling back
  to `/proc/net/snmp` + `/proc/net/netstat` on Flatcar) - the `Icmp` block
  distinguishes "request never arrived" from "arrived, reply lost on egress"
- **Memory**: `free -m`, `/proc/meminfo`, and OOM/allocation failure events
  from `dmesg` - kernel OOM kills plus refused allocations
  (`__vm_enough_memory`, page allocation failures), which is how an iperf3
  client reporting `Cannot allocate memory` is told apart from an OOM kill
- **iperf3 container**: `docker ps -a`, `docker stats iperf3`, and the last 2000
  lines of `docker logs iperf3 --timestamps` - iperf3 emits no timestamps itself
  and one server container is shared by every pair, so the timestamps are what
  ties a line to the test that produced it
- **iperf3 service**: `systemctl status` and restart counters of `iperf3.service`
  plus its journal. The container runs with `--rm` and is recreated on restart,
  so after a daemon crash `docker logs` is empty; the unit's exit status,
  restart count and start/stop times are still recorded here

### gateway.sh - gateway node (dataplane incl. FRR)

- **System**: kernel version, OS release, uptime, hostname, date
- **Networking**: `ip addr/route/neigh/link`, per-interface packet statistics
  (`ip -s link`), per-NIC driver counters (`ethtool -S`, nonzero rows only),
  protocol counters (`netstat -s`) - without the driver counters, RX-ring and
  queue drops on the dataplane uplink are unobservable
- **Resources**: disk usage, memory, top memory and CPU processes, hugepages
  (`/proc/meminfo`, the kernel args in `/proc/cmdline` and `/oem/grub.cfg`)
- **FRR** (via `vtysh` inside the `dataplane` container, which runs FRR):
  version, running config, BGP summary (IPv4, L2VPN EVPN), BGP routes,
  per-neighbor state, per-VRF BGP and route tables, interface status, FRR logs,
  protocol summary, zebra status, memory usage, thread CPU stats, Hedgehog
  plugin version and RPC stats
- **Dataplane** (via `dataplane-cli` inside the dataplane container): `show
  tech` output, incl. transceivers, link and LLDP neighbors
- **Dataplane metrics**: full scrape of the dataplane's metrics endpoint, whose
  address is read off the dataplane container's own process (`--metrics-address`,
  default `127.0.0.1:9442`); skipped if the dataplane container isn't running -
  `show tech` counts drops by reason but aggregated across the gateway, while
  these counters are per VPC pair and directional
  (`vpc_pair_drops_packet_count{from=...,to=...}`) with no reason attached, so
  attributing a single-packet loss to a flow and a direction needs both halves
- **Dataplane container logs** (incl. FRR): full container log, read directly
  from the on-disk log files (current plus up to the 20 most recent rotations)
  rather than `crictl logs` alone, which only returns the current file and can
  silently miss everything before the last kubelet log rotation on a long test
  run
- **Services and logs**: `k3s-agent.service` status and last-hour logs,
  `sshd` status, `systemd-networkd` last-hour logs, kernel logs (last hour),
  kernel network/bond/VLAN messages from `dmesg`

### external.sh - virtual external node (Flatcar Linux + FRR)

A Flatcar server VM standing in for a real external BGP peer. Runs FRR as a
docker container (`frr`, `quay.io/frrouting/frr`) via `frr.service`; there is
no host `vtysh`, so all FRR commands run via `docker exec frr vtysh`.

- **System**: kernel version, OS release, interfaces, routes (all tables),
  ARP/ND neighbors
- **Flow state**: collection time (UTC), `conntrack -L` with flow start times,
  `conntrack -S`, `iptables-save -c`. For a server's connection to the internet:
  `SYN_SENT` with `[UNREPLIED]` means the SYN was routed to `enp2s0` and no
  reply was seen, but not that the SYN left the VM: if the neighbor entry of the
  next hop is `INCOMPLETE` or `FAILED`, it may not have; `CLOSE` without
  `[UNREPLIED]` after a curl timeout means a reply came back and the connection
  was then reset, but not when the reply came: it was late, or it was lost
  between the VM and the server; `SYN_RECV` means the SYN-ACK came back but the
  server's ACK did not arrive; no entry means the SYN did not arrive, was
  dropped before leaving, or the entry expired (120 s without a reply, 10 s
  after an RST)
- **Counters**: `ip -s -s link`, `ethtool -S` (nonzero only), `nstat -as`, all
  cumulative since boot
- **FRR container**: `docker ps -a`, `frr.service`/`frr-reload.service`
  status, `journalctl -u frr.service`, `docker logs frr`, and the FRR debug
  log itself (`/var/run/frr/frr.log`, read via `docker exec` since the file
  is owned by the container's `frr` user)
- **BGP**: `show bgp summary`, per-VRF BGP summary and neighbor detail,
  running config
- **FRR routes**: collection time (UTC), `show ip route vrf all` and
  `show bgp vrf all ipv4 unicast`. The ages in the route table are relative to
  the collection time and show when Zebra last updated the route, not when a
  BGP prefix first arrived; for a stable BGP-learned route they bound the
  arrival time. The BGP table lists the paths without ages
- **Sockets**: `ss -tlnp`, explicit check for a `:179` listener
- **FRR config files**: `/etc/frr/frr.conf`, `/etc/frr/daemons`,
  `/etc/frr/vtysh.conf`

## CI integration

`run-vlab.yaml` sets `HHFAB_VLAB_COLLECT=true` so failures always collect
show-tech. It exposes a `collect_show_tech` input (default `false`) that
maps to `HHFAB_VLAB_COLLECT_FORCE`, enabling collection on success too.

`custom-vlab.yaml` exposes the same option as a workflow-dispatch checkbox for
manual runs.

Debug artifacts (including show-tech output) are uploaded unconditionally at
the end of every CI run, organized into three phases:

```
_debug/0-before/   # pre-upgrade run (upgrade-from scenarios only)
_debug/1-current/  # main run
_debug/2-after/    # post-upgrade run (upgrade-from scenarios only)
```
