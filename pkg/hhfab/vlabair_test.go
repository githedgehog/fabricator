// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fmeta "go.githedgehog.com/fabric/api/meta"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
	kyaml "sigs.k8s.io/yaml"
)

type airTestTopo struct {
	Format  string `json:"format"`
	Name    string `json:"name"`
	Content struct {
		OOB   *bool `json:"oob"`
		Nodes map[string]struct {
			OS     string            `json:"os"`
			NIC    string            `json:"nic_model"`
			OOB    bool              `json:"oob"`
			Labels map[string]string `json:"labels"`
			Pos    struct {
				X int `json:"x"`
				Y int `json:"y"`
			} `json:"positioning"`
		} `json:"nodes"`
		Links        [][]airTestEndpoint  `json:"links"`
		Instructions []AirTopoInstruction `json:"instructions"`
		Services     []AirTopoService     `json:"services"`
	} `json:"content"`
}

// airTestEndpoint is a link endpoint: an interface or a special destination such as "outbound"
type airTestEndpoint struct {
	Interface string `json:"interface"`
	Node      string `json:"node"`
	MAC       string `json:"mac"`
	Special   string `json:"-"`
}

func (e *airTestEndpoint) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &e.Special) //nolint:wrapcheck
	}

	type plain airTestEndpoint

	return json.Unmarshal(data, (*plain)(e)) //nolint:wrapcheck
}

// newAirTestConfig builds the default vlab gen topology with Cumulus VX switches and the Air management subnet.
func newAirTestConfig(t *testing.T, mgmtSubnet, vip, dhcpStart, dhcpEnd string) *Config {
	t.Helper()

	f := fabapi.Fabricator{Spec: fabapi.FabricatorSpec{Config: fab.DefaultConfig}}
	f.Spec.Config.Control.ManagementSubnet = meta.Prefix(mgmtSubnet)
	f.Spec.Config.Control.VIP = meta.Prefix(vip)
	f.Spec.Config.Fabric.ManagementDHCPStart = meta.Addr(dhcpStart)
	f.Spec.Config.Fabric.ManagementDHCPEnd = meta.Addr(dhcpEnd)
	f.Default()
	require.NoError(t, f.CalculateVersions(fab.Versions))

	gen := apiutil.NewLoader()
	require.NoError(t, (&VLABBuilderDefault{
		// same as the vlab gen flag defaults
		ESLAGServers:         2,
		UnbundledServers:     1,
		BundledServers:       1,
		DefaultSwitchProfile: fmeta.SwitchProfileCmlsVX,
	}).Build(t.Context(), gen, f, nil))

	// round-trip through YAML like vlab gen and loading the include dir do, it defaults the objects
	wiring := &bytes.Buffer{}
	require.NoError(t, apiutil.PrintInclude(t.Context(), gen.GetClient(), wiring))
	l := apiutil.NewLoader()
	require.NoError(t, l.LoadAddWiring(t.Context(), wiring.Bytes()))

	c := &Config{
		WorkDir: t.TempDir(),
		Fab:     f,
		Controls: []fabapi.ControlNode{{
			Name: "control-1", Namespace: "fab",
		}},
		Client: l.GetClient(),
	}
	require.NoError(t, c.hydrate(t.Context(), c.Client))

	return c
}

