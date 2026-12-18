# hhfab on NVIDIA DSX Air: working notes

What we've learned so far while adding NVIDIA DSX Air support to hhfab (`hhfab vlab air`), and what is still to be
done. Everything marked **verified** was checked on a running Air simulation. Everything else is unit-tested only or
still a plan.

Branch: `dev/logan/dsxAir`. The command is hidden behind the preview flag.

## Where the code is

| File | What it does |
|---|---|
| `pkg/hhfab/vlabair.go` | `AirGenerate`: turns the VLAB wiring into an Air import file (`result/air/topology.json`), plus the Air `config.yaml` (fab.yaml) and `include.yaml` (wiring with Air boot MACs). Holds every instruction (startup script) the nodes get. |
| `pkg/hhfab/vlabair_topo.tmpl.json` | Template for the import file |
| `pkg/hhfab/vlabairup.go` | `AirUp` (`--up`): small Air API client, import, start, wait, upload hhfab over SSH, run the control node install |
| `pkg/hhfab/cmdair.go`, `cmd/hhfab/main.go` | CLI: `hhfab vlab air [--name] [--switch-model] [--switch-os] [--up] [--air-api]` |
| `pkg/hhfab/vlabair_test.go`, `vlabairup_test.go` | Tests, including a fake Air API |

Commits so far:
- `f18cbbbf5`: generate the default VLAB topology for Air
- `a16c37df2`: our own management network and the control node host
- `5efa65a57`: `vlab air --up`, the node layout, hhnet and toolbox on the servers

Uncommitted on top of that: the generator switched to topology 1 (see below). It **replaced** topology 2 instead of
adding to it, and both are needed.

The Air OpenAPI spec was given to us as `api-1 (1).json`. Keep it out of git.

## Two topologies, both needed

| | Topology 2: developers | Topology 1: Marketplace simulations |
|---|---|---|
| Control node | the oob-mgmt-server **is** control-1 (Air `oob-mgmt-server` image, Ubuntu 22.04) | separate `generic/ubuntu2404` VM named control-1 (6 vCPU, 6 GB, 100 GB, the VLAB control size) |
| oob-mgmt-server | control node, plus DHCP and NAT for the server VLAN | jump box like a VLAB dev machine: DHCP and NAT for the server VLAN, `/etc/hosts` for control-1 and servers, reaches switches through control-1 |
| How it's driven | `hhfab vlab air --up` from the laptop | `hhfab vlab up` / `vlab ssh` on the oob-mgmt-server (Air mode, **not built yet**) |
| Generator status | committed in `5efa65a57` | uncommitted, replaced topology 2 |

Next step: let `hhfab vlab air` build either one, for example `--topology dev|marketplace`, with dev as the default.
Both `AirGenerate` and `AirUp` need it. In topology 2, `AirUp` connects to the oob-mgmt-server directly. In
topology 1, it uses the oob-mgmt-server as a jump host to control-1 at `172.31.0.2`.

### Developer workflow (topology 2)

```
dev@laptop:~/fabricator$ just build
dev@laptop:~/fab$ hhfab init --dev --include-cumulus
dev@laptop:~/fab$ hhfab vlab gen
dev@laptop:~/fab$ export HHFAB_AIR_TOKEN=nvapi-...
dev@laptop:~/fab$ hhfab vlab air --up
```

`--up` does the following:
1. Refuses to start if the registry is local (loopback, private or link-local) or if this hhfab isn't linux/amd64.
2. Imports the topology and waits for `INACTIVE`, then starts it.
3. Waits for the control node's instructions to be COMPLETE, then finds the SSH service.
4. Connects with the work dir key `vlab/sshkey` as `ubuntu`.
5. Uploads hhfab, `result/air/config.yaml` (as `fab.yaml`), `include.yaml` and `install.sh` to `/home/ubuntu/hhfab-air`.
6. Runs the install as the transient root unit `hh-install` and follows its journal.

The install runs `hhfab init -c fab.yaml -w include.yaml` with the registry flags, then `hhfab build --mode manual`,
then `hhfab-recipe install -v`.

The work dir's `vlab/sshkey` is created by `vlab air` and added to the control node and switch users, as `vlab up` does.

**Status: unit-tested against a fake Air API, never run end to end on Air.**

### Marketplace workflow (topology 1, target)

