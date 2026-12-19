// Copyright 2025 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	_ "embed"

	"go.githedgehog.com/fabric/api/meta"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	fmeta "go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
)

//go:embed vlabair_topo.tmpl.json
var vlabAirTopoTmpl string

//go:embed vlabair_setup_servers.tmpl.sh
var vlabAirSetupServersTmpl string

const (
	// AirManagementSubnet is the subnet the control node serves on the management network
	AirManagementSubnet = "192.168.200.0/24"

	AirDefaultName        = "hedgehog-vlab"
	AirDefaultSwitchModel = "SN5610"
)

// The simulation is VLAB on Air: the oob-mgmt-server stands in for the developer machine running VLAB, the control
// node is a VM of its own. Instead of the Air automatic OOB network, which cables eth0 of every node, the topology has
// a management network of its own on an SN2201 with two VLANs, like the two kinds of VLAB management NICs:
//   - switch VLAN: the switch management ports (eth0) on the first half of the 1G ports with the control node
//     management NIC (eth1), which serves DHCP on it, as the VLAB management bridge does
//   - server VLAN: the server eth0 on the second half and the control node external NIC (eth0), standing in for the
//     VLAB usernet NICs the hypervisor serves DHCP and NAT on: systemd-networkd on the oob-mgmt-server (eth1) does both
//
// The oob-mgmt-server reaches outside the simulation through eth0 and isn't on the switch VLAN, it reaches the
// switches through the control node as VLAB does.
const (
	AirOOBServerName          = "oob-mgmt-server"
	AirOOBServerOS            = "oob-mgmt-server"
	AirOOBServerExtIface      = "eth0"
	AirOOBServerServersIface  = "eth1"
	AirControlOS              = "generic/ubuntu2404"
	AirControlExtIface        = "eth0" // on the server VLAN, out through the oob-mgmt-server NAT
	AirControlMgmtIface       = "eth1" // on the switch VLAN
	AirMgmtSwitchName         = "mgmt-switch"
	AirMgmtSwitchModel        = "SN2201"
	AirMgmtSwitchPortsPerVLAN = 24 // half of the SN2201 1G ports, swp1-48
	AirMgmtSwitchFirstPort    = 1  // first switch port, the switch VLAN has swp1-24
	AirMgmtServerFirstPort    = AirMgmtSwitchFirstPort + AirMgmtSwitchPortsPerVLAN
	AirMgmtSwitchUplink       = "swp49" // to the control node management NIC, switch VLAN
	AirMgmtServerUplink       = "swp50" // to the oob-mgmt-server, server VLAN
	AirMgmtControlExtPort     = "swp51" // to the control node external NIC, server VLAN
	AirMgmtSwitchVLAN         = 10
	AirMgmtServerVLAN         = 20

	// AirServerSubnet is the server VLAN subnet, the range VLAB server usernet NICs come from, clear of the 172.28-30
	// fabric defaults; the oob-mgmt-server is the first address, the control node the second and the servers get
	// static leases from the 11th
	AirServerSubnet     = "172.31.0.0/24"
	AirControlLease     = 2
	AirServerFirstLease = 11
	// the pool has to hold the static leases: the systemd 249 DHCP server on the oob-mgmt-server offers a static
	// lease outside of it but never acks it; dynamic leases skip the static addresses
	AirServerPoolOffset   = AirControlLease
	AirServerPoolSize     = 240
	AirServerNetworkdFile = "/etc/systemd/network/05-hh-servers.network" // before netplan's 10-netplan-*
)

// airSwitchUserCmds returns the NVUE commands that create the fabric switch users, so the management switch takes the
// same logins as the fabric switches instead of cumulus with its forced first-login password change
func airSwitchUserCmds(users map[string]fabapi.SwitchUser) ([]string, error) {
	roles := map[string]string{"admin": "system-admin", "operator": "nvue-monitor"}
	cmds := []string{}
	for _, name := range slices.Sorted(maps.Keys(users)) {
		user := users[name]
		role, ok := roles[user.Role]
		if !ok {
			return nil, fmt.Errorf("unsupported switch user %q role %q", name, user.Role) //nolint:err113
		}
		if user.PasswordHash == "" || strings.Contains(user.PasswordHash, "'") {
			return nil, fmt.Errorf("switch user %q needs a password hash without single quotes", name) //nolint:err113
		}
		prefix := "nv set system aaa user " + name
		cmds = append(cmds, prefix+" role "+role, prefix+" hashed-password '"+user.PasswordHash+"'")
		for idx, key := range user.AuthorizedKeys {
			fields := strings.Fields(key)
			if len(fields) < 2 {
				return nil, fmt.Errorf("switch user %q authorized key %d is not \"<type> <key> [comment]\"", name, idx) //nolint:err113
			}
			keyName := fmt.Sprintf("%s ssh authorized-key key%d", prefix, idx)
			cmds = append(cmds, keyName+" type "+fields[0], keyName+" key "+fields[1])
		}
	}

	return cmds, nil
}

const (
	AirMgmtSwitchScript    = "/usr/local/sbin/hh-mgmt-switch-config.sh"
	AirMgmtSwitchScriptLog = "/var/log/hh-mgmt-switch-config.log"
	// NVUE patch with the snippet that isolates the server ports; the file executor doesn't create directories
	AirMgmtSwitchIsolationPatch = "/etc/hh-mgmt-switch-isolation.yaml"
	airMgmtSwitchAttempts       = 20
	airMgmtSwitchRetryWait      = 15 // seconds
)

// airMgmtSwitchScript returns the script that configures the management switch. Right after boot an NVUE apply can
// fail, because something else (such as ZTP) is running ifupdown, and still exit 0 after rolling back, so the script
// checks the applied config and retries
func airMgmtSwitchScript(setCmds, checks []string) string {
	b := &strings.Builder{}
	b.WriteString("#!/bin/bash\n# generated by hhfab vlab air\n\n")
	b.WriteString("until nv show system >/dev/null 2>&1; do sleep 5; done\n\n")
	b.WriteString("# nothing provisions the management switch, ZTP only keeps looking for a server\nztp -d || true\n\n")
	b.WriteString("configure() {\n")
	for _, cmd := range setCmds {
		b.WriteString("\t" + cmd + " || return 1\n")
	}
	b.WriteString("\tnv config apply -y\n}\n\n")
	b.WriteString("applied() {\n\t" + strings.Join(checks, " &&\n\t\t") + "\n}\n\n")
	fmt.Fprintf(b, "for attempt in $(seq 1 %d); do\n", airMgmtSwitchAttempts)
	b.WriteString("\techo \"attempt $attempt: $(date -Is)\"\n")
	b.WriteString("\tif configure && applied; then\n\t\tnv config save\n\t\techo configured\n\t\texit 0\n\tfi\n")
	fmt.Fprintf(b, "\tsleep %d\ndone\n\n", airMgmtSwitchRetryWait)
	b.WriteString("echo \"not configured, see nv config history and /var/log/nv-config-apply\" >&2\nexit 1\n")

	return b.String()
}