func TestAirGenerateDefaultTopology(t *testing.T) {
	c := newAirTestConfig(t, AirManagementSubnet, "192.168.200.1/32", "192.168.200.128", "192.168.200.253")
	c.Fab.Spec.Config.Fabric.DefaultSwitchUsers = map[string]fabapi.SwitchUser{
		"admin": {Role: "admin", PasswordHash: "$5$admin", AuthorizedKeys: []string{"ssh-ed25519 AAAAadmin user@host"}},
		"op":    {Role: "operator", PasswordHash: "$5$op"},
	}
	c.Fab.Spec.Config.Control.DefaultUser.AuthorizedKeys = []string{"ssh-ed25519 AAAAcontrol1 user@host", " ssh-ed25519 AAAAcontrol2 "}
	require.NoError(t, c.AirGenerate(t.Context(), AirOpts{SwitchModel: AirDefaultSwitchModel}))

	// the work dir SSH key goes to the control node and switch users, as with vlab up
	vlabKey, err := getVLABSSHKey(c.WorkDir)
	require.NoError(t, err)
	require.NotEmpty(t, vlabKey, "vlab air creates the VLAB SSH key")
	vlabKeyFields := strings.Fields(vlabKey)

	resultDir := filepath.Join(c.WorkDir, ResultDir, "air")
	for _, name := range []string{"topology.json", "config.yaml", "include.yaml", "setup_servers.sh"} {
		require.FileExists(t, filepath.Join(resultDir, name))
	}

	raw, err := os.ReadFile(filepath.Join(resultDir, "topology.json"))
	require.NoError(t, err)

	topo := airTestTopo{}
	require.NoError(t, json.Unmarshal(raw, &topo), "topology.json must be valid JSON")
	require.Equal(t, "JSON", topo.Format)
	require.Equal(t, AirDefaultName, topo.Name, "import API requires a name")
	require.NotNil(t, topo.Content.OOB)
	require.False(t, *topo.Content.OOB, "the topology has its own management network instead of the Air one")

	// same as the default vlab gen: 2 spines, ESLAG leaf pair, orphan leaf and 6 servers, plus the management network
	nodes := topo.Content.Nodes
	require.Len(t, nodes, 5+6+3)
	switches := []string{"leaf-01", "leaf-02", "leaf-03", "spine-01", "spine-02"}
	for _, name := range switches {
		role := "leaf"
		if strings.HasPrefix(name, "spine") {
			role = "spine"
		}
		require.Equal(t, map[string]string{"model": AirDefaultSwitchModel, "role": role}, nodes[name].Labels, name)
		require.Equal(t, "cumulus-vx-"+strings.TrimPrefix(string(fab.CumulusMLXVersion), "v"), nodes[name].OS, name)
		require.False(t, nodes[name].OOB, name)
	}
	servers := []string{"server-01", "server-02", "server-03", "server-04", "server-05", "server-06"}
	for _, name := range servers {
		require.Contains(t, nodes, name)
		require.Empty(t, nodes[name].Labels, name)
		require.False(t, nodes[name].OOB, name)
	}
	require.Equal(t, map[string]string{"model": AirMgmtSwitchModel, "role": "mgmt"}, nodes[AirMgmtSwitchName].Labels)
	require.True(t, nodes[AirMgmtSwitchName].OOB)
	// the oob-mgmt-server stands in for the VLAB developer machine, the control node is a VM of its own named after
	// it, so Air's own hostname init sets the name it needs
	oobName := "oob-mgmt-server"
	require.Equal(t, AirOOBServerOS, nodes[oobName].OS)
	require.True(t, nodes[oobName].OOB)
	controlName := c.Controls[0].Name
	require.Equal(t, "control-1", controlName)
	require.Equal(t, "generic/ubuntu2404", nodes[controlName].OS)
	require.False(t, nodes[controlName].OOB)
	require.Empty(t, nodes[controlName].Labels)

	// 2 links per spine-leaf pair, 2 ESLAG servers with 2 links, 2 bundled with 2 and 2 unbundled with 1, then a
	// management link per switch and server, the 2 control node links, the oob-mgmt-server one and its outbound link
	require.Len(t, topo.Content.Links, 6*2+2*2+2*2+2*1+5+6+2+1+1)

	used := map[string]bool{}
	macs := map[string]string{} // node/interface -> MAC
	peers := map[string]string{}
	outbound := []string{}
	for _, link := range topo.Content.Links {
		require.Len(t, link, 2)
		for _, ep := range link {
			if ep.Special != "" {
				continue
			}
			require.Contains(t, nodes, ep.Node)
			require.Regexp(t, `^(swp|eth)[0-9]+$`, ep.Interface)
			key := ep.Node + "/" + ep.Interface
			require.False(t, used[key], "interface %s used twice", key)
			used[key] = true
			macs[key] = ep.MAC
		}
		if link[1].Special != "" {
			require.Equal(t, "outbound", link[1].Special)
			outbound = append(outbound, link[0].Node+"/"+link[0].Interface)

			continue
		}
		peers[link[0].Node+"/"+link[0].Interface] = link[1].Node + "/" + link[1].Interface
	}

	// switch management ports from swp1 and servers from swp25 on the management switch, the control node management
	// NIC on the switch VLAN, its external one and the oob-mgmt-server on the server VLAN
	for idx, name := range switches {
		require.Equal(t, fmt.Sprintf("%s/swp%d", AirMgmtSwitchName, 1+idx), peers[name+"/eth0"], name)
	}
	for idx, name := range servers {
		require.Equal(t, fmt.Sprintf("%s/swp%d", AirMgmtSwitchName, 25+idx), peers[name+"/eth0"], name)
	}
	require.Equal(t, AirMgmtSwitchName+"/swp49", peers[controlName+"/eth1"])
	require.Equal(t, AirMgmtSwitchName+"/swp50", peers[oobName+"/eth1"])
	require.Equal(t, AirMgmtSwitchName+"/swp51", peers[controlName+"/eth0"])
	require.NotContains(t, used, oobName+"/eth2", "the oob-mgmt-server isn't on the switch VLAN")
	require.Equal(t, []string{oobName + "/" + AirOOBServerExtIface}, outbound)
	mgmtPorts := 0
	for key := range used {
		if strings.HasPrefix(key, AirMgmtSwitchName+"/") {
			mgmtPorts++
		}
	}
	require.Equal(t, len(switches)+len(servers)+3, mgmtPorts)

	// the management switch keeps switches and servers in VLANs of their own and the oob-mgmt-server is reachable over SSH
	for name, node := range topo.Content.Nodes {
		require.Equal(t, "virtio", node.NIC, name)
	}

	// the layout from the top: management network, spines, leaves, servers
	pos := map[string][2]int{}
	for name, node := range topo.Content.Nodes {
		pos[name] = [2]int{node.Pos.X, node.Pos.Y}
	}
	require.Equal(t, map[string][2]int{
		"mgmt-switch": {832, -64}, "control-1": {1216, -64}, "oob-mgmt-server": {1600, -64},
		"spine-01": {832, 192}, "spine-02": {1088, 192},
		"leaf-01": {832, 448}, "leaf-02": {960, 448}, "leaf-03": {1088, 448},
		"server-01": {576, 768}, "server-02": {704, 768}, "server-03": {832, 768},
		"server-04": {960, 768}, "server-05": {1088, 768}, "server-06": {1216, 768},
	}, pos)

	require.Len(t, topo.Content.Instructions, 3+6+6)
	instr := topo.Content.Instructions[0]
	require.Equal(t, AirMgmtSwitchName, instr.Node)
	require.Equal(t, "file", instr.Executor)
	require.False(t, instr.WaitForNetwork, "there is no Air OOB network to wait for")
	require.True(t, instr.RunAgainOnRebuild)
	require.Equal(t, []string{
		"bash /usr/local/sbin/hh-mgmt-switch-config.sh >/var/log/hh-mgmt-switch-config.log 2>&1",
	}, instr.Data.PostCommands)
	require.Len(t, instr.Data.Files, 2)
	require.Equal(t, "/usr/local/sbin/hh-mgmt-switch-config.sh", instr.Data.Files[0].Path)
	// servers and the control node only reach the oob-mgmt-server uplink (swp50), not each other
	stanza := ""
	for _, port := range []int{25, 26, 27, 28, 29, 30, 51} {
		stanza += fmt.Sprintf("post-up bridge link set dev swp%d isolated on\n", port)
	}
	require.Equal(t, "/etc/hh-mgmt-switch-isolation.yaml", instr.Data.Files[1].Path)
	patch := []map[string]map[string]map[string]map[string]map[string]map[string]string{}
	require.NoError(t, kyaml.UnmarshalStrict([]byte(instr.Data.Files[1].Content), &patch), "NVUE patch must be YAML")
	require.Equal(t, []map[string]map[string]map[string]map[string]map[string]map[string]string{{
		"set": {"system": {"config": {"snippet": {"ifupdown2_eni": {"br_default": stanza}}}}},
	}}, patch, "a traditional snippet for the br_default stanza")
	script := instr.Data.Files[0].Content
	// in order, so the next one is searched after the previous one
	rest := script
	for _, line := range []string{
		"until nv show system >/dev/null 2>&1; do sleep 5; done\n",
		"ztp -d || true\n",
		"\tnv set system hostname mgmt-switch || return 1\n",
		"\tnv set system aaa user admin role system-admin || return 1\n",
		"\tnv set system aaa user admin hashed-password '$5$admin' || return 1\n",
		"\tnv set system aaa user admin ssh authorized-key key0 type ssh-ed25519 || return 1\n",
		"\tnv set system aaa user admin ssh authorized-key key0 key AAAAadmin || return 1\n",
		"\tnv set system aaa user admin ssh authorized-key key1 type " + vlabKeyFields[0] + " || return 1\n",
		"\tnv set system aaa user admin ssh authorized-key key1 key " + vlabKeyFields[1] + " || return 1\n",
		"\tnv set system aaa user op role nvue-monitor || return 1\n",
		"\tnv set system aaa user op hashed-password '$5$op' || return 1\n",
		"\tnv set system aaa user op ssh authorized-key key0 type " + vlabKeyFields[0] + " || return 1\n",
		"\tnv set system aaa user op ssh authorized-key key0 key " + vlabKeyFields[1] + " || return 1\n",
		"\tnv set bridge domain br_default vlan 10,20 || return 1\n",
		"\tnv set interface swp1-5,swp49 bridge domain br_default access 10 || return 1\n",
		"\tnv set interface swp25-30,swp50,swp51 bridge domain br_default access 20 || return 1\n",
		"\tnv set system lldp state enabled || return 1\n",
		"\tnv set interface swp1-5,swp49,swp25-30,swp50,swp51 lldp state enabled || return 1\n",
		"\tnv config patch /etc/hh-mgmt-switch-isolation.yaml || return 1\n",
		"\tnv config apply -y\n",
		"\tnv config show -o json | grep -q br_default &&\n\t\tid -u admin >/dev/null 2>&1 &&\n\t\tid -u op >/dev/null 2>&1 &&\n" +
			"\t\tbridge -d link show dev swp25 | grep -q 'isolated on' &&\n",
		"\t\tbridge -d link show dev swp30 | grep -q 'isolated on' &&\n",
		"\t\tbridge -d link show dev swp51 | grep -q 'isolated on'\n",
		"for attempt in $(seq 1 20); do\n",
		"\tif configure && applied; then\n\t\tnv config save\n",
		"exit 1\n",
	} {
		idx := strings.Index(rest, line)
		require.GreaterOrEqual(t, idx, 0, "script is missing, or has out of order: %q\n%s", line, script)
		rest = rest[idx+len(line):]
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		out, err := exec.CommandContext(t.Context(), bash, "-n", "-c", script).CombinedOutput()
		require.NoError(t, err, "script syntax: %s", out)
	}

	keyCmds := []string{
		"install -d -m 700 -o ubuntu -g ubuntu /home/ubuntu/.ssh",
		"touch /home/ubuntu/.ssh/authorized_keys && chown ubuntu:ubuntu /home/ubuntu/.ssh/authorized_keys && chmod 600 /home/ubuntu/.ssh/authorized_keys",
		`while read -r k; do grep -qxF "$k" /home/ubuntu/.ssh/authorized_keys || echo "$k" >> /home/ubuntu/.ssh/authorized_keys; done < /etc/ssh/hh-control-authorized-keys`,
	}
	keysFile := AirTopoFileData{Path: "/etc/ssh/hh-control-authorized-keys", Content: "ssh-ed25519 AAAAcontrol1 user@host\nssh-ed25519 AAAAcontrol2\n" + vlabKey + "\n"}

	srvInstr := topo.Content.Instructions[1]
	require.Equal(t, oobName, srvInstr.Node)
	require.Equal(t, "file", srvInstr.Executor)
	require.False(t, srvInstr.WaitForNetwork, "there is no Air OOB network to wait for")
	require.True(t, srvInstr.RunAgainOnRebuild)
	require.Empty(t, srvInstr.Data.Commands)
	// the control node external NIC gets the second address, the servers from the 11th
	srvNetwork := "[Match]\nName=eth1\n\n" +
		"[Network]\nAddress=172.31.0.1/24\nDHCPServer=yes\nIPMasquerade=ipv4\nConfigureWithoutCarrier=yes\nLLDP=yes\nEmitLLDP=yes\n\n" +
		"[DHCPServer]\nPoolOffset=2\nPoolSize=240\nEmitRouter=yes\nEmitDNS=yes\n" +
		"\n# control-1\n[DHCPServerStaticLease]\nMACAddress=44:38:39:fe:00:00\nAddress=172.31.0.2\n"
	for i := 1; i <= 6; i++ {
		srvNetwork += fmt.Sprintf("\n# server-%02d\n[DHCPServerStaticLease]\nMACAddress=44:38:39:fe:%02x:00\nAddress=172.31.0.%d\n", i, i, 10+i)
	}
	require.Equal(t, []AirTopoFileData{keysFile, {Path: "/etc/systemd/network/05-hh-servers.network", Content: srvNetwork}}, srvInstr.Data.Files)
	hostsCmds := []string{"grep -q ' control-1$' /etc/hosts || echo '172.31.0.2 control-1' >> /etc/hosts"}
	for i := 1; i <= 6; i++ {
		hostsCmds = append(hostsCmds, fmt.Sprintf("grep -q ' server-%02d$' /etc/hosts || echo '172.31.0.%d server-%02d' >> /etc/hosts", i, 10+i, i))
	}
	require.Equal(t, slices.Concat(keyCmds, hostsCmds, []string{
		"systemctl disable --now isc-dhcp-server isc-dhcp-server6 || true",
		"systemctl enable --now systemd-networkd",
		"networkctl reload",
		"networkctl reconfigure eth1",
	}), srvInstr.Data.PostCommands)

	ctrlInstr := topo.Content.Instructions[2]
	require.Equal(t, controlName, ctrlInstr.Node)
	require.Equal(t, "file", ctrlInstr.Executor)
	require.False(t, ctrlInstr.WaitForNetwork, "there is no Air OOB network to wait for")
	require.True(t, ctrlInstr.RunAgainOnRebuild)
	// what the control ignition sets up on Flatcar, for the control install on the Ubuntu control node, plus DHCP on
	// the server VLAN for its external NIC
	require.Equal(t, []AirTopoFileData{
		{
			Path: "/etc/systemd/network/05-hh-mgmt.network",
			Content: "[Match]\nName=eth1\nType=ether\n\n[Network]\nAddress=192.168.200.5/24\nAddress=192.168.200.1/32\nDHCP=no\n" +
				"IPv6AcceptRA=no\nIPv6SendRA=no\nLLDP=yes\nEmitLLDP=yes\nConfigureWithoutCarrier=yes\n",
		},
		{Path: "/etc/systemd/network/10-dummy.netdev", Content: "[NetDev]\nName=dummy0\nKind=dummy\n"},
		{
			Path:    "/etc/systemd/network/11-dummy.network",
			Content: "[Match]\nName=dummy0\n\n[Network]\nAddress=172.30.90.0/31\n\n[Route]\nGateway=172.30.90.1\nDestination=0.0.0.0/0\nMetric=42000\n",
		},
		{Path: "/etc/hostname", Content: "control-1\n"},
		{Path: "/etc/profile.d/hh-opt-bin.sh", Content: "case \":$PATH:\" in\n*:/opt/bin:*) ;;\n*) export PATH=\"$PATH:/opt/bin\" ;;\nesac\n"},
		keysFile,
		{
			Path:    "/etc/systemd/network/05-hh-external.network",
			Content: "[Match]\nMACAddress=44:38:39:fe:00:00\n\n[Network]\nDHCP=ipv4\nLLDP=yes\nEmitLLDP=yes\n\n[DHCPv4]\nClientIdentifier=mac\n",
		},
	}, ctrlInstr.Data.Files)
	require.Equal(t, slices.Concat([]string{
		"mkdir -p /opt/bin",
		"hostnamectl set-hostname control-1",
		"grep -qx '127.0.0.1 control-1' /etc/hosts || echo '127.0.0.1 control-1' >> /etc/hosts",
	}, keyCmds, []string{
		"systemctl disable --now lldpd || true",
		"networkctl reload",
		"networkctl reconfigure eth0 eth1",
	}), ctrlInstr.Data.PostCommands)
	if sh, err := exec.LookPath("sh"); err == nil {
		out, err := exec.CommandContext(t.Context(), sh, "-n", "-c", ctrlInstr.Data.Files[4].Content).CombinedOutput()
		require.NoError(t, err, "profile syntax: %s", out)
		for _, cmd := range slices.Concat(srvInstr.Data.PostCommands, ctrlInstr.Data.PostCommands) {
			out, err := exec.CommandContext(t.Context(), sh, "-n", "-c", cmd).CombinedOutput()
			require.NoError(t, err, "post command syntax %q: %s", cmd, out)
		}
	}

	for i, server := range servers {
		instr := topo.Content.Instructions[3+i]
		require.Equal(t, server, instr.Node)
		require.Equal(t, "file", instr.Executor)
		require.False(t, instr.WaitForNetwork, server)
		require.True(t, instr.RunAgainOnRebuild, server)
		require.Equal(t, []AirTopoFileData{{
			Path: "/etc/systemd/network/05-hh-mgmt.network",
			Content: fmt.Sprintf("[Match]\nMACAddress=44:38:39:fe:%02x:00\n\n[Network]\nDHCP=ipv4\nLLDP=yes\nEmitLLDP=yes\n\n"+
				"[DHCPv4]\nClientIdentifier=mac\n", i+1),
		}}, instr.Data.Files, server)
		require.Equal(t, []string{
			"systemctl disable --now lldpd || true", "networkctl reload", "networkctl reconfigure eth0",
		}, instr.Data.PostCommands, server)
	}
	// the helpers vlab up installs on VLAB servers, at the paths the VLAB tooling uses
	toolboxImage := "ghcr.io/githedgehog/toolbox:" + string(c.Fab.Status.Versions.Platform.Toolbox)
	require.NotEqual(t, "ghcr.io/githedgehog/toolbox:", toolboxImage)
	for i, server := range servers {
		instr := topo.Content.Instructions[3+6+i]
		require.Equal(t, server, instr.Node)
		require.Equal(t, "install hhnet and the Hedgehog toolbox", instr.Name)
		require.Equal(t, "file", instr.Executor)
		require.False(t, instr.WaitForNetwork, server)
		require.True(t, instr.RunAgainOnRebuild, server)
		require.Equal(t, []AirTopoFileData{
			{Path: "/usr/local/bin/hhnet", Content: string(hhnet)},
			{Path: "/usr/local/bin/hhtoolbox", Content: string(flatcar.HHToolbox)},
			{Path: "/etc/default/hh-toolbox.env", Content: "# Managed by Hedgehog Fabricator\nTOOLBOX_IMAGE=" + toolboxImage + "\n"},
		}, instr.Data.Files, server)
		require.Equal(t, []string{
			"chmod 0755 /usr/local/bin/hhnet /usr/local/bin/hhtoolbox",
			"install -d /opt/bin /etc/hedgehog",
			"ln -sf /usr/local/bin/hhnet /opt/bin/hhnet",
			"ln -sf /usr/local/bin/hhtoolbox /opt/bin/hhtoolbox",
			"ln -sf /usr/local/bin/hhtoolbox /usr/local/bin/toolbox",
			"install -m 0644 /etc/default/hh-toolbox.env /etc/hedgehog/toolbox.env",
			"timeout 600 sh -c 'until getent hosts ghcr.io >/dev/null; do sleep 5; done'",
			"command -v docker >/dev/null || (apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y docker.io)",
			"for i in $(seq 1 10); do docker pull -q " + toolboxImage + " && break; sleep 15; done; docker image inspect " + toolboxImage + " >/dev/null",
			"docker tag " + toolboxImage + " ghcr.io/githedgehog/toolbox:latest",
		}, instr.Data.PostCommands, server)
		if sh, err := exec.LookPath("sh"); err == nil {
			for _, cmd := range instr.Data.PostCommands {
				out, err := exec.CommandContext(t.Context(), sh, "-n", "-c", cmd).CombinedOutput()
				require.NoError(t, err, "post command syntax %q: %s", cmd, out)
			}
		}
	}
	require.Equal(t, []AirTopoService{{
		Node: oobName, Interface: AirOOBServerExtIface, Name: "ssh", NodePort: 22, ServiceType: "SSH",
	}}, topo.Content.Services)

	// VLAB-style MACs with the Cumulus OUI: switch management ports by switch ID (in name order, as vlab gen numbers
	// them), everything else by node ID (servers and then switches from 1, the management switch and the
	// oob-mgmt-server after them and the control node 0, as in VLAB) and port number
	require.Equal(t, map[string]string{
		"leaf-01/eth0":         "44:38:39:ff:00:00",
		"spine-02/eth0":        "44:38:39:ff:04:00",
		"server-01/eth0":       "44:38:39:fe:01:00",
		"server-01/eth2":       "44:38:39:fe:01:02",
		"leaf-01/swp1":         "44:38:39:fe:07:01",
		"leaf-02/swp8":         "44:38:39:fe:08:08",
		"spine-01/swp1":        "44:38:39:fe:0a:01",
		"spine-02/swp6":        "44:38:39:fe:0b:06",
		"mgmt-switch/swp1":     "44:38:39:fe:0c:01",
		"mgmt-switch/swp25":    "44:38:39:fe:0c:19",
		"mgmt-switch/swp49":    "44:38:39:fe:0c:31",
		"mgmt-switch/swp50":    "44:38:39:fe:0c:32",
		"mgmt-switch/swp51":    "44:38:39:fe:0c:33",
		"control-1/eth0":       "44:38:39:fe:00:00",
		"control-1/eth1":       "44:38:39:fe:00:01",
		"oob-mgmt-server/eth0": "44:38:39:fe:0d:00",
		"oob-mgmt-server/eth1": "44:38:39:fe:0d:01",
	}, map[string]string{
		"leaf-01/eth0":         macs["leaf-01/eth0"],
		"spine-02/eth0":        macs["spine-02/eth0"],
		"server-01/eth0":       macs["server-01/eth0"],
		"server-01/eth2":       macs["server-01/eth2"],
		"leaf-01/swp1":         macs["leaf-01/swp1"],
		"leaf-02/swp8":         macs["leaf-02/swp8"],
		"spine-01/swp1":        macs["spine-01/swp1"],
		"spine-02/swp6":        macs["spine-02/swp6"],
		"mgmt-switch/swp1":     macs["mgmt-switch/swp1"],
		"mgmt-switch/swp25":    macs["mgmt-switch/swp25"],
		"mgmt-switch/swp49":    macs["mgmt-switch/swp49"],
		"mgmt-switch/swp50":    macs["mgmt-switch/swp50"],
		"mgmt-switch/swp51":    macs["mgmt-switch/swp51"],
		"control-1/eth0":       macs["control-1/eth0"],
		"control-1/eth1":       macs["control-1/eth1"],
		"oob-mgmt-server/eth0": macs["oob-mgmt-server/eth0"],
		"oob-mgmt-server/eth1": macs["oob-mgmt-server/eth1"],
	})
	seen := map[string]string{}
	for iface, mac := range macs {
		require.Regexp(t, `^44:38:39:f[ef]:[0-9a-f]{2}:[0-9a-f]{2}$`, mac, iface)
		require.NotContains(t, seen, mac, "MAC %s of %s already used by %s", mac, iface, seen[mac])
		seen[mac] = iface
	}

	// the control node gets the switches by the same boot MACs and nothing else
	include, err := os.ReadFile(filepath.Join(resultDir, "include.yaml"))
	require.NoError(t, err)
	config, err := os.ReadFile(filepath.Join(resultDir, "config.yaml"))
	require.NoError(t, err)
	for idx := range 5 {
		mac := fmt.Sprintf(AirSwitchMACTmpl, idx)
		require.Contains(t, string(include), "mac: "+mac)
		require.Contains(t, string(config), mac+": 192.168.200.")
	}
	require.NotContains(t, string(config), AirOUI+":fe:", "only switches get static management IPs, servers aren't on their VLAN")
	require.NotContains(t, string(include), "0c:20:12")
}