```
dev@laptop:~/fab$ hhfab vlab air --up          # import, start, upload hhfab and the work dir to the oob-mgmt-server, run vlab up there
ubuntu@oob-mgmt-server:~/fab$ hhfab vlab up    # NEW Air mode: build --mode manual, upload to control-1, hhfab-recipe install, no QEMU
ubuntu@oob-mgmt-server:~/fab$ hhfab vlab ssh -n control-1   # NEW: by node IP
ubuntu@oob-mgmt-server:~/fab$ hhfab vlab ssh -n leaf-01     # NEW: through control-1, as VLAB does
ubuntu@oob-mgmt-server:~/fab$ hhfab vlab ssh -n server-01   # NEW
```

Today `vlab ssh` reaches nodes through QEMU port forwards (`127.0.0.1:22000+vmID`, see `VLABAccess` in
`vlabhelpers.go`). On Air it needs node IPs instead. VLAB's manual install path is in `vlabrunner.go`.

## Network design (shared by both topologies)

Air's automatic management network ("OOB", which cables `eth0` of every node) is **off** (`"oob": false`). We build
our own on an SN2201 named `mgmt-switch`, with two VLANs that copy VLAB's two kinds of management NIC:

| VLAN | Ports | Members | Served by |
|---|---|---|---|
| 10, switch VLAN | `swp1–24` + `swp49` | leaf/spine `eth0`; control node management NIC on `swp49` | control node (DHCP for switches, as the VLAB management bridge) |
| 20, server VLAN | `swp25–48` + `swp50` (+ `swp51` in topology 1) | server `eth0`; oob-mgmt-server on `swp50`; in topology 1 control-1 `eth0` on `swp51` | oob-mgmt-server: systemd-networkd DHCP server + NAT, standing in for VLAB's per-VM usernet |

- **Server VLAN addresses:** `172.31.0.0/24`. The oob-mgmt-server is `.1`. In topology 1, control-1 is `.2`. Servers
  get static leases from `.11` (server-01 is `.11`, server-02 is `.12`, and so on).
- **Isolation (verified):** server ports, and `swp51` in topology 1, are isolated, so nodes on the server VLAN reach
  only the oob-mgmt-server, not each other.
- **External access:** the oob-mgmt-server's `eth0` is the outbound link. An Air service forwards SSH to it.
- **Management subnet:** must be Air's `192.168.200.0/24` in fab.yaml (`spec.config.control.managementSubnet`, with
  the VIP and DHCP range inside it). The generator refuses anything else.
- **MACs:** VLAB's scheme with the Cumulus OUI `44:38:39`.
  - Switch boot MACs: `44:38:39:ff:<switch#>:00`.
  - Everything else: `44:38:39:fe:<node#>:<port#>`, where `eth0` is port 0 and `swpN`/`ethN` is N.
  - Node numbers: the control node is 0, then servers and switches by name from 1, then the mgmt-switch and the
    oob-mgmt-server.
  - The wiring in `include.yaml` gets the Air switch boot MACs.
- **Layout (verified):** written into the import as `positioning {x, y}`, which Air keeps. Rows from the top:
  management network (mgmt-switch, control-1, oob-mgmt-server), spines, leaves, servers, in name order. This layout
  was a specific request; keep it.

## What each node gets (Air instructions)

All instructions use the `file` executor, with `run_again_on_rebuild: true` and `wait_for_network: false`.

### mgmt-switch
The instruction writes `/usr/local/sbin/hh-mgmt-switch-config.sh` (logging to `/var/log/hh-mgmt-switch-config.log`)
and `/etc/hh-mgmt-switch-isolation.yaml`. The script does the following:
1. Waits for NVUE, then runs `ztp -d`.
2. Sets the hostname, the fab.yaml `defaultSwitchUsers`, the VLANs, LLDP and the isolation patch.
3. Applies, and retries up to 20 times until a check passes: bridge present, users exist, every isolated port shows
   `isolated on`.
4. Runs `nv config save`.

**Verified.**

### oob-mgmt-server
- Turns off `isc-dhcp-server`.
- Writes `/etc/systemd/network/05-hh-servers.network`: DHCP server, static leases, `IPMasquerade`.
- Adds the control default user keys (fab.yaml `control.defaultUser.authorizedKeys` plus the VLAB key) to
  `/home/ubuntu/.ssh/authorized_keys`.
