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

// Instead of the Air automatic OOB network, which cables eth0 of every node, the topology has a management network of
// its own: an SN2201 bridging the switch management ports (eth0) to eth1 of the oob-mgmt-server that runs the control
// node, which serves DHCP on it. The oob-mgmt-server reaches outside the simulation through eth0.
const (
	AirOOBServerName       = "oob-mgmt-server"
	AirOOBServerOS         = "oob-mgmt-server"
	AirMgmtSwitchName      = "mgmt-switch"
	AirMgmtSwitchModel     = "SN2201"
	AirMgmtSwitchMaxPorts  = 48 // SN2201 1G ports, swp1-48, one per switch
	AirMgmtSwitchUplink    = "swp49"
	AirOOBServerMgmtIface  = "eth1"
	AirOOBServerExtIface   = "eth0"
	AirMgmtBridgeIfacesFmt = "swp1-%d," + AirMgmtSwitchUplink
)

// Air MACs follow the VLAB ones (VLABSwitchMACTmpl and VLABMACTmpl) with the Cumulus Networks OUI: switch boot (eth0)
// MACs by switch ID and all other interfaces by node ID and port number (eth0 is 0, swpN and ethN are N). Node IDs are
// in the VLAB VM order, servers and then switches by name, from 1, with the management switch after them and 0 for the
// control node, which runs on the oob-mgmt-server.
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
	Commands []string `json:"commands"`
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

	nodeIDs := map[string]int{}
	for _, server := range servers.Items {
		nodeIDs[server.Name] = 1 + len(nodeIDs)
	}
	for _, sw := range sws.Items {
		nodeIDs[sw.Name] = 1 + len(nodeIDs)
	}
	for _, name := range []string{AirMgmtSwitchName, AirOOBServerName} {
		if _, ok := nodeIDs[name]; ok {
			return fmt.Errorf("node name %s is reserved for the management network", name) //nolint:err113
		}
	}
	nodeIDs[AirMgmtSwitchName] = 1 + len(nodeIDs)
	nodeIDs[AirOOBServerName] = 0
	if len(nodeIDs) > 256 || len(sws.Items) > 256 {
		return fmt.Errorf("too many nodes for Air MACs: %d", len(nodeIDs)) //nolint:err113
	}
	if len(sws.Items) > AirMgmtSwitchMaxPorts {
		return fmt.Errorf("too many switches for the %s management switch: %d, at most %d", //nolint:err113
			AirMgmtSwitchModel, len(sws.Items), AirMgmtSwitchMaxPorts)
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

		// switch management port to the management switch port of the same number (from 1)
		mgmtPort := fmt.Sprintf("swp%d", idx+1)
		mgmtMAC, err := ifaceMAC(AirMgmtSwitchName, mgmtPort)
		if err != nil {
			return err
		}
		topoIn.Links = append(topoIn.Links, AirTopoLink{
			Endpoints: []AirTopoLinkEndpoint{
				{Interface: "eth0", Node: sw.Name, MAC: sw.Spec.Boot.MAC},
				{Interface: mgmtPort, Node: AirMgmtSwitchName, MAC: mgmtMAC},
			},
		})
	}

	// the management switch only bridges the switch management ports with the oob-mgmt-server, Air runs instructions
	// through its agent, which doesn't need the network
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
	topoIn.Instructions = append(topoIn.Instructions, AirTopoInstruction{
		Node:              AirMgmtSwitchName,
		Name:              "bridge management ports",
		Executor:          "shell",
		RunAgainOnRebuild: true,
		WaitForNetwork:    false,
		Data: AirTopoInstructionData{
			Commands: []string{
				"until nv show system >/dev/null 2>&1; do sleep 5; done",
				"nv set interface " + fmt.Sprintf(AirMgmtBridgeIfacesFmt, max(len(sws.Items), 1)) + " bridge domain br_default",
				"nv config apply -y",
			},
		},
	})

	oobExtMAC, err := ifaceMAC(AirOOBServerName, AirOOBServerExtIface)
	if err != nil {
		return err
	}
	oobMgmtMAC, err := ifaceMAC(AirOOBServerName, AirOOBServerMgmtIface)
	if err != nil {
		return err
	}
	uplinkMAC, err := ifaceMAC(AirMgmtSwitchName, AirMgmtSwitchUplink)
	if err != nil {
		return err
	}
	topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
		Name:    AirOOBServerName,
		NIC:     "virtio",
		CPU:     8,
		Memory:  8192,
		Storage: 100,
		OS:      AirOOBServerOS,
		OOB:     true,
	})
	topoIn.Links = append(topoIn.Links,
		AirTopoLink{
			Endpoints: []AirTopoLinkEndpoint{
				{Interface: AirMgmtSwitchUplink, Node: AirMgmtSwitchName, MAC: uplinkMAC},
				{Interface: AirOOBServerMgmtIface, Node: AirOOBServerName, MAC: oobMgmtMAC},
			},
		},
		AirTopoLink{
			Endpoints: []AirTopoLinkEndpoint{
				{Interface: AirOOBServerExtIface, Node: AirOOBServerName, MAC: oobExtMAC},
			},
			Outbound: true,
		},
	)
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
		// servers aren't on the management network
		topoIn.Nodes = append(topoIn.Nodes, AirTopoNode{
			Name:    server.Name,
			NIC:     "e1000",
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