// airServerPortIsolation returns the NVUE patch that isolates the server ports of the management switch from each
// other, so servers only reach the oob-mgmt-server uplink, as each VLAB server has a usernet NIC of its own. Cumulus has
// no NVUE setting for it, so a traditional /etc/network/interfaces snippet sets the Linux bridge port flag (an isolated
// port only forwards to ports that aren't). It's on the bridge as the ports aren't bridge ports yet in their own
// post-up, and NVUE takes only one snippet per file, so it has every port.
func airServerPortIsolation(ports []string) string {
	b := &strings.Builder{}
	b.WriteString("- set:\n    system:\n      config:\n        snippet:\n          ifupdown2_eni:\n            br_default: |\n")
	for _, port := range ports {
		fmt.Fprintf(b, "              post-up bridge link set dev %s isolated on\n", port)
	}

	return b.String()
}

const (
	AirServerNetworkdFileServer = "/etc/systemd/network/05-hh-mgmt.network" // before netplan's 10-netplan-*
	airServerMgmtInstructName   = "DHCP on the server VLAN with a MAC client ID"

	// the helpers vlab up installs on VLAB servers, staged where the file executor can write (it doesn't create
	// directories) and installed to the VLAB paths, which tests and the VLAB tooling use, by the post commands
	airServerToolsInstructName = "install hhnet and the Hedgehog toolbox"
	AirServerHHNetFile         = "/usr/local/bin/hhnet"
	AirServerHHToolboxFile     = "/usr/local/bin/hhtoolbox"
	AirServerToolboxEnvFile    = "/etc/default/hh-toolbox.env"
	airServerNetworkWait       = 600 // seconds for the server to reach the registry
	airServerPullAttempts      = 10
)

// airServerToolsInstruction returns the instruction that installs hhnet and the Hedgehog toolbox on a server as vlab up
// does on VLAB ones, with Docker for the toolbox. Air servers can't reach the control node registry, which isn't
// there yet when they boot, so they pull the toolbox image from upstream through the server VLAN NAT.
func airServerToolsInstruction(server, image string) AirTopoInstruction {
	return AirTopoInstruction{
		Node:              server,
		Name:              airServerToolsInstructName,
		Executor:          "file",
		RunAgainOnRebuild: true,
		WaitForNetwork:    false,
		Data: AirTopoInstructionData{
			Files: []AirTopoFileData{
				{Path: AirServerHHNetFile, Content: string(hhnet)},
				{Path: AirServerHHToolboxFile, Content: string(flatcar.HHToolbox)},
				{Path: AirServerToolboxEnvFile, Content: flatcar.ToolboxEnv(image)},
			},
			PostCommands: []string{
				"chmod 0755 " + AirServerHHNetFile + " " + AirServerHHToolboxFile,
				"install -d /opt/bin " + path.Dir(flatcar.ToolboxEnvPath),
				"ln -sf " + AirServerHHNetFile + " /opt/bin/hhnet",
				"ln -sf " + AirServerHHToolboxFile + " " + flatcar.HHToolboxPath,
				// Ubuntu has no toolbox of its own to hand over to the Hedgehog one, as Flatcar does
				"ln -sf " + AirServerHHToolboxFile + " /usr/local/bin/toolbox",
				"install -m 0644 " + AirServerToolboxEnvFile + " " + flatcar.ToolboxEnvPath,
				fmt.Sprintf("timeout %d sh -c 'until getent hosts %s >/dev/null; do sleep 5; done'",
					airServerNetworkWait, strings.SplitN(image, "/", 2)[0]),
				"command -v docker >/dev/null || (apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y docker.io)",
				fmt.Sprintf("for i in $(seq 1 %d); do docker pull -q %s && break; sleep 15; done; docker image inspect %[2]s >/dev/null",
					airServerPullAttempts, image),
				// what the VLAB toolbox archive is tagged as
				fmt.Sprintf("docker tag %s %s:%s", image, flatcar.ToolboxImage, flatcar.ToolboxTag),
			},
		},
	}
}

// airServerMgmtNetwork returns the systemd-networkd config for the server management interface: networkd sends a DUID
// client ID by default, and the DHCP server on the oob-mgmt-server (systemd 249) only matches its static leases on a
// MAC one
func airServerMgmtNetwork(mac string) string {
	return fmt.Sprintf("[Match]\nMACAddress=%s\n\n[Network]\nDHCP=ipv4\nLLDP=yes\nEmitLLDP=yes\n\n[DHCPv4]\nClientIdentifier=mac\n", mac)
}

const (
	// the control node host files Flatcar gets from the control ignition (control_butane.tmpl.yaml), for the Ubuntu
	// control node; the networks sort before netplan's 10-netplan-* so they win if netplan has the NICs too
	AirControlMgmtNetworkdFile = "/etc/systemd/network/05-hh-mgmt.network"
	AirControlExtNetworkdFile  = "/etc/systemd/network/05-hh-external.network"
	AirControlDummyNetdevFile  = "/etc/systemd/network/10-dummy.netdev"
	AirControlDummyNetworkFile = "/etc/systemd/network/11-dummy.network"
	AirControlOptBinProfile    = "/etc/profile.d/hh-opt-bin.sh"
	// the keys of the control default user (core on Flatcar) for the image's own user on the control node and the
	// oob-mgmt-server: Air only installs the keys of an Air account on simulations that account created with the Air
	// OOB network, and neither holds here
	AirControlKeysFile       = "/etc/ssh/hh-control-authorized-keys"
	AirOOBServerUser         = "ubuntu" // the user of the Air Ubuntu images, the control node one too
	AirOOBServerUserKeysDir  = "/home/" + AirOOBServerUser + "/.ssh"
	airOOBServerInstructName = "serve DHCP and NAT on the server VLAN"
	airControlInstructName   = "prepare the control node host"
)