- In topology 1, also writes `/etc/hosts` entries for control-1 and the servers.
- In topology 2, also gets everything listed for the control node below.

### Control node host
Stand-ins for what the Flatcar control ignition (`control_butane.tmpl.yaml`) does, because the control node runs Ubuntu:
- `05-hh-mgmt.network`: management IP and VIP on the management NIC
- `dummy0`: a /31 with the metric 42000 default route k3s needs
- `/etc/hostname` and a `127.0.0.1 control-1` hosts entry
- `/opt/bin` on the PATH
- the same authorized keys as the oob-mgmt-server
- topology 1 only: DHCP with a MAC client ID on `eth0`

**Verified in topology 2. Topology 1 has not been started.**

### Servers
Two instructions per server:
1. **DHCP:** `05-hh-mgmt.network` with `ClientIdentifier=mac`; lldpd turned off. **Verified.**
2. **hhnet and the Hedgehog toolbox:**
   - links `/opt/bin/hhnet`, `/opt/bin/hhtoolbox` and `/usr/local/bin/toolbox`
   - writes `/etc/hedgehog/toolbox.env`
   - installs `docker.io`
   - pulls `ghcr.io/githedgehog/toolbox:<platform toolbox version>` (v0.16.0 today; pulls without credentials) and
     tags it `:latest`

   **Not run on Air yet.**

## Air API facts

- **Base URL:** `https://api.dsx-air.nvidia.com/api/v3`.
- **Auth:** an NGC org **service key** sent as `Authorization: Bearer nvapi-...`. It's an opaque key, not a JWT, and
  needs no org header. A "400 Org name is not provided" error means the key is wrong, not that a header is missing.
  - Minimum scopes: Simulation Create, Read, Edit, Start/Stop and Delete, plus Image Read (the "Air User" role).
    Image Write is only for uploading images.
  - hhfab reads the key from `HHFAB_AIR_TOKEN` only. Never put it in the work dir, the repo or a topology.
- **Endpoints used:**
  - `POST /simulations/import/` (states go `IMPORTING` → `INACTIVE`)
  - `GET /simulations/{id}/`
  - `PATCH /simulations/{id}/start/` with `{"checkpoint": null}`
  - `DELETE /simulations/{id}/`
  - `GET /simulations/nodes/?simulation=`
  - `PATCH /simulations/nodes/{id}/` (`pos_x`, `pos_y`)
  - `GET /simulations/nodes/instructions/?simulation=` (`NOT_READY`, `READY`, `IN_PROGRESS`, `COMPLETE`, `FAILED`,
    `CANCELLED`; ours have `created_by_client`)
  - `GET /simulations/nodes/interfaces/services/?simulation=` (`worker_fqdn`, `worker_port`)
- **Services:** forward `worker-….dsx-air.nvidia.com:<port>` to a node port on an interface with an outbound link and
  nothing else cabled.
  - Up to 252 per interface.
  - The types SSH, HTTP, HTTPS and OTHER are only labels. UDP isn't documented.
- **SSH keys:** Air installs an account's own SSH keys only on simulations that account created with the automatic
  OOB network **on**. Ours are created by the service key with it off, so hhfab installs keys itself from fab.yaml
  plus the VLAB key. For your own key to work, add it to `control.defaultUser.authorizedKeys` in fab.yaml.
- **Port breakouts are configurable** (tested by hand through the API):
  - `GET /simulations/nodes/{id}/breakout-options/`, then `POST /simulations/nodes/interfaces/bulk-breakout/` with
    `{node, interfaces: [{id, split: "4x"}]}`.
  - The simulation must be stopped (`INACTIVE`).
  - The options come from the node's model label: SN5610 differs from other models, and a node with no model has
    none.
  - A breakout replaces the port's interfaces (new names and IDs) and removes its links and services, so do it before
    cabling or redo the links.
  - Not wired into hhfab yet. It could map from wiring `spec.portBreakouts` and the real `nvidia-sn5610` profile.
- **Import quirks:**
  - With `"oob": false`, links on `eth0` are accepted even though the schema says they're not allowed.
  - A top-level `netq` block is ignored.
  - Exports only include instructions and services with `include_instructions` / `include_services=true`.