func TestAirGenerateNoModel(t *testing.T) {
	c := newAirTestConfig(t, AirManagementSubnet, "192.168.200.1/32", "192.168.200.128", "192.168.200.253")
	require.NoError(t, c.AirGenerate(t.Context(), AirOpts{Name: "custom", SwitchOS: "cumulus-vx-5.16.1"}))

	raw, err := os.ReadFile(filepath.Join(c.WorkDir, ResultDir, "air", "topology.json"))
	require.NoError(t, err)

	topo := airTestTopo{}
	require.NoError(t, json.Unmarshal(raw, &topo))
	require.Equal(t, "custom", topo.Name)
	require.Equal(t, map[string]string{"role": "spine"}, topo.Content.Nodes["spine-01"].Labels)
	require.Equal(t, "cumulus-vx-5.16.1", topo.Content.Nodes["spine-01"].OS)
}

func TestAirLLDPCmd(t *testing.T) {
	for image, cmd := range map[string]string{
		"cumulus-vx-5.19.0": "nv set system lldp",
		"cumulus-vx-5.15.0": "nv set system lldp",
		"cumulus-vx-6.0.0":  "nv set system lldp",
		"cumulus-vx-5.14.1": "nv set service lldp",
		"cumulus-vx-4.4.5":  "nv set service lldp",
		"custom-image":      "nv set system lldp",
	} {
		require.Equal(t, cmd, airLLDPCmd(image), image)
	}
}