// airControlHostFiles returns what the control ignition sets up on Flatcar and the control install expects: the
// management addresses (it checks them first), dummy0 with the fallback default route k3s needs and the hostname,
// plus /opt/bin on the PATH, which Flatcar has and Ubuntu doesn't
func airControlHostFiles(control fabapi.ControlNode, vip fmeta.Prefix) ([]AirTopoFileData, error) {
	dummyIP, err := control.Spec.Dummy.IP.Parse()
	if err != nil {
		return nil, fmt.Errorf("parsing control dummy IP: %w", err)
	}
	if dummyIP.Bits() != 31 {
		return nil, fmt.Errorf("control dummy IP must be a /31: %s", dummyIP) //nolint:err113
	}
	if control.Spec.Management.IP == "" || vip == "" {
		return nil, fmt.Errorf("control management IP and VIP are required") //nolint:err113
	}

	return []AirTopoFileData{
		{
			Path: AirControlMgmtNetworkdFile,
			//nolint:dupword // the management IP and the VIP, as in control_butane.tmpl.yaml
			Content: fmt.Sprintf("[Match]\nName=%s\nType=ether\n\n[Network]\nAddress=%s\nAddress=%s\nDHCP=no\n"+
				"IPv6AcceptRA=no\nIPv6SendRA=no\nLLDP=yes\nEmitLLDP=yes\nConfigureWithoutCarrier=yes\n",
				AirControlMgmtIface, control.Spec.Management.IP, vip),
		},
		{
			Path:    AirControlDummyNetdevFile,
			Content: "[NetDev]\nName=dummy0\nKind=dummy\n",
		},
		{
			Path: AirControlDummyNetworkFile,
			Content: fmt.Sprintf("[Match]\nName=dummy0\n\n[Network]\nAddress=%s\n\n[Route]\nGateway=%s\nDestination=0.0.0.0/0\nMetric=42000\n",
				dummyIP.Masked(), dummyIP.Masked().Addr().Next()),
		},
		{
			Path:    "/etc/hostname",
			Content: control.Name + "\n",
		},
		{
			Path:    AirControlOptBinProfile,
			Content: "case \":$PATH:\" in\n*:/opt/bin:*) ;;\n*) export PATH=\"$PATH:/opt/bin\" ;;\nesac\n",
		},
	}, nil
}

// airControlUserKeys returns the file and the commands that add the control default user keys to the
// authorized_keys of the oob-mgmt-server user, keeping the keys already there; nothing without keys
func airControlUserKeys(keys []string) ([]AirTopoFileData, []string, error) {
	content := &strings.Builder{}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" || strings.ContainsAny(key, "\r\n") {
			return nil, nil, fmt.Errorf("invalid control default user authorized key %q", key) //nolint:err113
		}
		content.WriteString(key + "\n")
	}
	if content.Len() == 0 {
		return nil, nil, nil
	}

	authKeys := AirOOBServerUserKeysDir + "/authorized_keys"

	return []AirTopoFileData{{Path: AirControlKeysFile, Content: content.String()}}, []string{
		fmt.Sprintf("install -d -m 700 -o %[1]s -g %[1]s %[2]s", AirOOBServerUser, AirOOBServerUserKeysDir),
		fmt.Sprintf("touch %[1]s && chown %[2]s:%[2]s %[1]s && chmod 600 %[1]s", authKeys, AirOOBServerUser),
		fmt.Sprintf(`while read -r k; do grep -qxF "$k" %[1]s || echo "$k" >> %[1]s; done < %[2]s`, authKeys, AirControlKeysFile),
	}, nil
}

type airServerLease struct {
	Name string
	MAC  string
	IP   netip.Addr
}

// airServerVLANAddr returns the server VLAN address with the given host number
func airServerVLANAddr(host int) netip.Addr {
	ip := netip.MustParsePrefix(AirServerSubnet).Addr()
	for range host {
		ip = ip.Next()
	}

	return ip
}

// airHostsCmds returns the commands that make the oob-mgmt-server resolve the server VLAN nodes by name, as it's the
// developer machine of the simulation
func airHostsCmds(leases []airServerLease) []string {
	cmds := make([]string, 0, len(leases))
	for _, lease := range leases {
		cmds = append(cmds, fmt.Sprintf("grep -q ' %[2]s$' /etc/hosts || echo '%[1]s %[2]s' >> /etc/hosts", lease.IP, lease.Name))
	}

	return cmds
}

// airServersNetwork returns the systemd-networkd config that makes iface the server VLAN gateway: a DHCP server with a
// static lease for every server and NAT out of the other interfaces
func airServersNetwork(iface string, gw netip.Prefix, leases []airServerLease) string {
	b := &strings.Builder{}
	fmt.Fprintf(b, "[Match]\nName=%s\n\n", iface)
	fmt.Fprintf(b, "[Network]\nAddress=%s\nDHCPServer=yes\nIPMasquerade=ipv4\nConfigureWithoutCarrier=yes\nLLDP=yes\nEmitLLDP=yes\n\n", gw)
	fmt.Fprintf(b, "[DHCPServer]\nPoolOffset=%d\nPoolSize=%d\nEmitRouter=yes\nEmitDNS=yes\n", AirServerPoolOffset, AirServerPoolSize)
	for _, lease := range leases {
		fmt.Fprintf(b, "\n# %s\n[DHCPServerStaticLease]\nMACAddress=%s\nAddress=%s\n", lease.Name, lease.MAC, lease.IP)
	}

	return b.String()
}

// airPortRange returns an NVUE interface range of count swp ports from first, e.g. swp1-5
func airPortRange(first, count int) string {
	if count == 1 {
		return fmt.Sprintf("swp%d", first)
	}

	return fmt.Sprintf("swp%d-%d", first, first+count-1)
}