- **Instructions and the Air agent:**
  - The agent is open source: <https://github.com/NVIDIA/air_agent>. Instructions reach nodes even with no network
    path out.
  - The file executor does **not** create parent directories, so write into directories that exist and move files
    in post commands.
  - Post commands run through `/bin/sh`. A failing one marks the instruction FAILED, but the rest still run.
  - Air adds its own "Initialize hostname for <node>" instruction, which can overwrite yours. That's why the control
    node's Air node is named `control-1`.

## Switches on Air

- **What they run:** every SN model in Air runs **Cumulus VX**. The model label only sets the label and the breakout
  options; it doesn't give the real port layout. Keep the Hedgehog switch profile `cumulus-vx`.
- **Default image:** `cumulus-vx-<version>`, defaulting to the Cumulus version this hhfab release pins (5.19.0 today).
  Check what Air has with `GET /images/?search=cumulus`; Air adds and removes versions.
- **LLDP:** settings moved from `nv set service lldp` to `nv set system lldp` in 5.15 (`airLLDPCmd`).
- **Gotchas that cost us several rounds:**
  - NVUE owns the hostname. Any `nv config apply` without `nv set system hostname` resets it to `cumulus`.
  - ZTP runs at boot. The first apply then fails with "Another instance of this program is already running", NVUE
    rolls back, and `nv config apply -y` **still exits 0** and prints "applied_and_saved". Turn ZTP off, retry, and
    check the result yourself. Per-apply logs are in `/var/log/nv-config-apply/`.
  - There is no NVUE private VLAN or port isolation in 5.19. We use the Linux bridge `isolated` flag through an NVUE
    traditional snippet (`system.config.snippet.ifupdown2_eni.br_default`, applied with `nv config patch`, one snippet
    per file). Ports must be bridge members first; otherwise you get "Operation not supported".

## Ubuntu on Air

- **Images:** `generic/ubuntu2404` (24.04, user `ubuntu`; the newest Ubuntu on Air). `oob-mgmt-server` is Ubuntu
  22.04.5 with systemd 249 and runs `isc-dhcp-server`, which must be turned off.
- **systemd 249 DHCP server quirks:**
  - It matches static leases only by MAC client ID, but 24.04 sends a DUID, so clients need `ClientIdentifier=mac`.
  - It offers a static lease outside its pool but never confirms it, so the pool must cover the static leases.
- **lldpd:** the Ubuntu images run lldpd, which announces the pre-rename hostname. We turn it off and use networkd's
  LLDP.
- **The recipe on Ubuntu** (`isUbuntu()` paths) only skips some Flatcar steps. Not handled yet:
  - time sync
  - sshd reload
  - nftables firewall
  - kubeconfig for `ubuntu`
  - apache2
  - disk growpart

## Registry

- `vlab air` forces the upstream registry `ghcr.io/githedgehog`, so released images are used. That's fine for now.
- Dev builds can be pushed to a registry Air can reach. `just push` defaults to the local zot `127.0.0.1:30000`,
  which Air can't reach. Pulling from such a registry needs credentials in two places:
  - the `hhfab build` on the control node (docker config for root)
  - the servers, if the toolbox comes from there (`/etc/hedgehog/docker`)
- Credentials are **not handled yet**. Anyone with API access to the org can read Air instructions, so use a
  pull-only token if one goes there.

## Open work, roughly in order

1. Generator and `--up` building either topology (flag), keeping topology 2 for developers.
2. Run topology 2 `--up` end to end on Air for the first time.
3. Topology 1: `hhfab vlab up` Air mode, `vlab ssh`/`scp`/`serial` by node IP, and `--up` handing off to the
   oob-mgmt-server.
4. Registry credentials for dev builds.
5. `iperf3` and hostbgp on servers (VLAB servers get both; `test-connectivity` uses iperf3).
6. VPC setup and connectivity tests on Ubuntu servers; the Ubuntu recipe gaps above.
7. DNS by name on the server VLAN, beyond `/etc/hosts`.
8. Breakouts from the wiring through the Air API.

## Working rules we've kept

- Starting a simulation uses paid compute hours, so ask before starting one. Importing without starting is free.
- Don't delete simulations someone else made. The org has a "Hedgehog Fabric - Demo Marketplace" simulation; leave it
  alone.
- Never commit the Air key, the OpenAPI spec file, or anyone's email (strip SSH key comments before they go into a
  topology).
- Run `go test ./pkg/hhfab/... -count=1` and the repo's golangci-lint before committing. The `sigs.k8s.io/yaml`
  import must be aliased `kyaml`.