func TestAirGenerateWrongManagementSubnet(t *testing.T) {
	c := newAirTestConfig(t, "172.30.0.0/21", "172.30.0.1/32", "172.30.4.0", "172.30.7.254")
	err := c.AirGenerate(t.Context(), AirOpts{})
	require.ErrorContains(t, err, AirManagementSubnet)
}

func TestAirGenerateReservedControlName(t *testing.T) {
	for _, name := range []string{AirMgmtSwitchName, "oob-mgmt-server", "server-01", "leaf-01"} {
		c := newAirTestConfig(t, AirManagementSubnet, "192.168.200.1/32", "192.168.200.128", "192.168.200.253")
		c.Controls[0].Name = name
		require.ErrorContains(t, c.AirGenerate(t.Context(), AirOpts{SwitchModel: AirDefaultSwitchModel}), "reserved", name)
	}
}

func TestAirControlUserKeys(t *testing.T) {
	files, cmds, err := airControlUserKeys(nil)
	require.NoError(t, err)
	require.Empty(t, files)
	require.Empty(t, cmds, "nothing to add without keys")

	for _, keys := range [][]string{{""}, {"  "}, {"ssh-ed25519 AAAA\nssh-ed25519 BBBB"}, {"ssh-ed25519 AAAA\rBBBB"}} {
		_, _, err := airControlUserKeys(keys)
		require.Error(t, err, "%q", keys)
	}

	// the merge keeps the keys already there and adds each key once, also when it runs again on rebuild
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	files, cmds, err = airControlUserKeys([]string{"ssh-ed25519 AAAAnew a@b", "ssh-ed25519 AAAAold c@d"})
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Len(t, cmds, 3)
	dir := t.TempDir()
	keysFile, authKeys := filepath.Join(dir, "keys"), filepath.Join(dir, "authorized_keys")
	require.NoError(t, os.WriteFile(keysFile, []byte(files[0].Content), 0o600))
	require.NoError(t, os.WriteFile(authKeys, []byte("ssh-ed25519 AAAAair x@y\nssh-ed25519 AAAAold c@d\n"), 0o600))
	merge := strings.NewReplacer(AirControlKeysFile, keysFile, AirOOBServerUserKeysDir+"/authorized_keys", authKeys).Replace(cmds[2])
	for range 2 {
		out, err := exec.CommandContext(t.Context(), sh, "-c", merge).CombinedOutput()
		require.NoError(t, err, "merge: %s", out)
	}
	got, err := os.ReadFile(authKeys)
	require.NoError(t, err)
	require.Equal(t, "ssh-ed25519 AAAAair x@y\nssh-ed25519 AAAAold c@d\nssh-ed25519 AAAAnew a@b\n", string(got))
}