// airLLDPCmd returns the NVUE command prefix for the global LLDP settings of an Air Cumulus image, e.g.
// cumulus-vx-5.19.0: it moved from service to system in Cumulus 5.15, newer is assumed for unknown versions
func airLLDPCmd(image string) string {
	ver := strings.Split(strings.TrimPrefix(image, "cumulus-vx-"), ".")
	if len(ver) >= 2 {
		major, errMajor := strconv.Atoi(ver[0])
		minor, errMinor := strconv.Atoi(ver[1])
		if errMajor == nil && errMinor == nil && (major < 5 || major == 5 && minor < 15) {
			return "nv set service lldp"
		}
	}

	return "nv set system lldp"
}

// Air MACs follow the VLAB ones (VLABSwitchMACTmpl and VLABMACTmpl) with the Cumulus Networks OUI: switch boot (eth0)
// MACs by switch ID and all other interfaces by node ID and port number (eth0 is 0, swpN and ethN are N). Node IDs are
// in the VLAB VM order, servers and then switches by name, from 1, with the management switch and the oob-mgmt-server
// after them and 0 for the control node.
const (
	AirOUI           = "44:38:39"
	AirSwitchMACTmpl = AirOUI + ":ff:%02x:00"
	AirMACTmpl       = AirOUI + ":fe:%02x:%02x"
)

// airPortID returns the number of an Air interface name for its MAC, e.g. 5 for swp5 or eth5
func airPortID(iface string) (uint64, error) {
	for _, prefix := range []string{"swp", "eth"} {
		if raw, ok := strings.CutPrefix(iface, prefix); ok {
			id, err := strconv.ParseUint(raw, 10, 8)
			if err != nil {
				return 0, fmt.Errorf("unsupported Air interface %q: %w", iface, err)
			}

			return id, nil
		}
	}

	return 0, fmt.Errorf("unsupported Air interface %q", iface) //nolint:err113
}

type AirOpts struct {
	Name        string // simulation name, required by the import API
	SwitchModel string // hardware model to label the switches with, e.g. SN5610, empty for none
	SwitchOS    string // Air image the switches boot from, Cumulus VX of the NVIDIA hardware Cumulus version by default
	Up          bool   // import and start the simulation, then install the control node on it
	API         string // Air API URL, AirDefaultAPI by default
	Token       string // Air API key, from AirTokenEnv
}

type AirTopoIn struct {
	Name         string
	Nodes        []AirTopoNode
	Links        []AirTopoLink
	Instructions []AirTopoInstruction
	Services     []AirTopoService
}

type AirTopoNode struct {
	Name    string
	NIC     string
	CPU     uint
	Memory  uint
	Storage uint
	OS      string
	OOB     bool   // part of the management network, Air boots these nodes first
	Model   string // labels.model, empty for none
	Role    string // labels.role, empty for none
	X, Y    int    // position in the Air UI
}

// Air UI layout, one row per kind of node from the top: the management network (management switch, control node and
// oob-mgmt-server), spines, leaves and servers, each row left to right in name order
const (
	airLayoutX          = 832
	airLayoutServersX   = 576 // the server row starts further left, it's usually the longest
	airLayoutMgmtStep   = 384
	airLayoutSpineStep  = 256
	airLayoutLeafStep   = 128
	airLayoutServerStep = 128
	airLayoutMgmtY      = -64
	airLayoutSpineY     = 192
	airLayoutLeafY      = 448
	airLayoutServerY    = 768
)

// airLayout positions the nodes by their place in the topology, nodes are in name order within each kind
func airLayout(nodes []AirTopoNode, mgmtNames []string) {
	counts := map[string]int{}
	next := func(row string) int {
		idx := counts[row]
		counts[row]++

		return idx
	}
	for idx := range nodes {
		node := &nodes[idx]
		switch {
		case slices.Contains(mgmtNames, node.Name):
			node.X, node.Y = airLayoutX+airLayoutMgmtStep*slices.Index(mgmtNames, node.Name), airLayoutMgmtY
		case node.Role == "spine":
			node.X, node.Y = airLayoutX+airLayoutSpineStep*next("spine"), airLayoutSpineY
		case node.Role != "":
			node.X, node.Y = airLayoutX+airLayoutLeafStep*next("leaf"), airLayoutLeafY
		default:
			node.X, node.Y = airLayoutServersX+airLayoutServerStep*next("server"), airLayoutServerY
		}
	}
}

type AirTopoLink struct {
	Endpoints []AirTopoLinkEndpoint
	Outbound  bool // the (single) endpoint is linked to the network outside the simulation
}

type AirTopoInstruction struct {
	Node              string                 `json:"node"`
	Name              string                 `json:"name,omitempty"`
	Executor          string                 `json:"executor"`
	RunAgainOnRebuild bool                   `json:"run_again_on_rebuild"`
	WaitForNetwork    bool                   `json:"wait_for_network"`
	Data              AirTopoInstructionData `json:"data"`
}

type AirTopoInstructionData struct {
	Commands     []string          `json:"commands,omitempty"`      // shell
	Files        []AirTopoFileData `json:"files,omitempty"`         // file
	PostCommands []string          `json:"post_commands,omitempty"` // file
}

type AirTopoFileData struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type AirTopoService struct {
	Node        string `json:"node"`
	Interface   string `json:"interface"`
	Name        string `json:"name,omitempty"`
	NodePort    uint16 `json:"node_port"`
	ServiceType string `json:"service_type"`
}

type AirTopoLinkEndpoint struct {
	Interface string
	Node      string
	MAC       string
}

type AirServersIn struct {
	Servers map[string]AirServersInServer
}

type AirServersInServer struct {
	Ifaces map[string]AirServersInServerIface
	Routes map[string]AirServersInServerRoute
}

type AirServersInServerIface struct {
	IP string
}

type AirServersInServerRoute struct {
	NextHops []string
}

