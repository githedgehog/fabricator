// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fmeta "go.githedgehog.com/fabric/api/meta"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
)

type airTestTopo struct {
	Format  string `json:"format"`
	Name    string `json:"name"`
	Content struct {
		OOB   *bool `json:"oob"`
		Nodes map[string]struct {
			OS     string            `json:"os"`
			OOB    bool              `json:"oob"`
			Labels map[string]string `json:"labels"`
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
	require.NoError(t, c.AirGenerate(t.Context(), AirOpts{SwitchModel: AirDefaultSwitchModel}))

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
	require.Len(t, nodes, 5+6+2)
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
	require.Equal(t, AirOOBServerOS, nodes[AirOOBServerName].OS)
	require.True(t, nodes[AirOOBServerName].OOB)

	// 2 links per spine-leaf pair, 2 ESLAG servers with 2 links, 2 bundled with 2 and 2 unbundled with 1, then a
	// management link per switch, the management switch uplink and the oob-mgmt-server outbound link
	require.Len(t, topo.Content.Links, 6*2+2*2+2*2+2*1+5+1+1)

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

	// the switch management ports and only them are on the management switch, which goes up to the oob-mgmt-server
	for idx, name := range switches {
		require.Equal(t, fmt.Sprintf("%s/swp%d", AirMgmtSwitchName, idx+1), peers[name+"/eth0"], name)
	}
	for _, name := range servers {
		require.NotContains(t, used, name+"/eth0", "servers aren't on the management network")
	}
	require.Equal(t, AirOOBServerName+"/"+AirOOBServerMgmtIface, peers[AirMgmtSwitchName+"/"+AirMgmtSwitchUplink])
	require.Equal(t, []string{AirOOBServerName + "/" + AirOOBServerExtIface}, outbound)
	mgmtPorts := 0
	for key := range used {
		if strings.HasPrefix(key, AirMgmtSwitchName+"/") {
			mgmtPorts++
		}
	}
	require.Equal(t, len(switches)+1, mgmtPorts)

	// the management switch bridges its ports and the oob-mgmt-server is reachable over SSH
	require.Len(t, topo.Content.Instructions, 1)
	instr := topo.Content.Instructions[0]
	require.Equal(t, AirMgmtSwitchName, instr.Node)
	require.Equal(t, "shell", instr.Executor)
	require.False(t, instr.WaitForNetwork, "there is no Air OOB network to wait for")
	require.Contains(t, instr.Data.Commands, "nv set interface swp1-5,swp49 bridge domain br_default")
	require.Equal(t, []AirTopoService{{
		Node: AirOOBServerName, Interface: AirOOBServerExtIface, Name: "ssh", NodePort: 22, ServiceType: "SSH",
	}}, topo.Content.Services)

	// VLAB-style MACs with the Cumulus OUI: switch management ports by switch ID (in name order, as vlab gen numbers
	// them), everything else by node ID (servers and then switches from 1, the management switch after them and the
	// oob-mgmt-server, running the control node, 0) and port number
	require.Equal(t, map[string]string{
		"leaf-01/eth0":         "44:38:39:ff:00:00",
		"spine-02/eth0":        "44:38:39:ff:04:00",
		"server-01/eth2":       "44:38:39:fe:01:02",
		"leaf-01/swp1":         "44:38:39:fe:07:01",
		"leaf-02/swp8":         "44:38:39:fe:08:08",
		"spine-01/swp1":        "44:38:39:fe:0a:01",
		"spine-02/swp6":        "44:38:39:fe:0b:06",
		"mgmt-switch/swp1":     "44:38:39:fe:0c:01",
		"mgmt-switch/swp49":    "44:38:39:fe:0c:31",
		"oob-mgmt-server/eth0": "44:38:39:fe:00:00",
		"oob-mgmt-server/eth1": "44:38:39:fe:00:01",
	}, map[string]string{
		"leaf-01/eth0":         macs["leaf-01/eth0"],
		"spine-02/eth0":        macs["spine-02/eth0"],
		"server-01/eth2":       macs["server-01/eth2"],
		"leaf-01/swp1":         macs["leaf-01/swp1"],
		"leaf-02/swp8":         macs["leaf-02/swp8"],
		"spine-01/swp1":        macs["spine-01/swp1"],
		"spine-02/swp6":        macs["spine-02/swp6"],
		"mgmt-switch/swp1":     macs["mgmt-switch/swp1"],
		"mgmt-switch/swp49":    macs["mgmt-switch/swp49"],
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
	require.NotContains(t, string(config), AirOUI+":fe:", "only switches get static management IPs")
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

func TestAirGenerateWrongManagementSubnet(t *testing.T) {
	c := newAirTestConfig(t, "172.30.0.0/21", "172.30.0.1/32", "172.30.4.0", "172.30.7.254")
	err := c.AirGenerate(t.Context(), AirOpts{})
	require.ErrorContains(t, err, AirManagementSubnet)
}