func TestAirSwitchUserCmdsInvalid(t *testing.T) {
	for name, user := range map[string]fabapi.SwitchUser{
		"unknown role":   {Role: "superuser", PasswordHash: "$5$x"},
		"no hash":        {Role: "admin"},
		"quote in hash":  {Role: "admin", PasswordHash: "$5$x'y"},
		"key without it": {Role: "admin", PasswordHash: "$5$x", AuthorizedKeys: []string{"ssh-ed25519"}},
	} {
		_, err := airSwitchUserCmds(map[string]fabapi.SwitchUser{"admin": user})
		require.Error(t, err, name)
	}
}

func TestAirControlHostFilesInvalid(t *testing.T) {
	control := fabapi.ControlNode{
		Name: "control-1",
		Spec: fabapi.ControlNodeSpec{
			Management: fabapi.ControlNodeManagement{IP: "192.168.200.5/24"},
			Dummy:      fabapi.ControlNodeDummy{IP: "172.30.90.0/30"},
		},
	}
	_, err := airControlHostFiles(control, "192.168.200.1/32")
	require.Error(t, err, "dummy must be a /31")

	control.Spec.Dummy.IP = "172.30.90.0/31"
	_, err = airControlHostFiles(control, "")
	require.Error(t, err, "VIP is required")

	files, err := airControlHostFiles(control, "192.168.200.1/32")
	require.NoError(t, err)
	require.Len(t, files, 5)
}