func (c *Config) AirGenerate(ctx context.Context, opts AirOpts) error {
	if opts.Name == "" {
		opts.Name = AirDefaultName
	}
	if opts.SwitchOS == "" {
		// Air switches stand in for NVIDIA hardware, so run the Cumulus version used on it rather than the
		// (older) local VLAB Cumulus VX one, Air has Cumulus VX images for the hardware versions
		ver := strings.TrimPrefix(string(c.Fab.Status.Versions.Fabric.NOS[meta.NOSTypeCumulusMlx]), "v")
		if ver == "" {
			return fmt.Errorf("no Cumulus version found, set the switch OS explicitly") //nolint:err113
		}
		// Air names its images cumulus-vx-<version>, e.g. cumulus-vx-5.19.0
		opts.SwitchOS = "cumulus-vx-" + ver
	}

	// like vlab up, the work dir SSH key gets into the control node and switches, so hhfab can reach the control node
	pub, _, err := getOrCreateSSHKey(filepath.Join(c.WorkDir, VLABDir, VLABSSHKeyFile))
	if err != nil {
		return fmt.Errorf("getting or creating VLAB SSH key: %w", err)
	}
	c.addAuthorizedKey(pub)

	if len(c.Controls) != 1 {
		return fmt.Errorf("exactly one control node is required") //nolint:err113
	}
	if len(c.Nodes) > 0 {
		return fmt.Errorf("nodes are not supported yet") //nolint:err113
	}
	if c.Fab.Spec.Config.Control.ManagementSubnet != AirManagementSubnet {
		return fmt.Errorf("unsupported management subnet %s: Air OOB network is %s, set spec.config.control.managementSubnet "+ //nolint:err113
			"to it with controlVIP and spec.config.fabric.managementDHCPStart/End inside it in fab.yaml",
			c.Fab.Spec.Config.Control.ManagementSubnet, AirManagementSubnet)
	}

	resultDir := filepath.Join(c.WorkDir, ResultDir, "air")
	if err := os.MkdirAll(resultDir, 0o755); err != nil {
		return fmt.Errorf("creating result dir: %w", err)
	}

	// TODO cache template
	cfgTmpl, err := template.New("air_topo").Funcs(template.FuncMap{
		"json": func(in any) (string, error) {
			out, err := json.Marshal(in)

			return string(out), err
		},
	}).Parse(vlabAirTopoTmpl)
	if err != nil {
		return fmt.Errorf("parsing topology template: %w", err)
	}

	topoIn := AirTopoIn{
		Name:         opts.Name,
		Nodes:        []AirTopoNode{},
		Links:        []AirTopoLink{},
		Instructions: []AirTopoInstruction{},
		Services:     []AirTopoService{},
	}

	serversIn := AirServersIn{
		Servers: map[string]AirServersInServer{},
	}

	staticIPs := map[string]string{}

	sws := &wiringapi.SwitchList{}
	if err := c.Client.List(ctx, sws); err != nil {
		return fmt.Errorf("listing switches: %w", err)
	}
	slices.SortFunc(sws.Items, func(a, b wiringapi.Switch) int {
		return strings.Compare(a.Name, b.Name)
	})

	servers := &wiringapi.ServerList{}
	if err := c.Client.List(ctx, servers); err != nil {
		return fmt.Errorf("listing servers: %w", err)
	}
	slices.SortFunc(servers.Items, func(a, b wiringapi.Server) int {
		return strings.Compare(a.Name, b.Name)
	})

	// the Air node is named after the control node, so Air's own hostname init sets the name the control install
	// expects instead of racing the instruction that sets it
	control := c.Controls[0]
	controlName := control.Name

	nodeIDs := map[string]int{}
	for _, server := range servers.Items {
		nodeIDs[server.Name] = 1 + len(nodeIDs)
	}
	for _, sw := range sws.Items {
		nodeIDs[sw.Name] = 1 + len(nodeIDs)
	}
	for _, name := range []string{AirMgmtSwitchName, AirOOBServerName, controlName} {
		if _, ok := nodeIDs[name]; ok {
			return fmt.Errorf("node name %s is reserved for the management network", name) //nolint:err113
		}
	}
	if controlName == AirMgmtSwitchName || controlName == AirOOBServerName {
		return fmt.Errorf("control node name %s is reserved for the management network", controlName) //nolint:err113
	}
	// the control node is node 0 as in VLAB, the management network nodes come after the switches
	nodeIDs[AirMgmtSwitchName] = 1 + len(nodeIDs)
	nodeIDs[AirOOBServerName] = 1 + len(nodeIDs)
	nodeIDs[controlName] = 0
	if len(nodeIDs) > 256 || len(sws.Items) > 256 {
		return fmt.Errorf("too many nodes for Air MACs: %d", len(nodeIDs)) //nolint:err113
	}
	if len(sws.Items) > AirMgmtSwitchPortsPerVLAN || len(servers.Items) > AirMgmtSwitchPortsPerVLAN {
		return fmt.Errorf("too many switches (%d) or servers (%d) for the %s management switch: at most %d each", //nolint:err113
			len(sws.Items), len(servers.Items), AirMgmtSwitchModel, AirMgmtSwitchPortsPerVLAN)
	}

	ifaceMAC := func(node, iface string) (string, error) {
		nodeID, ok := nodeIDs[node]
		if !ok {
			return "", fmt.Errorf("unknown node %q", node) //nolint:err113
		}
		portID, err := airPortID(iface)
		if err != nil {
			return "", fmt.Errorf("node %q: %w", node, err)
		}

		return fmt.Sprintf(AirMACTmpl, nodeID, portID), nil
	}

	// mgmtLink links a node interface to a management switch port
	mgmtLink := func(node, iface, mac, mgmtPort string) error {
		mgmtMAC, err := ifaceMAC(AirMgmtSwitchName, mgmtPort)
		if err != nil {
			return err
		}
		topoIn.Links = append(topoIn.Links, AirTopoLink{
			Endpoints: []AirTopoLinkEndpoint{
				{Interface: iface, Node: node, MAC: mac},
				{Interface: mgmtPort, Node: AirMgmtSwitchName, MAC: mgmtMAC},
			},
		})

		return nil
	}

	for idx := range sws.Items {
		sw := &sws.Items[idx]
		if sw.Spec.Profile != meta.SwitchProfileCmlsVX {
			return fmt.Errorf("unsupported switch profile: %s", sw.Spec.Profile) //nolint:err113
		}

		role := "leaf"
		if sw.Spec.Role.IsSpine() {
			role = "spine"
		}

		// the control node identifies switches by the boot MAC, so the generated wiring has the Air one
		sw.Spec.Boot.MAC = fmt.Sprintf(AirSwitchMACTmpl, idx)
		if err := c.Client.Update(ctx, sw); err != nil {
			return fmt.Errorf("updating switch %s boot MAC: %w", sw.Name, err)
		}

		ip, _, _ := strings.Cut(sw.Spec.IP, "/")
		staticIPs[sw.Spec.Boot.MAC] = ip
		topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
			Name:    sw.Name,
			NIC:     "virtio",
			CPU:     2,
			Memory:  4096,
			Storage: 20, // Air minimum for Cumulus VX 5.19
			OS:      opts.SwitchOS,
			Model:   opts.SwitchModel,
			Role:    role,
		})

		if err := mgmtLink(sw.Name, "eth0", sw.Spec.Boot.MAC, fmt.Sprintf("swp%d", AirMgmtSwitchFirstPort+idx)); err != nil {
			return err
		}
	}

	serverSubnet := netip.MustParsePrefix(AirServerSubnet)
	serverGW := netip.PrefixFrom(serverSubnet.Addr().Next(), serverSubnet.Bits())
	controlExtMAC, err := ifaceMAC(controlName, AirControlExtIface)
	if err != nil {
		return err
	}
	controlLease := airServerLease{Name: controlName, MAC: controlExtMAC, IP: airServerVLANAddr(AirControlLease)}
	serverLeases := []airServerLease{}
	for idx, server := range servers.Items {
		mac, err := ifaceMAC(server.Name, "eth0")
		if err != nil {
			return err
		}
		ip := airServerVLANAddr(AirServerFirstLease + idx)
		serverLeases = append(serverLeases, airServerLease{Name: server.Name, MAC: mac, IP: ip})
		if err := mgmtLink(server.Name, "eth0", mac, fmt.Sprintf("swp%d", AirMgmtServerFirstPort+idx)); err != nil {
			return err
		}
	}

	// the management switch only bridges each VLAN of ports, Air runs instructions through its agent, which doesn't
	// need the network
	switchPorts := AirMgmtSwitchUplink
	if len(sws.Items) > 0 {
		switchPorts = airPortRange(AirMgmtSwitchFirstPort, len(sws.Items)) + "," + switchPorts
	}
	serverPorts := AirMgmtServerUplink + "," + AirMgmtControlExtPort
	if len(servers.Items) > 0 {
		serverPorts = airPortRange(AirMgmtServerFirstPort, len(servers.Items)) + "," + serverPorts
	}
	topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
		Name:    AirMgmtSwitchName,
		NIC:     "virtio",
		CPU:     2,
		Memory:  4096,
		Storage: 20,
		OS:      opts.SwitchOS,
		OOB:     true,
		Model:   AirMgmtSwitchModel,
		Role:    "mgmt",
	})
	userCmds, err := airSwitchUserCmds(c.Fab.Spec.Config.Fabric.DefaultSwitchUsers)
	if err != nil {
		return fmt.Errorf("management switch users: %w", err)
	}
	setCmds := slices.Concat([]string{
		// NVUE owns the hostname: an apply without it resets Air's init hostname to "cumulus"
		"nv set system hostname " + AirMgmtSwitchName,
	}, userCmds, []string{
		fmt.Sprintf("nv set bridge domain br_default vlan %d,%d", AirMgmtSwitchVLAN, AirMgmtServerVLAN),
		fmt.Sprintf("nv set interface %s bridge domain br_default access %d", switchPorts, AirMgmtSwitchVLAN),
		fmt.Sprintf("nv set interface %s bridge domain br_default access %d", serverPorts, AirMgmtServerVLAN),
		// on by default, but the management switch is how to find out what's cabled where
		airLLDPCmd(opts.SwitchOS) + " state enabled",
		fmt.Sprintf("nv set interface %s,%s lldp state enabled", switchPorts, serverPorts),
	})
	checks := []string{"nv config show -o json | grep -q br_default"}
	for _, name := range slices.Sorted(maps.Keys(c.Fab.Spec.Config.Fabric.DefaultSwitchUsers)) {
		checks = append(checks, "id -u "+name+" >/dev/null 2>&1")
	}
	// servers and the control node only reach the oob-mgmt-server on the server VLAN, as each VLAB VM has a usernet
	// NIC of its own
	isolated := make([]string, 0, len(servers.Items)+1)
	for idx := range servers.Items {
		isolated = append(isolated, fmt.Sprintf("swp%d", AirMgmtServerFirstPort+idx))
	}
	isolated = append(isolated, AirMgmtControlExtPort)
	mgmtFiles := []AirTopoFileData{{Path: AirMgmtSwitchIsolationPatch, Content: airServerPortIsolation(isolated)}}
	setCmds = append(setCmds, "nv config patch "+AirMgmtSwitchIsolationPatch)
	for _, port := range isolated {
		checks = append(checks, "bridge -d link show dev "+port+" | grep -q 'isolated on'")
	}
	topoIn.Instructions = append(topoIn.Instructions, AirTopoInstruction{
		Node:              AirMgmtSwitchName,
		Name:              "bridge management VLANs, isolate the servers and enable LLDP",
		Executor:          "file",
		RunAgainOnRebuild: true,
		WaitForNetwork:    false,
		Data: AirTopoInstructionData{
			Files: append([]AirTopoFileData{{Path: AirMgmtSwitchScript, Content: airMgmtSwitchScript(setCmds, checks)}}, mgmtFiles...),
			// Air marks the instruction complete unless this fails, and the log is the only record of what happened
			PostCommands: []string{"bash " + AirMgmtSwitchScript + " >" + AirMgmtSwitchScriptLog + " 2>&1"},
		},
	})

	oobExtMAC, err := ifaceMAC(AirOOBServerName, AirOOBServerExtIface)
	if err != nil {
		return err
	}
	oobServersMAC, err := ifaceMAC(AirOOBServerName, AirOOBServerServersIface)
	if err != nil {
		return err
	}
	topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
		Name:    AirOOBServerName,
		NIC:     "virtio",
		CPU:     4,
		Memory:  8192,
		Storage: 100, // the work dir with the control node installer
		OS:      AirOOBServerOS,
		OOB:     true,
	})
	if err := mgmtLink(AirOOBServerName, AirOOBServerServersIface, oobServersMAC, AirMgmtServerUplink); err != nil {
		return err
	}
	topoIn.Links = append(topoIn.Links,
		AirTopoLink{
			Endpoints: []AirTopoLinkEndpoint{
				{Interface: AirOOBServerExtIface, Node: AirOOBServerName, MAC: oobExtMAC},
			},
			Outbound: true,
		},
	)
	keyFiles, keyCmds, err := airControlUserKeys(c.Fab.Spec.Config.Control.DefaultUser.AuthorizedKeys)
	if err != nil {
		return err
	}
	topoIn.Instructions = append(topoIn.Instructions, AirTopoInstruction{
		Node:              AirOOBServerName,
		Name:              airOOBServerInstructName,
		Executor:          "file",
		RunAgainOnRebuild: true,
		WaitForNetwork:    false,
		Data: AirTopoInstructionData{
			Files: append(slices.Clone(keyFiles), AirTopoFileData{
				Path:    AirServerNetworkdFile,
				Content: airServersNetwork(AirOOBServerServersIface, serverGW, append([]airServerLease{controlLease}, serverLeases...)),
			}),
			PostCommands: slices.Concat(keyCmds, airHostsCmds(append([]airServerLease{controlLease}, serverLeases...)), []string{
				// Air's image runs isc-dhcp-server, which would answer the server VLAN before networkd does
				"systemctl disable --now isc-dhcp-server isc-dhcp-server6 || true",
				"systemctl enable --now systemd-networkd",
				"networkctl reload",
				"networkctl reconfigure " + AirOOBServerServersIface,
			}),
		},
	})

	controlMgmtMAC, err := ifaceMAC(controlName, AirControlMgmtIface)
	if err != nil {
		return err
	}
	topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
		Name:    controlName,
		NIC:     "virtio",
		CPU:     DefaultSizes.Control.CPU,
		Memory:  DefaultSizes.Control.RAM,
		Storage: DefaultSizes.Control.Disk,
		OS:      AirControlOS,
	})
	if err := mgmtLink(controlName, AirControlMgmtIface, controlMgmtMAC, AirMgmtSwitchUplink); err != nil {
		return err
	}
	if err := mgmtLink(controlName, AirControlExtIface, controlExtMAC, AirMgmtControlExtPort); err != nil {
		return err
	}
	controlFiles, err := airControlHostFiles(control, c.Fab.Spec.Config.Control.VIP)
	if err != nil {
		return err
	}
	topoIn.Instructions = append(topoIn.Instructions, AirTopoInstruction{
		Node:              controlName,
		Name:              airControlInstructName,
		Executor:          "file",
		RunAgainOnRebuild: true,
		WaitForNetwork:    false,
		Data: AirTopoInstructionData{
			Files: slices.Concat(controlFiles, keyFiles, []AirTopoFileData{
				{Path: AirControlExtNetworkdFile, Content: airServerMgmtNetwork(controlExtMAC)},
			}),
			PostCommands: slices.Concat([]string{
				"mkdir -p /opt/bin",
				"hostnamectl set-hostname " + controlName,
				fmt.Sprintf("grep -qx '127.0.0.1 %[1]s' /etc/hosts || echo '127.0.0.1 %[1]s' >> /etc/hosts", controlName),
			}, keyCmds, []string{
				// the image runs lldpd too, announcing the hostname from before Air's init renamed the node
				"systemctl disable --now lldpd || true",
				"networkctl reload",
				"networkctl reconfigure " + AirControlExtIface + " " + AirControlMgmtIface,
			}),
		},
	})
	toolboxVersion := flatcar.ToolboxVersion(c.Fab)
	if toolboxVersion == "" {
		return fmt.Errorf("no toolbox version found") //nolint:err113
	}
	toolboxImage := flatcar.ToolboxImage + ":" + string(toolboxVersion)
	for _, lease := range serverLeases {
		topoIn.Instructions = append(topoIn.Instructions, AirTopoInstruction{
			Node:              lease.Name,
			Name:              airServerMgmtInstructName,
			Executor:          "file",
			RunAgainOnRebuild: true,
			WaitForNetwork:    false,
			Data: AirTopoInstructionData{
				Files: []AirTopoFileData{{Path: AirServerNetworkdFileServer, Content: airServerMgmtNetwork(lease.MAC)}},
				PostCommands: []string{
					// the image runs lldpd too, announcing the hostname from before Air's init renamed the server
					"systemctl disable --now lldpd || true",
					"networkctl reload",
					"networkctl reconfigure eth0",
				},
			},
		})
	}
	for _, lease := range serverLeases {
		topoIn.Instructions = append(topoIn.Instructions, airServerToolsInstruction(lease.Name, toolboxImage))
	}
	topoIn.Services = append(topoIn.Services, AirTopoService{
		Node:        AirOOBServerName,
		Interface:   AirOOBServerExtIface,
		Name:        "ssh",
		NodePort:    22,
		ServiceType: "SSH",
	})

	translatePort := func(in string) (string, string) {
		parts := strings.SplitN(in, "/", 2)
		if len(parts) != 2 {
			return "<invalid>", "<invalid>"
		}

		if port, ok := strings.CutPrefix(parts[1], "E1/"); ok {
			parts[1] = "swp" + port
		}

		// TODO replace with port base?
		if port, ok := strings.CutPrefix(parts[1], "enp2s"); ok {
			parts[1] = "eth" + port
		}

		return parts[0], parts[1]
	}

	attaches := &vpcapi.VPCAttachmentList{}
	if err := c.Client.List(ctx, attaches); err != nil {
		return fmt.Errorf("listing vpc attachments: %w", err)
	}
	slices.SortFunc(attaches.Items, func(a, b vpcapi.VPCAttachment) int {
		return strings.Compare(a.Name, b.Name)
	})

	connList := &wiringapi.ConnectionList{}
	if err := c.Client.List(ctx, connList); err != nil {
		return fmt.Errorf("listing connections: %w", err)
	}
	slices.SortFunc(connList.Items, func(a, b wiringapi.Connection) int {
		return strings.Compare(a.Name, b.Name)
	})
	conns := map[string]wiringapi.Connection{}
	for _, conn := range connList.Items {
		conns[conn.Name] = conn
	}

	for _, server := range servers.Items {
		// servers get their (eth0) address on the server VLAN, not from the control node
		topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
			Name:    server.Name,
			NIC:     "virtio",
			CPU:     1,
			Memory:  1024,
			Storage: 10,
			OS:      "generic/ubuntu2404",
		})

		inServer := AirServersInServer{
			Ifaces: map[string]AirServersInServerIface{},
			Routes: map[string]AirServersInServerRoute{},
		}

		for _, attach := range attaches.Items {
			conn, ok := conns[attach.Spec.Connection]
			if !ok {
				return fmt.Errorf("connection not found for attachment %s", attach.Name) //nolint:err113
			}
			if conn.Spec.Unbundled == nil {
				return fmt.Errorf("VPCAttachment %s to non-unbundled connection %s", attach.Name, conn.Name) //nolint:err113
			}

			l := conn.Spec.Unbundled.Link
			device, port := translatePort(l.Server.Port)
			if device != server.Name {
				continue
			}

			p2pStr := attach.Annotations[vpcapi.AnnotationVPCAttachmentP2PLink]
			if p2pStr == "" {
				return fmt.Errorf("VPCAttachment %s missing p2p annotation", attach.Name) //nolint:err113
			}

			p2p, err := netip.ParsePrefix(p2pStr)
			if err != nil {
				return fmt.Errorf("VPCAttachment %s invalid p2p annotation: %w", attach.Name, err)
			}
			localIP := netip.PrefixFrom(p2p.Masked().Addr(), 31).String()
			swIP := p2p.Masked().Addr().Next().String()

			inServer.Ifaces[port] = AirServersInServerIface{
				IP: localIP,
			}

			// TODO limit to the VPC subnet?
			nsRoute, ok := inServer.Routes["10.0.0.0/8"]
			if !ok {
				inServer.Routes["10.0.0.0/8"] = AirServersInServerRoute{}
			}
			nsRoute.NextHops = append(nsRoute.NextHops, swIP)
			inServer.Routes["10.0.0.0/8"] = nsRoute

			// by convention we expect that the whole /24 is dedicated for a rail
			b := p2p.Masked().Addr().As4()
			b[3] = 0
			railPrefix := netip.PrefixFrom(netip.AddrFrom4(b), 24).String()
			inServer.Routes[railPrefix] = AirServersInServerRoute{
				NextHops: []string{swIP},
			}
		}

		serversIn.Servers[server.Name] = inServer
	}

	for _, conn := range connList.Items {
		_, _, _, links, err := conn.Spec.Endpoints()
		if err != nil {
			return fmt.Errorf("parsing connection endpoints: %w", err)
		}
		// links is a map, so sort for a stable topology
		for _, l1 := range slices.Sorted(maps.Keys(links)) {
			l2 := links[l1]
			d1, p1 := translatePort(l1)
			d2, p2 := translatePort(l2)

			mac1, err := ifaceMAC(d1, p1)
			if err != nil {
				return fmt.Errorf("connection %s: %w", conn.Name, err)
			}
			mac2, err := ifaceMAC(d2, p2)
			if err != nil {
				return fmt.Errorf("connection %s: %w", conn.Name, err)
			}

			topoIn.Links = append(topoIn.Links, AirTopoLink{
				Endpoints: []AirTopoLinkEndpoint{
					{
						Interface: p1,
						Node:      d1,
						MAC:       mac1,
					},
					{
						Interface: p2,
						Node:      d2,
						MAC:       mac2,
					},
				},
			})
		}
	}

	airLayout(topoIn.Nodes, []string{AirMgmtSwitchName, controlName, AirOOBServerName})

	topoBuf := &bytes.Buffer{}
	if err := cfgTmpl.Execute(topoBuf, topoIn); err != nil {
		return fmt.Errorf("executing topology template: %w", err)
	}

	if err := os.WriteFile(filepath.Join(resultDir, "topology.json"), topoBuf.Bytes(), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing topology file: %w", err)
	}

	c.Controls[0].Spec.External.Interface = "eth0"
	c.Controls[0].Spec.Management.Interface = "eth1"
	c.Fab.Spec.Config.Control.ManagementSubnetAnyDevice = true
	c.Fab.Spec.Config.Control.ManagementSubnetStatic = staticIPs
	c.Fab.Spec.Config.Registry = fabapi.RegistryConfig{
		Mode: fabapi.RegistryModeUpstream,
		Upstream: &fabapi.ControlConfigRegistryUpstream{
			Repo:   "ghcr.io",
			Prefix: "githedgehog",
		},
	}

	cfgBug := &bytes.Buffer{}
	if err := apiutil.PrintKubeObject(&c.Fab, c.Client.Scheme(), cfgBug, false); err != nil {
		return fmt.Errorf("printing fabricator: %w", err)
	}
	for _, control := range c.Controls {
		_, err := fmt.Fprintf(cfgBug, "---\n")
		if err != nil {
			return fmt.Errorf("writing separator: %w", err)
		}

		if err := apiutil.PrintKubeObject(&control, c.Client.Scheme(), cfgBug, false); err != nil {
			return fmt.Errorf("printing control node: %w", err)
		}
	}
	for _, n := range c.Nodes {
		_, err := fmt.Fprintf(cfgBug, "---\n")
		if err != nil {
			return fmt.Errorf("writing separator: %w", err)
		}

		if err := apiutil.PrintKubeObject(&n, c.Client.Scheme(), cfgBug, false); err != nil {
			return fmt.Errorf("printing node: %w", err)
		}
	}

	if err := os.WriteFile(filepath.Join(resultDir, "config.yaml"), cfgBug.Bytes(), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing config file: %w", err)
	}

	// TODO cache template
	setupServersTmpl, err := template.New("air_setup_server").Parse(vlabAirSetupServersTmpl)
	if err != nil {
		return fmt.Errorf("parsing setup servers template: %w", err)
	}

	setupServersBuf := &bytes.Buffer{}
	if err := setupServersTmpl.Execute(setupServersBuf, serversIn); err != nil {
		return fmt.Errorf("executing setup servers template: %w", err)
	}

	if err := os.WriteFile(filepath.Join(resultDir, "setup_servers.sh"), setupServersBuf.Bytes(), 0o755); err != nil { //nolint:gosec
		return fmt.Errorf("writing setup servers file: %w", err)
	}

	includeBuf := &bytes.Buffer{}
	if err := apiutil.PrintInclude(ctx, c.Client, includeBuf); err != nil {
		return fmt.Errorf("printing include: %w", err)
	}

	if err := os.WriteFile(filepath.Join(resultDir, "include.yaml"), includeBuf.Bytes(), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing include file: %w", err)
	}

	return nil
}
