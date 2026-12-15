// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	agentapi "go.githedgehog.com/fabric/api/agent/v1beta1"
	gwapi "go.githedgehog.com/fabric/api/gateway/v1alpha1"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/util/sshutil"
	corev1 "k8s.io/api/core/v1"
	kmetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var AllZeroPrefix = []string{"0.0.0.0/0"}

// defaultVRFName is the SONiC default VRF, used as a fallback when a VPC has no per-VRF table
// (e.g. L3Flat mode) and as the lookup VRF for some static external route checks.
const defaultVRFName = "default"

// add a single VPC peering spec to an existing map, which will be the input for DoSetupPeerings
func appendVpcPeeringSpecByName(vpcPeerings map[string]*vpcapi.VPCPeeringSpec, vpc1, vpc2 string, vpc1Subnets, vpc2Subnets []string) {
	entryName := fmt.Sprintf("%s--%s", vpc1, vpc2)
	vpc1SP := vpcapi.VPCPeer{}
	vpc1SP.Subnets = vpc1Subnets
	vpc2SP := vpcapi.VPCPeer{}
	vpc2SP.Subnets = vpc2Subnets
	vpcPeerings[entryName] = &vpcapi.VPCPeeringSpec{
		Permit: []map[string]vpcapi.VPCPeer{
			{
				vpc1: vpc1SP,
				vpc2: vpc2SP,
			},
		},
	}
}

func appendVpcPeeringSpec(vpcPeerings map[string]*vpcapi.VPCPeeringSpec, index1, index2 int, vpc1Subnets, vpc2Subnets []string) {
	vpc1 := fmt.Sprintf("vpc-%02d", index1)
	vpc2 := fmt.Sprintf("vpc-%02d", index2)
	appendVpcPeeringSpecByName(vpcPeerings, vpc1, vpc2, vpc1Subnets, vpc2Subnets)
}

// add a single external peering spec to an existing map, which will be the input for DoSetupPeerings
func appendExtPeeringSpecByName(extPeerings map[string]*vpcapi.ExternalPeeringSpec, vpc, ext string, subnets []string, prefixes []string) {
	entryName := fmt.Sprintf("%s--%s", vpc, ext)
	prefixesSpec := make([]vpcapi.ExternalPeeringSpecPrefix, len(prefixes))
	for i, prefix := range prefixes {
		prefixesSpec[i] = vpcapi.ExternalPeeringSpecPrefix{
			Prefix: prefix,
		}
	}
	extPeerings[entryName] = &vpcapi.ExternalPeeringSpec{
		Permit: vpcapi.ExternalPeeringSpecPermit{
			VPC: vpcapi.ExternalPeeringSpecVPC{
				Name:    vpc,
				Subnets: subnets,
			},
			External: vpcapi.ExternalPeeringSpecExternal{
				Name:     ext,
				Prefixes: prefixesSpec,
			},
		},
	}
}

func appendExtPeeringSpec(extPeerings map[string]*vpcapi.ExternalPeeringSpec, vpcIndex int, ext string, subnets []string, prefixes []string) {
	vpc := fmt.Sprintf("vpc-%02d", vpcIndex)
	appendExtPeeringSpecByName(extPeerings, vpc, ext, subnets, prefixes)
}

// populate the vpcPeerings map with all possible VPC peering combinations
func populateFullMeshVpcPeerings(ctx context.Context, kube kclient.Client, vpcPeerings map[string]*vpcapi.VPCPeeringSpec) error {
	vpcs := &vpcapi.VPCList{}
	if err := kube.List(ctx, vpcs); err != nil {
		return fmt.Errorf("listing VPCs: %w", err)
	}
	for i := range len(vpcs.Items) {
		for j := i + 1; j < len(vpcs.Items); j++ {
			appendVpcPeeringSpec(vpcPeerings, i+1, j+1, []string{}, []string{})
		}
	}

	return nil
}

// populate the vpcPeerings map with a "full loop" of VPC peering connections, i.e.
// each VPC is connected to the next one in the list, and the last one is connected to the first
func populateFullLoopVpcPeerings(ctx context.Context, kube kclient.Client, vpcPeerings map[string]*vpcapi.VPCPeeringSpec) error {
	vpcs := &vpcapi.VPCList{}
	if err := kube.List(ctx, vpcs); err != nil {
		return fmt.Errorf("listing VPCs: %w", err)
	}
	for i := range len(vpcs.Items) {
		appendVpcPeeringSpec(vpcPeerings, i+1, (i+1)%len(vpcs.Items)+1, []string{}, []string{})
	}

	return nil
}

// populate the externalPeerings map with all possible external VPC peering combinations, skipping proxy static externals
// as they require gateway peerings with NAT to work
func populateAllExternalVpcPeerings(ctx context.Context, kube kclient.Client, extPeerings map[string]*vpcapi.ExternalPeeringSpec) error {
	vpcs := &vpcapi.VPCList{}
	if err := kube.List(ctx, vpcs); err != nil {
		return fmt.Errorf("listing VPCs: %w", err)
	}
	exts := &vpcapi.ExternalList{}
	if err := kube.List(ctx, exts); err != nil {
		return fmt.Errorf("listing externals: %w", err)
	}
	extAttachs := &vpcapi.ExternalAttachmentList{}
	if err := kube.List(ctx, extAttachs); err != nil {
		return fmt.Errorf("listing external attachments: %w", err)
	}
	proxyExts := map[string]bool{}
	for _, attach := range extAttachs.Items {
		if attach.Spec.Static != nil && attach.Spec.Static.Proxy {
			proxyExts[attach.Spec.External] = true
		}
	}

	for i, vpc := range vpcs.Items {
		for _, ext := range exts.Items {
			if ext.Spec.Static != nil && proxyExts[ext.Name] {
				continue
			}
			if ext.Spec.IPv4Namespace == vpc.Spec.IPv4Namespace {
				subnets := slices.Collect(maps.Keys(vpc.Spec.Subnets))
				appendExtPeeringSpec(extPeerings, i+1, ext.Name, subnets, AllZeroPrefix)
			}
		}
	}

	return nil
}

// Get last applied generation of the hedgehog agent on switch swName
func getAgentGen(ctx context.Context, kube kclient.Client, swName string) (int64, error) {
	ag := &agentapi.Agent{}
	err := kube.Get(ctx, kclient.ObjectKey{Name: swName, Namespace: kmetav1.NamespaceDefault}, ag)
	if err != nil {
		return -1, fmt.Errorf("getting agent %s: %w", swName, err)
	}

	return ag.Status.LastAppliedGen, nil
}

// Wait until the hedgehog agent on switch swName has moved beyond the given generation
func waitAgentGen(ctx context.Context, kube kclient.Client, swName string, lastGen int64) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ag := &agentapi.Agent{}

	for {
		err := kube.Get(ctx, kclient.ObjectKey{Name: swName, Namespace: kmetav1.NamespaceDefault}, ag)
		if err != nil {
			return fmt.Errorf("getting agent %s: %w", swName, err)
		}
		if ag.Status.LastAppliedGen > lastGen {
			break
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for agent %s to move past generation %d: %w", swName, lastGen, ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}

	return nil
}

// Run a configure command on switch swName via the sonic-cli.
// Each of the strings in cmds is going to be wrapped in double quotes and
// passed as a separate argument to sonic-cli.
func execConfigCmd(ctx context.Context, ssh *sshutil.Config, swName string, cmds ...string) error {
	cmdList := []string{"sonic-cli", "-c", "configure"} //nolint:prealloc
	for _, c := range cmds {
		// add escaped double quotes around the command
		cmdList = append(cmdList, "-c", fmt.Sprintf("\"%s\"", c))
	}
	if stdout, stderr, err := ssh.Run(ctx, strings.Join(cmdList, " ")); err != nil {
		slog.Error("Configuring switch", "switch", swName, "error", err, "stderr", stderr)
		slog.Debug("Stdout of errored command", "output", stdout)

		return fmt.Errorf("configuring switch %s: %w", swName, err)
	}

	return nil
}

func (testCtx *VPCPeeringTestCtx) getSSH(ctx context.Context, nodeName string) (*sshutil.Config, error) {
	return testCtx.vlabCfg.SSH(ctx, testCtx.vlab, nodeName)
}

// Enable or disable the hedgehog agent on switch swName.
func changeAgentStatus(ctx context.Context, ssh *sshutil.Config, swName string, up bool) error {
	cmd := fmt.Sprintf("sudo systemctl %s hedgehog-agent.service", map[bool]string{true: "start", false: "stop"}[up])
	_, stderr, err := ssh.Run(ctx, cmd)
	if err != nil {
		return fmt.Errorf("changing agent status on switch %s: %w: %s", swName, err, stderr)
	}

	return nil
}

// Change the admin status of a switch port: (no) shutdown in the sonic-cli, or the link state in
// NVUE on Cumulus. The agent brings a port that is down this way back up when it starts, as its
// config then differs from the applied one, the same as it does on SONiC.
//
// On Cumulus, NVUE keeps one pending revision for every nv command on the switch. If the agent was
// stopped in the middle of its config replace, that revision is partial, and applying it on top of
// the port change removes the rest of the switch config, management included. Detaching first
// starts the port change from the applied revision instead.
func changeSwitchPortStatus(ctx context.Context, ssh *sshutil.Config, deviceName, nosPortName string, cumulus, up bool) error {
	slog.Debug("Changing switch port status", "device", deviceName, "port", nosPortName, "up", up)
	if cumulus {
		state := "down"
		if up {
			state = "up" // as the agent sets it, so its next apply finds nothing to change
		}
		cmd := fmt.Sprintf("sudo -n nv config detach && sudo -n nv set interface %s link state %s && sudo -n nv config apply -y", nosPortName, state)
		// an apply that cuts the switch off would otherwise leave the command waiting forever
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		if _, stderr, err := ssh.Run(runCtx, cmd); err != nil {
			return fmt.Errorf("changing port %s status on switch %s: %w: %s", nosPortName, deviceName, err, stderr)
		}

		return nil
	}
	if up {
		if err := execConfigCmd(ctx, ssh, deviceName, fmt.Sprintf("interface %s", nosPortName), "no shutdown"); err != nil {
			return err
		}
	} else {
		if err := execConfigCmd(ctx, ssh, deviceName, fmt.Sprintf("interface %s", nosPortName), "shutdown"); err != nil {
			return err
		}
	}

	return nil
}

// check the server's other links are up, disable agent, shutdown port on switch, test connectivity,
// enable agent, set port up
func shutDownLinkAndTest(ctx context.Context, testCtx *VPCPeeringTestCtx, link wiringapi.ServerToSwitchLink, others []wiringapi.ServerToSwitchLink, matrix *ConnectivityMatrix) (returnErr error) {
	// with another link already down, taking this one down cuts the server off and reads as a failover bug
	if len(others) > 0 {
		server := link.Server.DeviceName()
		serverSSH, err := testCtx.getSSH(ctx, server)
		if err != nil {
			return fmt.Errorf("getting ssh config for server %s: %w", server, err)
		}
		files := make([]string, 0, len(others))
		for _, other := range others {
			files = append(files, other.Server.LocalPortName()+"/operstate")
		}
		// prints <nic>/operstate:<state> for each link
		cmd := "cd /sys/class/net && grep -H . " + strings.Join(files, " ")
		// a link brought back up by the previous round may still be coming up
		checkCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		for {
			stdout, stderr, err := serverSSH.Run(checkCtx, cmd)
			if err != nil {
				return fmt.Errorf("reading link state on server %s: %w: %s", server, err, stderr)
			}
			state := map[string]string{}
			for line := range strings.SplitSeq(stdout, "\n") {
				if nic, st, ok := strings.Cut(strings.TrimSpace(line), "/operstate:"); ok {
					state[nic] = st
				}
			}
			down := []string{}
			for _, other := range others {
				if state[other.Server.LocalPortName()] != "up" {
					down = append(down, fmt.Sprintf("%s (%s)", other.Server.LocalPortName(), other.Switch.Port))
				}
			}
			if len(down) == 0 {
				break
			}
			select {
			case <-checkCtx.Done():
				return fmt.Errorf("server %s has links down before taking %s (%s) down: %s", server, link.Server.LocalPortName(), link.Switch.Port, strings.Join(down, ", ")) //nolint:err113
			case <-time.After(5 * time.Second):
			}
		}
	}

	switchPort := link.Switch
	deviceName := switchPort.DeviceName()
	// get switch profile to find the port name in sonic-cli
	sw := &wiringapi.Switch{}
	switchName := switchPort.DeviceName()
	if err := testCtx.kube.Get(ctx, kclient.ObjectKey{Namespace: kmetav1.NamespaceDefault, Name: switchName}, sw); err != nil {
		return fmt.Errorf("getting switch %s: %w", switchName, err)
	}
	profile := &wiringapi.SwitchProfile{}
	if err := testCtx.kube.Get(ctx, kclient.ObjectKey{Namespace: kmetav1.NamespaceDefault, Name: sw.Spec.Profile}, profile); err != nil {
		return fmt.Errorf("getting switch profile %s: %w", sw.Spec.Profile, err)
	}
	portMap, err := profile.Spec.GetAPI2NOSPortsFor(&sw.Spec)
	if err != nil {
		return fmt.Errorf("getting API2NOS ports for switch %s: %w", switchName, err)
	}
	nosPortName, ok := portMap[switchPort.LocalPortName()]
	if !ok {
		return fmt.Errorf("port %s not found in switch profile %s for switch %s", switchPort.LocalPortName(), profile.Name, deviceName) //nolint:err113
	}
	// disable agent
	swSSH, sshErr := testCtx.getSSH(ctx, deviceName)
	if sshErr != nil {
		return fmt.Errorf("getting ssh config for switch %s: %w", deviceName, sshErr)
	}
	if err := changeAgentStatus(ctx, swSSH, deviceName, false); err != nil {
		return fmt.Errorf("disabling HH agent: %w", err)
	}
	defer func() {
		maxRetries := 5
		sleepTime := time.Second * 5
		for i := range maxRetries {
			if err := changeAgentStatus(ctx, swSSH, deviceName, true); err != nil {
				slog.Error("Enabling HH agent", "error", err)
				if i < maxRetries-1 {
					slog.Warn("Retrying", "delay", sleepTime)
					time.Sleep(sleepTime)
				}
			} else {
				return
			}
		}
		if returnErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("could not enable HH agent on switch %s after %d attempts", deviceName, maxRetries)) //nolint:err113
		} else {
			returnErr = fmt.Errorf("could not enable HH agent on switch %s after %d attempts", deviceName, maxRetries) //nolint:err113
		}
	}()

	// set port down
	if err := changeSwitchPortStatus(ctx, swSSH, deviceName, nosPortName, testCtx.cumulus, false); err != nil {
		return fmt.Errorf("setting switch port down: %w", err)
	}
	defer func() {
		if err := changeSwitchPortStatus(ctx, swSSH, deviceName, nosPortName, testCtx.cumulus, true); err != nil {
			portErr := fmt.Errorf("setting port up on %s: %w", deviceName, err)
			if returnErr != nil {
				returnErr = errors.Join(returnErr, portErr)
			} else {
				returnErr = portErr
			}
		}
	}()

	// wait a little for changes to settle
	slog.Debug("Waiting 5 seconds")
	time.Sleep(5 * time.Second)

	var connCheckErr error
	if matrix == nil {
		connCheckErr = DoVLABTestConnectivity(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts)
	} else {
		connCheckErr = DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix)
	}

	return connCheckErr
}

// getSwitchesForVPC returns the set of leaf switch names that have VPCAttachments for the given VPC.
func getSwitchesForVPC(ctx context.Context, kube kclient.Client, vpcName string) (map[string]bool, error) {
	attachments := &vpcapi.VPCAttachmentList{}
	if err := kube.List(ctx, attachments, kclient.MatchingLabels{wiringapi.LabelVPC: vpcName}); err != nil {
		return nil, fmt.Errorf("listing attachments for vpc %s: %w", vpcName, err)
	}
	switches := map[string]bool{}
	for _, att := range attachments.Items {
		conn := &wiringapi.Connection{}
		if err := kube.Get(ctx, kclient.ObjectKey{
			Namespace: kmetav1.NamespaceDefault, Name: att.Spec.Connection,
		}, conn); err != nil {
			return nil, fmt.Errorf("getting connection %s: %w", att.Spec.Connection, err)
		}
		sws, _, _, _, _ := conn.Spec.Endpoints()
		for _, sw := range sws {
			switches[sw] = true
		}
	}

	return switches, nil
}

// switchVRFName returns the VRF a switch uses for vpcName, or its default VRF if vpcName is empty.
func switchVRFName(cumulus bool, vpcName string) string {
	switch {
	case vpcName == "":
		return defaultVRFName
	case cumulus:
		return "vpc-" + vpcName
	default:
		return "VrfV" + vpcName
	}
}

// checkRouteInSwitch reports whether FRR on the switch has route installed in vrfName. A CIDR
// matches only a route with exactly that prefix: a /25 or a /16 doesn't satisfy a /24. An address
// matches the longest prefix covering it, so a connected subnet satisfies it as soon as the
// interface has its IP. Routes whose next hops are all unreachable don't count: the unreachable
// default in every Cumulus VPC VRF, and blackhole or reject routes.
// SONiC's vtysh on the host runs it in the bgp container.
func checkRouteInSwitch(ctx context.Context, ssh *sshutil.Config, switchName, route, vrfName string) (bool, error) {
	cmd := fmt.Sprintf("sudo -n vtysh -c 'show ip route vrf %s %s json'", vrfName, route)
	stdout, stderr, err := ssh.Run(ctx, cmd)
	if err != nil {
		return false, fmt.Errorf("executing '%s' on switch %s: %w: %s", cmd, switchName, err, stderr)
	}

	// a VRF that doesn't exist yet gives "% VRF <name> not found" or {"warning": "..."}
	out := strings.TrimSpace(stdout)
	if !strings.HasPrefix(out, "{") {
		slog.Debug("No routes from switch yet", "switch", switchName, "vrf", vrfName, "output", out)

		return false, nil
	}
	prefixes := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(out), &prefixes); err != nil {
		return false, fmt.Errorf("parsing routes from switch %s: %w: %s", switchName, err, out)
	}
	for prefix, raw := range prefixes {
		if prefix == "warning" {
			continue
		}
		entries := []struct {
			Installed bool `json:"installed"`
			Nexthops  []struct {
				Unreachable bool `json:"unreachable"`
			} `json:"nexthops"`
		}{}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return false, fmt.Errorf("parsing route %s from switch %s: %w", prefix, switchName, err)
		}
		for _, e := range entries {
			if !e.Installed {
				continue
			}
			for _, nh := range e.Nexthops {
				if !nh.Unreachable {
					return true, nil
				}
			}
		}
	}

	return false, nil
}

// waitForNATPoolInVPC waits until poolCIDR, the NAT pool a gateway peering exposes to peerVPC,
// is installed in peerVPC's VRF on the leaves attached to it: the path peerVPC's servers use to
// reply to the pool and to reach a port forwarded on it. WaitReady only confirms the gateway and
// switches are programmed, not that the route has propagated through the fabric.
func (testCtx *VPCPeeringTestCtx) waitForNATPoolInVPC(ctx context.Context, peerVPC *vpcapi.VPC, poolCIDR string) error {
	leaves, err := getSwitchesForVPC(ctx, testCtx.kube, peerVPC.Name)
	if err != nil {
		return fmt.Errorf("getting switches for vpc %s: %w", peerVPC.Name, err)
	}
	if len(leaves) == 0 {
		return nil
	}
	vrfVPC := peerVPC.Name
	if peerVPC.Spec.Mode == vpcapi.VPCModeL3Flat {
		vrfVPC = ""
	}
	slog.Info("Waiting for NAT pool route on peer VPC leaves", "vpc", peerVPC.Name, "leaves", leaves, "pool", poolCIDR)

	return testCtx.waitForRoutesInSwitches(ctx, leaves, []string{poolCIDR}, vrfVPC)
}

// waitForNATPoolInExternal waits until poolCIDR, the NAT pool a gateway peering exposes to
// extName, is installed in the external's VRF on the switches attached to it, which is the path
// the external's traffic to the pool takes.
func (testCtx *VPCPeeringTestCtx) waitForNATPoolInExternal(ctx context.Context, extName, poolCIDR string) error {
	attaches := &vpcapi.ExternalAttachmentList{}
	if err := testCtx.kube.List(ctx, attaches, kclient.MatchingLabels{vpcapi.LabelExternal: extName}); err != nil {
		return fmt.Errorf("listing attachments for external %s: %w", extName, err)
	}
	switches := map[string]bool{}
	for _, attach := range attaches.Items {
		conn := &wiringapi.Connection{}
		if err := testCtx.kube.Get(ctx, kclient.ObjectKey{Namespace: kmetav1.NamespaceDefault, Name: attach.Spec.Connection}, conn); err != nil {
			return fmt.Errorf("getting connection %s: %w", attach.Spec.Connection, err)
		}
		sws, _, _, _, err := conn.Spec.Endpoints()
		if err != nil {
			return fmt.Errorf("getting endpoints of connection %s: %w", attach.Spec.Connection, err)
		}
		for _, sw := range sws {
			switches[sw] = true
		}
	}
	if len(switches) == 0 {
		return fmt.Errorf("no switches attached to external %s", extName) //nolint:err113
	}
	slog.Info("Waiting for NAT pool route on external switches", "external", extName, "switches", switches, "pool", poolCIDR)

	vrfName := "VrfE" + extName
	if testCtx.cumulus {
		vrfName = "ext-" + extName
	}

	return testCtx.waitForRoutesInSwitchVRFs(ctx, switches, []string{poolCIDR}, vrfName)
}

// wait until all switches in a set have a bunch of routes installed in the VRF of vpcName (the
// default VRF if empty), or error out after 3 minutes
func (testCtx *VPCPeeringTestCtx) waitForRoutesInSwitches(ctx context.Context, switches map[string]bool, routes []string, vpcName string) error {
	return testCtx.waitForRoutesInSwitchVRFs(ctx, switches, routes, switchVRFName(testCtx.cumulus, vpcName))
}

// wait until all switches in a set have a bunch of routes installed in vrfName, or error out after
// 3 minutes
func (testCtx *VPCPeeringTestCtx) waitForRoutesInSwitchVRFs(ctx context.Context, switches map[string]bool, routes []string, vrfName string) error {
	const timeout = 3 * time.Minute
	slog.Debug("Checking for routes in switches", "switches", switches, "routes", routes, "timeout", timeout)
	toCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sshs := make(map[string]*sshutil.Config, len(switches))
	for sw := range switches {
		ssh, err := testCtx.getSSH(ctx, sw)
		if err != nil {
			return fmt.Errorf("getting ssh config for switch %s: %w", sw, err)
		}
		sshs[sw] = ssh
	}

	for {
		allFound := true
		for sw := range switches {
			for _, route := range routes {
				if found, err := checkRouteInSwitch(toCtx, sshs[sw], sw, route, vrfName); err != nil {
					return fmt.Errorf("checking for route %s in switch %s vrf %s: %w", route, sw, vrfName, err)
				} else if !found {
					slog.Debug("Route not found yet", "switch", sw, "route", route, "vrf", vrfName)
					allFound = false

					break
				}
			}
		}
		if allFound {
			slog.Debug("All routes found in all switches")

			return nil
		}
		select {
		case <-toCtx.Done():
			return fmt.Errorf("timeout waiting for routes %v in switches %v", routes, switches) //nolint:err113
		case <-time.After(5 * time.Second):
		}
	}
}

const (
	// defaultDatapathConvergeTimeout bounds waitForDatapathConverged; see its doc on sizing.
	defaultDatapathConvergeTimeout = 90 * time.Second
	// convergePollInterval is the wait between probe rounds.
	convergePollInterval = 5 * time.Second
)

// waitForDatapathConverged polls connectivity, minus the iperf runs, until stableRounds
// consecutive rounds pass or timeout elapses. Ready pods and agents do not mean the dataplane is
// forwarding: a restarted gateway's BGP session still has to re-establish and its EVPN routes to
// reinstall, and a strict probe started in that tail loses its first packets.
//
// stableRounds > 1 exists because one clean round is not always enough evidence: measured on the
// gateway-failover revert step, a single successful round still let the strict probe right after
// it lose a packet in 3/3 tries on one topology, while three consecutive rounds measured 0/37 on
// the same topology. Callers that don't need that margin can pass 1.
//
// Use it only where the test itself caused the reconvergence, never to retry loss the fabric is
// not supposed to produce.
//
// timeout has to fit a probe round, not just the convergence tail: a round costs more on a matrix
// with external entries, whose curls each sit on a connect timeout while the path is down. A
// timeout too short for one round is reported as budget exhaustion, not as a convergence failure.
func (testCtx *VPCPeeringTestCtx) waitForDatapathConverged(ctx context.Context, opts TestConnectivityOpts, matrix *ConnectivityMatrix, timeout time.Duration, stableRounds int) error {
	// Drop the iperf runs: they measure throughput, not reachability, and dominate a round's cost.
	// This also drops the port-forward phase, gated on IPerfsSeconds alone; harmless, since that
	// probe waits for TCP reachability itself. Pings and curls stay, so reachability is asserted.
	probeOpts := opts
	probeOpts.IPerfsSeconds = 0

	slog.Info("Waiting for datapath convergence before strict connectivity test", "timeout", timeout, "stableRounds", stableRounds)

	start := time.Now()
	deadline := start.Add(timeout)
	rounds := 0
	stable := 0
	var lastErr error
	cutShort := false

	for {
		if !time.Now().Before(deadline) {
			if lastErr != nil {
				return fmt.Errorf("datapath did not converge within %s (%d rounds, %d/%d stable): %w", timeout, rounds, stable, stableRounds, lastErr)
			}

			note := ""
			if cutShort {
				note = ", last round cut short by the deadline"
			}

			return fmt.Errorf("datapath convergence gate ran out of budget after %s: no round completed%s", timeout, note) //nolint:err113
		}

		// The shared deadline, not a fresh timeout per round: otherwise a round starting just
		// before it would add another whole timeout on top.
		roundCtx, cancel := context.WithDeadline(ctx, deadline)
		var err error
		if matrix == nil {
			err = DoVLABTestConnectivity(roundCtx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, probeOpts)
		} else {
			err = DoVLABTestConnectivityWithMatrix(roundCtx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, probeOpts, matrix)
		}
		expired := roundCtx.Err() != nil
		cancel()
		rounds++

		switch {
		case err == nil:
			stable++
			if stable >= stableRounds {
				slog.Info("Datapath converged", "rounds", rounds, "took", time.Since(start))

				return nil
			}
			slog.Debug("Clean round, waiting for more before declaring converged", "round", rounds, "stable", stable)
		case ctx.Err() != nil:
			return fmt.Errorf("waiting for datapath convergence: %w", ctx.Err())
		case expired:
			// A probe cancelled in flight returns an error that reads like loss without being
			// evidence of any, so it stays out of lastErr and is reported as budget exhaustion.
			cutShort = true
			slog.Debug("Round cut short by the convergence deadline", "round", rounds, "err", err)
		default:
			stable = 0
			lastErr = err
			slog.Debug("Datapath not converged yet, retrying", "round", rounds, "err", err)
		}

		wait := min(convergePollInterval, time.Until(deadline))
		if wait <= 0 {
			continue
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for datapath convergence: %w", ctx.Err())
		case <-time.After(wait):
		}
	}
}

// check that the DHCP lease is within the expected range.
func checkDHCPLease(leaseInfo *DHCPLeaseInfo, expectedLease int, tolerance int) error {
	if leaseInfo == nil {
		return fmt.Errorf("DHCP lease info is nil") //nolint:err113
	}
	if !leaseInfo.HasLease {
		return fmt.Errorf("no DHCP lease found") //nolint:err113
	}
	if leaseInfo.ValidLifetime > expectedLease {
		return fmt.Errorf("DHCP lease valid lifetime %d is greater than expected %d", leaseInfo.ValidLifetime, expectedLease) //nolint:err113
	}
	if leaseInfo.ValidLifetime < expectedLease-tolerance {
		return fmt.Errorf("DHCP lease valid lifetime %d is less than expected %d (tolerance %d)", leaseInfo.ValidLifetime, expectedLease, tolerance) //nolint:err113
	}
	slog.Debug("DHCP lease check passed", "lease", leaseInfo.ValidLifetime, "expected", expectedLease, "tolerance", tolerance)

	return nil
}

func checkDHCPAdvRoutes(grepString, expectedPrefix, expectedGw string, disableDefaultRoute bool, l3mode bool, subnet string) error {
	// check default route
	defaultRoutePresent := strings.Contains(grepString, "default via")
	if disableDefaultRoute && defaultRoutePresent {
		return fmt.Errorf("DHCP advertised routes contain default route: %s", grepString) //nolint:err113
	} else if !disableDefaultRoute && !defaultRoutePresent {
		return fmt.Errorf("DHCP advertised routes do not contain default route, expected it to be present: %s", grepString) //nolint:err113
	}
	slog.Debug("DHCP default route check passed", "present", defaultRoutePresent, "disabled", disableDefaultRoute)
	// in l3mode, if default route is disabled, we expect the subnet to be present
	if l3mode && disableDefaultRoute {
		if !strings.Contains(grepString, fmt.Sprintf("%s via", subnet)) {
			return fmt.Errorf("DHCP advertised routes do not contain expected subnet %s in l3mode: %s", subnet, grepString) //nolint:err113
		}
		slog.Debug("DHCP advertised subnet check passed in l3mode", "subnet", subnet)
	}

	// check that the expected advertised route is present
	if !strings.Contains(grepString, fmt.Sprintf("%s via %s", expectedPrefix, expectedGw)) {
		return fmt.Errorf("DHCP advertised routes do not contain expected route %s via %s: %s", expectedPrefix, expectedGw, grepString) //nolint:err113
	}
	slog.Debug("DHCP advertised route check passed", "route", expectedPrefix, "gateway", expectedGw)
	slog.Debug("All DHCP advertised routes checks passed")

	return nil
}

// Enable or disable RoCE on a particular switch
func setRoCE(ctx context.Context, kube kclient.Client, swName string, roce bool) error {
	sw := &wiringapi.Switch{}
	if err := kube.Get(ctx, kclient.ObjectKey{Namespace: "default", Name: swName}, sw); err != nil {
		return fmt.Errorf("getting switch %s: %w", swName, err)
	}
	if sw.Spec.RoCE == roce {
		slog.Debug("RoCE already in the desired state", "switch", swName, "desiredState", roce)

		return nil
	}
	slog.Debug("Changing RoCE state on switch", "switch", swName, "desiredState", roce)
	currGen, getGenErr := getAgentGen(ctx, kube, swName)
	if getGenErr != nil {
		return getGenErr
	}
	sw.Spec.RoCE = roce
	if err := kube.Update(ctx, sw); err != nil {
		return fmt.Errorf("updating switch %s to set RoCE state: %w", swName, err)
	}
	slog.Debug("Waiting for switch to reboot after changing desired RoCE state", "switch", swName, "desiredState", roce)
	time.Sleep(6 * time.Minute) // wait for the switch to reboot and apply the changes
	if err := waitAgentGen(ctx, kube, swName, currGen); err != nil {
		return fmt.Errorf("waiting for agent generation after changing desired RoCE state: %w", err)
	}
	slog.Debug("Switch rebooted and RoCE state changed", "switch", swName, "desiredState", roce)

	return nil
}

// connHasSingleHomedServer returns true if conn is a server-bearing connection
// that is single-homed to the named switch (Unbundled or Bundled).
// ESLAG connections err-disable their LAG members for minutes after a
// rebooting peer comes back, which deadlines flake tests that need traffic to
// transit a freshly-rebooted switch; pick a non-ESLAG candidate instead.
func connHasSingleHomedServer(swName string, conn wiringapi.Connection) bool {
	switch {
	case conn.Spec.Unbundled != nil:
		return conn.Spec.Unbundled.Link.Switch.DeviceName() == swName
	case conn.Spec.Bundled != nil:
		for _, link := range conn.Spec.Bundled.Links {
			if link.Switch.DeviceName() == swName {
				return true
			}
		}
	}

	return false
}

// single-switch, dumbed down (no update as we don't need it here) version of WaitSwitchesReady
func waitSwitchReady(ctx context.Context, kube kclient.Client, swName string, appliedFor time.Duration, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	for {
		ag := &agentapi.Agent{}
		ready := false
		err := kube.Get(ctx, kclient.ObjectKey{Name: swName, Namespace: "default"}, ag)
		if err != nil {
			return fmt.Errorf("getting agent %q: %w", swName, err)
		}
		ready = ag.Status.LastAppliedGen == ag.Generation
		ready = ready && time.Since(ag.Status.LastHeartbeat.Time) < fabapi.AgentHeartbeatStale(ag.Spec.Config.HeartbeatInterval)
		if appliedFor > 0 {
			ready = ready && time.Since(ag.Status.LastAppliedTime.Time) >= appliedFor
		}

		if ready {
			slog.Debug("Switch is ready", "switch", swName, "appliedFor", appliedFor)

			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for switch %s to be ready: %w", swName, ctx.Err())
		case <-time.After(15 * time.Second):
		}
	}
}

// set port breakout mode on a portof a switch
func setPortBreakout(ctx context.Context, kube kclient.Client, swName string, port string, targetMode string, cumulus, waitCompleted bool) error {
	slog.Debug("Setting breakout mode", "switch", swName, "port", port, "mode", targetMode)
	sw := &wiringapi.Switch{}
	if err := kube.Get(ctx, kclient.ObjectKey{Namespace: "default", Name: swName}, sw); err != nil {
		return fmt.Errorf("getting switch %s: %w", swName, err)
	}
	if sw.Spec.PortBreakouts == nil {
		sw.Spec.PortBreakouts = make(map[string]string)
	}
	if currMode, ok := sw.Spec.PortBreakouts[port]; ok && currMode == targetMode {
		slog.Debug("Port already in target breakout mode, skipping", "switch", swName, "port", port, "mode", targetMode)

		return nil
	}
	currGen, genErr := getAgentGen(ctx, kube, swName)
	if genErr != nil {
		return fmt.Errorf("getting agent %s generation: %w", swName, genErr)
	}

	sw.Spec.PortBreakouts[port] = targetMode
	if err := kube.Update(ctx, sw); err != nil {
		return fmt.Errorf("updating switch %s to set breakout mode %s for port %s: %w", swName, targetMode, port, err)
	}
	slog.Debug("Waiting for switch to apply breakout mode", "switch", swName, "port", port, "mode", targetMode)
	time.Sleep(5 * time.Second)
	if err := waitAgentGen(ctx, kube, swName, currGen); err != nil {
		return fmt.Errorf("waiting for switch %s to apply breakout mode %s for port %s: %w", swName, targetMode, port, err)
	}
	slog.Debug("Waiting for this switch to be ready after breakout mode change", "switch", swName, "port", port, "mode", targetMode)
	// note: cannot use WaitSwitchesReady here because it waits for all switches and we are modifying them in parallel
	if err := waitSwitchReady(ctx, kube, swName, 1*time.Minute, 5*time.Minute); err != nil {
		return fmt.Errorf("waiting for switch %s to be ready after breakout mode change: %w", swName, err)
	}

	if waitCompleted {
		maxRetries := 10
		agent := &agentapi.Agent{}
		for i := range maxRetries {
			if err := kube.Get(ctx, kclient.ObjectKey{Namespace: "default", Name: swName}, agent); err != nil {
				return fmt.Errorf("getting agent %s after breakout mode change: %w", swName, err)
			}
			bkStatus, ok := agent.Status.State.Breakouts[port]
			if !ok {
				return fmt.Errorf("breakout mode %s for port %s on switch %s not found in agent status after applying breakout mode", targetMode, port, swName) //nolint:err113
			}
			if bkStatus.Mode != targetMode {
				return fmt.Errorf("breakout mode %s for port %s on switch %s not applied, expected %s but got %s", targetMode, port, swName, targetMode, bkStatus.Mode) //nolint:err113
			}
			// the Cumulus agent reports the breakout mode NVUE applied, but no status
			if bkStatus.Status == "Completed" || cumulus && bkStatus.Status == "" {
				slog.Debug("Breakout mode applied successfully", "switch", swName, "port", port, "mode", targetMode)

				return nil
			}
			if i < maxRetries-1 {
				slog.Debug("Breakout mode not yet completed, retrying", "switch", swName, "port", port, "mode", targetMode, "retry", i+1)
				time.Sleep(10 * time.Second)
			}
		}

		return fmt.Errorf("breakout mode %s for port %s on switch %s not completed after %d retries", targetMode, port, swName, maxRetries) //nolint:err113
	}

	return nil
}

// extBGPNATAnnotation is the annotation key on an External object that specifies the NAT pool CIDR
// for BGP external NAT tests. Each environment must use a unique CIDR so that when multiple
// environments run tests simultaneously, the edge device (DS2000) routes return traffic to the
// correct environment's gateway. The CIDR is dynamically learned by the edge device via BGP from
// the gateway when a peering is active, and withdrawn when the peering is removed.
// Example: hhfab.githedgehog.com/test-bgp-nat-pool: 192.168.85.0/24 (env-5)
const extBGPNATAnnotation = "hhfab.githedgehog.com/test-bgp-nat-pool"

// extStaticNATPoolAnnotation is the annotation key on a static External object that specifies
// the NAT pool CIDR for static external NAT tests. Each environment must use a unique /24 CIDR
// because the return routes are pre-configured as static routes on the shared edge device (DS2000)
// pointing to that environment's gateway — multiple environments would conflict if they shared
// the same CIDR. The annotation must be set to the /24 that DS2000 has a static route for via
// this environment's static external path.
// Example: hhfab.githedgehog.com/test-static-nat-pool: 192.168.81.0/24 (env-5)
const extStaticNATPoolAnnotation = "hhfab.githedgehog.com/test-static-nat-pool"

// getExternalBGPNATCIDR returns the BGP NAT pool CIDR from the External object's annotation.
// Returns ("", nil) if the annotation is absent, which callers should treat as skip.
func getExternalBGPNATCIDR(ctx context.Context, kube kclient.Client, extName string) (string, error) {
	ext := &vpcapi.External{}
	if err := kube.Get(ctx, kclient.ObjectKey{Namespace: kmetav1.NamespaceDefault, Name: extName}, ext); err != nil {
		return "", fmt.Errorf("getting external %s: %w", extName, err)
	}

	return ext.Annotations[extBGPNATAnnotation], nil
}

// getExternalStaticNATCIDR returns the static NAT pool CIDR from the External object's annotation.
// Returns ("", nil) if the annotation is absent, which callers should treat as skip.
func getExternalStaticNATCIDR(ctx context.Context, kube kclient.Client, extName string) (string, error) {
	ext := &vpcapi.External{}
	if err := kube.Get(ctx, kclient.ObjectKey{Namespace: kmetav1.NamespaceDefault, Name: extName}, ext); err != nil {
		return "", fmt.Errorf("getting external %s: %w", extName, err)
	}

	return ext.Annotations[extStaticNATPoolAnnotation], nil
}

// getExternalRemoteIP returns the IP of the external device from its ExternalAttachment.
// For static externals it uses spec.static.remoteIP; for BGP externals it uses spec.neighbor.ip.
// Returns empty string without error if no attachment with an IP is found.
func getExternalRemoteIP(ctx context.Context, kube kclient.Client, extName string) (string, error) {
	attachList := &vpcapi.ExternalAttachmentList{}
	if err := kube.List(ctx, attachList, kclient.MatchingLabels{vpcapi.LabelExternal: extName}); err != nil {
		return "", fmt.Errorf("listing external attachments for %s: %w", extName, err)
	}

	for _, attach := range attachList.Items {
		if attach.Spec.Static != nil && attach.Spec.Static.RemoteIP != "" {
			return attach.Spec.Static.RemoteIP, nil
		}
		if attach.Spec.Neighbor.IP != "" {
			return attach.Spec.Neighbor.IP, nil
		}
	}

	return "", nil
}

// appendGwExtInvertedPortForwardPeeringSpec adds a gateway external peering where the port-forward
// NAT is on the external side, allowing VPC to initiate connections to the external device.
// VPC subnets are exposed as-is (no NAT). The external device IP is NAT'd to natCIDR with
// port-forward rules, so VPC can connect to natCIDR:rule.As and reach extIP:rule.Port.
// Note: this is the reverse of the typical customer use case (where an external client connects
// INTO a VPC service). In tests, iperf is initiated from the VPC side (as client) targeting
// iperf3 services pre-configured on the DS2000. The other direction was too difficult to automate.
func appendGwExtInvertedPortForwardPeeringSpec(gwPeerings map[string]*gwapi.PeeringSpec, vpc *vpcapi.VPC, external, extIP, natCIDR string, portForwardRules []gwapi.PeeringNATPortForwardEntry) {
	entryName := fmt.Sprintf("%s--%s", vpc.Name, external)

	vpcExpose := gwapi.PeeringEntryExpose{}
	for _, subnet := range vpc.Spec.Subnets {
		vpcExpose.IPs = append(vpcExpose.IPs, gwapi.PeeringEntryIP{CIDR: subnet.Subnet})
	}

	extExpose := gwapi.PeeringEntryExpose{
		IPs: []gwapi.PeeringEntryIP{{CIDR: extIP + "/32"}},
		As:  []gwapi.PeeringEntryAs{{CIDR: natCIDR}},
		NAT: &gwapi.PeeringNAT{
			PortForward: &gwapi.PeeringNATPortForward{
				Ports: portForwardRules,
			},
		},
	}

	gwPeerings[entryName] = &gwapi.PeeringSpec{
		Peering: map[string]*gwapi.PeeringEntry{
			vpc.Name: {
				Expose: []gwapi.PeeringEntryExpose{vpcExpose},
			},
			"ext." + external: {
				Expose: []gwapi.PeeringEntryExpose{extExpose},
			},
		},
	}
}

// add a single gateway peering spec to an existing map, which will be the input for DoSetupPeerings
// If vpc1Subnets is empty, all subnets from the respective VPC will be used
func appendGwExtPeeringSpec(gwPeerings map[string]*gwapi.PeeringSpec, vpc1 *vpcapi.VPC, vpc1Subnets []string, external string) {
	entryName := fmt.Sprintf("%s--%s", vpc1.Name, external)

	// If no specific subnets provided, use all subnets from vpc1
	if len(vpc1Subnets) == 0 {
		vpc1Subnets = make([]string, 0, len(vpc1.Spec.Subnets))
		for _, subnet := range vpc1.Spec.Subnets {
			vpc1Subnets = append(vpc1Subnets, subnet.Subnet)
		}
	}

	vpc1Expose := gwapi.PeeringEntryExpose{}
	for _, subnet := range vpc1Subnets {
		vpc1Expose.IPs = append(vpc1Expose.IPs, gwapi.PeeringEntryIP{CIDR: subnet})
	}
	extExpose := gwapi.PeeringEntryExpose{
		DefaultDestination: true,
	}

	gwPeerings[entryName] = &gwapi.PeeringSpec{
		Peering: map[string]*gwapi.PeeringEntry{
			vpc1.Name: {
				Expose: []gwapi.PeeringEntryExpose{vpc1Expose},
			},
			"ext." + external: {
				Expose: []gwapi.PeeringEntryExpose{extExpose},
			},
		},
	}
}

// NATMode specifies the type of NAT to use
type NATMode int

const (
	// NATModeStatic uses static (1:1) NAT mapping
	NATModeStatic NATMode = iota
	// NATModeMasquerade uses masquerade (many:1) NAT with connection tracking
	NATModeMasquerade
	// NATModePortForward uses port-forwarding NAT
	NATModePortForward
	// NATModeMasqueradePortForward uses combined masquerade and port-forwarding NAT (two separate expose entries)
	NATModeMasqueradePortForward
)

// GwPeeringOptions contains optional parameters for gateway peering configuration
type GwPeeringOptions struct {
	// VPC1Subnets specifies which subnets from VPC1 to expose (if empty, all subnets are used)
	VPC1Subnets []string
	// VPC2Subnets specifies which subnets from VPC2 to expose (if empty, all subnets are used)
	VPC2Subnets []string
	// VPC1NATCIDR specifies the NAT CIDR ranges for VPC1
	VPC1NATCIDR []string
	// VPC2NATCIDR specifies the NAT CIDR ranges for VPC2
	VPC2NATCIDR []string
	// VPC1NATMode specifies the NAT mode for VPC1 (default: static)
	VPC1NATMode NATMode
	// VPC2NATMode specifies the NAT mode for VPC2 (default: static)
	VPC2NATMode NATMode
	// VPC1PortForwardRules specifies port-forwarding rules for VPC1
	VPC1PortForwardRules []gwapi.PeeringNATPortForwardEntry
	// VPC2PortForwardRules specifies port-forwarding rules for VPC2
	VPC2PortForwardRules []gwapi.PeeringNATPortForwardEntry
	// ACL is an optional peering-scoped ACL applied to the gateway peering.
	ACL *gwapi.PeeringACL
	// VPC1NotCIDRs specifies CIDRs to exclude from VPC1's exposed prefixes
	VPC1NotCIDRs []string
	// VPC2NotCIDRs specifies CIDRs to exclude from VPC2's exposed prefixes
	VPC2NotCIDRs []string
}

// GwExtPeeringOptions contains optional parameters for gateway external peering configuration
type GwExtPeeringOptions struct {
	// VPCSubnets specifies which subnets from VPC to expose (if empty, all subnets are used)
	VPCSubnets []string
	// VPCNATCIDR specifies the NAT CIDR ranges for VPC
	VPCNATCIDR []string
	// VPCNATMode specifies the NAT mode for VPC (default: static)
	VPCNATMode NATMode
	// VPCPortForwardRules specifies port-forwarding rules for VPC
	VPCPortForwardRules []gwapi.PeeringNATPortForwardEntry
}

// buildNATConfig creates a NAT configuration based on the specified mode and optional port-forward rules.
// Returns an error for invalid inputs (e.g. NATModePortForward with no rules, or an unknown mode).
func buildNATConfig(mode NATMode, portForwardRules []gwapi.PeeringNATPortForwardEntry) (*gwapi.PeeringNAT, error) {
	nat := &gwapi.PeeringNAT{}

	switch mode {
	case NATModeStatic:
		nat.Static = &gwapi.PeeringNATStatic{}
	case NATModeMasquerade:
		nat.Masquerade = &gwapi.PeeringNATMasquerade{
			IdleTimeout: kmetav1.Duration{Duration: 5 * time.Minute},
		}
	case NATModePortForward:
		if len(portForwardRules) == 0 {
			return nil, fmt.Errorf("NATModePortForward requires at least one port-forward rule") //nolint:err113
		}
		nat.PortForward = &gwapi.PeeringNATPortForward{
			IdleTimeout: kmetav1.Duration{Duration: 5 * time.Minute},
			Ports:       portForwardRules,
		}
	case NATModeMasqueradePortForward:
		// unreachable: buildExposes splits this mode into two separate expose entries
		// (NATModeMasquerade + NATModePortForward) before calling buildNATConfig.
		return nil, fmt.Errorf("NATModeMasqueradePortForward should not be passed to buildNATConfig directly") //nolint:err113
	default:
		return nil, fmt.Errorf("unknown NATMode %d passed to buildNATConfig", mode) //nolint:err113
	}

	return nat, nil
}

// pickUnusedHostAddress returns the first host address inside prefix that is not present
// in used, skipping the network and broadcast addresses. IPv4 only.
func pickUnusedHostAddress(prefix netip.Prefix, used map[netip.Addr]bool) (netip.Addr, error) {
	if !prefix.Addr().Is4() {
		return netip.Addr{}, fmt.Errorf("subnet %s is not IPv4", prefix) //nolint:err113
	}
	bits := prefix.Bits()
	if bits >= 31 {
		return netip.Addr{}, fmt.Errorf("subnet %s has no usable host addresses", prefix) //nolint:err113
	}

	base := prefix.Masked().Addr().As4()
	baseVal := binary.BigEndian.Uint32(base[:])
	// The bound is computed in uint64 because a /0 holds 2^32 addresses: as a uint32
	// the count would wrap to 0 and the bound would underflow to the whole space.
	lastOffset := uint64(1)<<(32-bits) - 2

	for offset := uint32(1); uint64(offset) <= lastOffset; offset++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], baseVal+offset)
		candidate := netip.AddrFrom4(b)
		if !used[candidate] {
			return candidate, nil
		}
	}

	return netip.Addr{}, fmt.Errorf("no unused host address found in subnet %s", prefix) //nolint:err113
}

// buildExposes constructs the PeeringEntryExpose slice for one side of a peering.
// For NATModeMasqueradePortForward, two entries are returned (masquerade + port-forward),
// because the gateway API schema does not allow both NAT types in a single expose entry;
// two entries with the same IPs/As but different NAT blocks is the intended workaround.
// natCIDRs must be non-empty whenever NAT is configured (gateway API requires expose.As
// and expose.NAT together). portForwardRules is only used for port-forward modes.
// notCIDRs each become a standalone expose.IPs entry with only Not set.
func buildExposes(subnets, natCIDRs, notCIDRs []string, mode NATMode, portForwardRules []gwapi.PeeringNATPortForwardEntry) ([]gwapi.PeeringEntryExpose, error) {
	makeBase := func() gwapi.PeeringEntryExpose {
		e := gwapi.PeeringEntryExpose{}
		for _, subnet := range subnets {
			e.IPs = append(e.IPs, gwapi.PeeringEntryIP{CIDR: subnet})
		}
		for _, notCIDR := range notCIDRs {
			e.IPs = append(e.IPs, gwapi.PeeringEntryIP{Not: notCIDR})
		}
		for _, natCIDR := range natCIDRs {
			e.As = append(e.As, gwapi.PeeringEntryAs{CIDR: natCIDR})
		}

		return e
	}

	if mode == NATModeMasqueradePortForward {
		if len(natCIDRs) == 0 {
			return nil, fmt.Errorf("NATModeMasqueradePortForward requires natCIDRs: gateway API requires expose.As and expose.NAT together") //nolint:err113
		}
		masq := makeBase()
		masqNAT, err := buildNATConfig(NATModeMasquerade, nil)
		if err != nil {
			return nil, fmt.Errorf("building masquerade NAT config: %w", err)
		}
		masq.NAT = masqNAT
		pf := makeBase()
		pfNAT, err := buildNATConfig(NATModePortForward, portForwardRules)
		if err != nil {
			return nil, fmt.Errorf("building port-forward NAT config: %w", err)
		}
		pf.NAT = pfNAT

		return []gwapi.PeeringEntryExpose{masq, pf}, nil
	}

	e := makeBase()
	if len(natCIDRs) > 0 || len(portForwardRules) > 0 {
		if len(natCIDRs) == 0 {
			return nil, fmt.Errorf("NAT configuration requires natCIDRs: gateway API requires expose.As and expose.NAT together") //nolint:err113
		}
		natCfg, err := buildNATConfig(mode, portForwardRules)
		if err != nil {
			return nil, fmt.Errorf("building NAT config: %w", err)
		}
		e.NAT = natCfg
	}

	return []gwapi.PeeringEntryExpose{e}, nil
}

// appendGwPeeringSpec adds a single gateway peering spec to an existing map, which will be the input for DoSetupPeerings
// If opts is nil, default options are used (all subnets, no NAT).
func appendGwPeeringSpec(gwPeerings map[string]*gwapi.PeeringSpec, vpc1, vpc2 *vpcapi.VPC, opts *GwPeeringOptions) error {
	entryName := fmt.Sprintf("%s--%s", vpc1.Name, vpc2.Name)

	// Handle nil opts
	if opts == nil {
		opts = &GwPeeringOptions{}
	}

	// If no specific subnets provided, use all subnets from vpc1
	vpc1Subnets := opts.VPC1Subnets
	if len(vpc1Subnets) == 0 {
		vpc1Subnets = make([]string, 0, len(vpc1.Spec.Subnets))
		for _, subnet := range vpc1.Spec.Subnets {
			vpc1Subnets = append(vpc1Subnets, subnet.Subnet)
		}
	}

	// If no specific subnets provided, use all subnets from vpc2
	vpc2Subnets := opts.VPC2Subnets
	if len(vpc2Subnets) == 0 {
		vpc2Subnets = make([]string, 0, len(vpc2.Spec.Subnets))
		for _, subnet := range vpc2.Spec.Subnets {
			vpc2Subnets = append(vpc2Subnets, subnet.Subnet)
		}
	}

	vpc1Exposes, err := buildExposes(vpc1Subnets, opts.VPC1NATCIDR, opts.VPC1NotCIDRs, opts.VPC1NATMode, opts.VPC1PortForwardRules)
	if err != nil {
		return fmt.Errorf("building VPC1 exposes for %s: %w", vpc1.Name, err)
	}
	vpc2Exposes, err := buildExposes(vpc2Subnets, opts.VPC2NATCIDR, opts.VPC2NotCIDRs, opts.VPC2NATMode, opts.VPC2PortForwardRules)
	if err != nil {
		return fmt.Errorf("building VPC2 exposes for %s: %w", vpc2.Name, err)
	}

	gwPeerings[entryName] = &gwapi.PeeringSpec{
		Peering: map[string]*gwapi.PeeringEntry{
			vpc1.Name: {
				Expose: vpc1Exposes,
			},
			vpc2.Name: {
				Expose: vpc2Exposes,
			},
		},
		ACL: opts.ACL,
	}

	return nil
}

// appendGwExtPeeringSpecWithNAT adds a gateway external peering spec with NAT configuration.
// If opts is nil, default options are used (all subnets, no NAT).
func appendGwExtPeeringSpecWithNAT(gwPeerings map[string]*gwapi.PeeringSpec, vpc *vpcapi.VPC, external string, opts *GwExtPeeringOptions) error {
	entryName := fmt.Sprintf("%s--%s", vpc.Name, external)

	if opts == nil {
		opts = &GwExtPeeringOptions{}
	}

	vpcSubnets := opts.VPCSubnets
	if len(vpcSubnets) == 0 {
		vpcSubnets = make([]string, 0, len(vpc.Spec.Subnets))
		for _, subnet := range vpc.Spec.Subnets {
			vpcSubnets = append(vpcSubnets, subnet.Subnet)
		}
	}

	extExpose := gwapi.PeeringEntryExpose{
		DefaultDestination: true,
	}

	vpcExposes, err := buildExposes(vpcSubnets, opts.VPCNATCIDR, nil, opts.VPCNATMode, opts.VPCPortForwardRules)
	if err != nil {
		return fmt.Errorf("building VPC exposes for %s: %w", vpc.Name, err)
	}

	gwPeerings[entryName] = &gwapi.PeeringSpec{
		Peering: map[string]*gwapi.PeeringEntry{
			vpc.Name: {
				Expose: vpcExposes,
			},
			"ext." + external: {
				Expose: []gwapi.PeeringEntryExpose{extExpose},
			},
		},
	}

	return nil
}

func (testCtx *VPCPeeringTestCtx) waitForDHCPRenewal(ctx context.Context, serverName, ifName string, shortLeaseTime uint32, vpcMode vpcapi.VPCMode) error {
	isL3Mode := vpcMode != vpcapi.VPCModeL2VNI

	ssh, err := testCtx.getSSH(ctx, serverName)
	if err != nil {
		return fmt.Errorf("getting ssh config for server %s: %w", serverName, err)
	}

	_, stderr, err := ssh.Run(ctx, fmt.Sprintf("sudo networkctl reconfigure %s", ifName))
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("reconfiguring interface to get short lease: %w (stderr: %s)", err, stderr)
		}

		return fmt.Errorf("reconfiguring interface to get short lease: %w", err)
	}

	// In L3VNI mode, check immediately for 2-step process
	if isL3Mode {
		shortLeaseFound := false
		for range 30 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("context cancelled during L3 reconfiguration polling: %w", ctx.Err())
			case <-time.After(1 * time.Second):
			}

			info, err := fetchAndParseDHCPLease(ctx, ssh, ifName)
			if err != nil || !info.HasLease {
				continue
			}

			// Look for short lease (L3VNI 2-step process)
			if !shortLeaseFound && info.ValidLifetime >= 5 && info.ValidLifetime <= 15 {
				shortLeaseFound = true
				slog.Debug("L3 mode short lease detected during reconfiguration", "server", serverName, "lease", info.ValidLifetime)

				continue
			}

			// Wait for full lease
			if info.ValidLifetime >= int(shortLeaseTime)-10 {
				if !shortLeaseFound {
					return fmt.Errorf("L3VNI mode requires 2-step lease process, but no short lease detected before full lease on %s", ifName) //nolint:err113
				}
				slog.Debug("L3 mode 2-step reconfiguration completed", "server", serverName, "final_lease", info.ValidLifetime)

				break
			}
		}
	} else {
		// L2VNI mode: simple wait
		select {
		case <-ctx.Done():
			return fmt.Errorf("context cancelled during initial wait: %w", ctx.Err())
		case <-time.After(15 * time.Second):
		}
	}

	initialInfo, err := fetchAndParseDHCPLease(ctx, ssh, ifName)
	if err != nil {
		return fmt.Errorf("parsing initial lease: %w", err)
	}
	if !initialInfo.HasLease {
		return fmt.Errorf("no initial lease found on %s", ifName) //nolint:err113
	}
	slog.Info("Initial short lease acquired", "server", serverName, "interface", ifName,
		"lease_time", initialInfo.ValidLifetime, "expected_short", shortLeaseTime)
	if err := checkDHCPLease(initialInfo, int(shortLeaseTime), 20); err != nil {
		return fmt.Errorf("initial lease time not as expected: %w", err)
	}

	// Wait longer to ensure renewal has time to complete
	// DHCP renewal happens at T1 (50% of lease = 30s), plus time for server response
	renewalWaitTime := time.Duration(shortLeaseTime/2+25) * time.Second
	slog.Info("Waiting for automatic DHCP renewal", "server", serverName, "wait_time", renewalWaitTime)

	select {
	case <-ctx.Done():
		return fmt.Errorf("context cancelled during renewal wait: %w", ctx.Err())
	case <-time.After(renewalWaitTime):
	}

	renewedInfo, err := fetchAndParseDHCPLease(ctx, ssh, ifName)
	if err != nil {
		return fmt.Errorf("parsing renewed lease: %w", err)
	}
	if !renewedInfo.HasLease {
		return fmt.Errorf("no lease found after renewal period on %s", ifName) //nolint:err113
	}
	slog.Info("Post-renewal lease state", "server", serverName, "interface", ifName,
		"lease_time", renewedInfo.ValidLifetime, "initial_lease", initialInfo.ValidLifetime)

	// Verify the renewed lease has the configured short lease time
	// This tests both that renewal works AND that the DHCP configuration is properly applied
	expectedRenewedLease := int(shortLeaseTime)
	if err := checkDHCPLease(renewedInfo, expectedRenewedLease, 20); err != nil {
		return fmt.Errorf("renewed lease time not as expected: %w", err)
	}

	// Also verify that renewal actually happened (lease didn't just count down)
	if renewedInfo.ValidLifetime <= initialInfo.ValidLifetime/2 {
		return fmt.Errorf("lease doesn't appear to have been renewed - time not refreshed (initial: %d, renewed: %d)", //nolint:err113
			initialInfo.ValidLifetime, renewedInfo.ValidLifetime)
	}

	slog.Info("DHCP renewal completed successfully", "server", serverName,
		"initial_lease", initialInfo.ValidLifetime, "renewed_lease", renewedInfo.ValidLifetime)

	return nil
}

type ServerWithInterface struct {
	Name      string
	Interface string
}

type RenewalResult struct {
	Server   string
	Duration time.Duration
	Error    error
}

type DHCPLeaseInfo struct {
	ValidLifetime     int
	PreferredLifetime int
	HasLease          bool
	LeaseText         string
}

func parseDHCPLease(output string) (*DHCPLeaseInfo, error) {
	info := &DHCPLeaseInfo{}

	lines := strings.SplitSeq(output, "\n")
	for line := range lines {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "valid_lft") {
			continue
		}

		info.HasLease = true
		info.LeaseText = line

		tokens := strings.Fields(line)

		for i, token := range tokens {
			if token == "valid_lft" && i+1 < len(tokens) {
				if stripped, found := strings.CutSuffix(tokens[i+1], "sec"); found {
					if lease, err := strconv.Atoi(stripped); err == nil {
						info.ValidLifetime = lease
					}
				}
			}
			if token == "preferred_lft" && i+1 < len(tokens) {
				if stripped, found := strings.CutSuffix(tokens[i+1], "sec"); found {
					if lease, err := strconv.Atoi(stripped); err == nil {
						info.PreferredLifetime = lease
					}
				}
			}
		}

		break
	}

	if info.HasLease && info.ValidLifetime == 0 {
		return nil, fmt.Errorf("failed to parse lease time from: %s", info.LeaseText) //nolint:err113
	}

	return info, nil
}

func fetchAndParseDHCPLease(ctx context.Context, ssh *sshutil.Config, ifName string) (*DHCPLeaseInfo, error) {
	output, _, err := ssh.Run(ctx, fmt.Sprintf("ip addr show dev %s proto 4", ifName))
	if err != nil {
		return nil, fmt.Errorf("running ip addr on the host: %w", err)
	}

	info, err := parseDHCPLease(output)
	if err != nil {
		return nil, fmt.Errorf("parsing lease: %w", err)
	}

	return info, nil
}

// getInterfaceIPv4 retrieves the IPv4 address assigned to the specified network interface.
func getInterfaceIPv4(ctx context.Context, ssh *sshutil.Config, ifName string) (string, error) {
	ipOut, _, err := ssh.Run(ctx, fmt.Sprintf("ip addr show dev %s proto 4 | grep 'inet ' | awk '{print $2}' | cut -d'/' -f1", ifName))
	if err != nil {
		return "", fmt.Errorf("getting IP address: %w", err)
	}

	return strings.TrimSpace(ipOut), nil
}

// getInterfaceMAC retrieves the MAC address of the specified network interface.
func getInterfaceMAC(ctx context.Context, ssh *sshutil.Config, ifName string) (string, error) {
	macOut, _, err := ssh.Run(ctx, fmt.Sprintf("ip link show %s | grep -o 'link/ether [0-9a-f:]*' | awk '{print $2}'", ifName))
	if err != nil {
		return "", fmt.Errorf("getting MAC address: %w", err)
	}

	return strings.TrimSpace(macOut), nil
}

// AttachedServerInfo contains information about a server attached to a VPC subnet.
type AttachedServerInfo struct {
	ServerName string
	Interface  string
	VPCName    string
	SubnetName string
	VPC        *vpcapi.VPC
	Subnet     *vpcapi.VPCSubnet
	Connection *wiringapi.Connection
}

var errNoAttachedServers = errors.New("no servers attached to VPC subnets found")

// findAnyAttachedServer finds the first server attached to any VPC subnet.
// Does not filter on DHCP being enabled. Skips hostBGP subnets as they behave differently.
// Returns errNoAttachedServers if no suitable server is found.
func findAnyAttachedServer(ctx context.Context, kube kclient.Client) (*AttachedServerInfo, error) {
	vpcAttaches := &vpcapi.VPCAttachmentList{}
	if err := kube.List(ctx, vpcAttaches); err != nil {
		return nil, fmt.Errorf("listing VPCAttachments: %w", err)
	}

	for _, attach := range vpcAttaches.Items {
		conn := &wiringapi.Connection{}
		if err := kube.Get(ctx, kclient.ObjectKey{
			Namespace: kmetav1.NamespaceDefault,
			Name:      attach.Spec.Connection,
		}, conn); err != nil {
			continue
		}

		_, serverNames, _, _, err := conn.Spec.Endpoints()
		if err != nil || len(serverNames) != 1 {
			continue
		}

		vpc := &vpcapi.VPC{}
		if err := kube.Get(ctx, kclient.ObjectKey{
			Namespace: kmetav1.NamespaceDefault,
			Name:      attach.Spec.VPCName(),
		}, vpc); err != nil {
			continue
		}

		subnetName := attach.Spec.SubnetName()
		subnet := vpc.Spec.Subnets[subnetName]
		if subnet == nil || subnet.HostBGP {
			continue
		}

		var ifName string
		if conn.Spec.Unbundled != nil {
			ifName = fmt.Sprintf("%s.%d", conn.Spec.Unbundled.Link.Server.LocalPortName(), subnet.VLAN)
		} else {
			ifName = fmt.Sprintf("bond0.%d", subnet.VLAN)
		}

		return &AttachedServerInfo{
			ServerName: serverNames[0],
			Interface:  ifName,
			VPCName:    vpc.Name,
			SubnetName: subnetName,
			VPC:        vpc,
			Subnet:     subnet,
			Connection: conn,
		}, nil
	}

	return nil, errNoAttachedServers
}

// finds all servers attached to a subnet in a VPC
func findAllServersInSubnet(ctx context.Context, kube kclient.Client, vpcName, subnetName string) ([]ServerWithInterface, error) {
	servers := []ServerWithInterface{}
	vpc := vpcapi.VPC{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: vpcName, Namespace: kmetav1.NamespaceDefault}, &vpc); err != nil {
		return servers, fmt.Errorf("getting VPC %s: %w", vpcName, err)
	}
	subnet, ok := vpc.Spec.Subnets[subnetName]
	if !ok {
		return servers, fmt.Errorf("no subnet %s in VPC %s", subnetName, vpcName) //nolint:err113
	}
	attachList := vpcapi.VPCAttachmentList{}
	if err := kube.List(ctx, &attachList, kclient.MatchingLabels{
		vpcapi.LabelSubnet: subnetName,
		vpcapi.LabelVPC:    vpcName,
	}); err != nil {
		return servers, fmt.Errorf("listing attachments to the target server vpc/subnet: %w", err)
	}
	for _, attach := range attachList.Items {
		conn := &wiringapi.Connection{}
		if err := kube.Get(ctx, kclient.ObjectKey{
			Namespace: kmetav1.NamespaceDefault,
			Name:      attach.Spec.Connection,
		}, conn); err != nil {
			return servers, fmt.Errorf("getting connection %s for attachment %s: %w", attach.Spec.Connection, attach.Name, err)
		}
		var ifName string
		if conn.Spec.Unbundled != nil {
			ifName = fmt.Sprintf("%s.%d", conn.Spec.Unbundled.Link.Server.LocalPortName(), subnet.VLAN)
		} else {
			ifName = fmt.Sprintf("bond0.%d", subnet.VLAN)
		}

		_, serverNames, _, _, err := conn.Spec.Endpoints()
		if err != nil {
			return servers, fmt.Errorf("getting endpoints for connection %s: %w", conn.Name, err)
		} else if len(serverNames) != 1 {
			return servers, fmt.Errorf("expected 1 server for attachment %s, found %d", attach.Name, len(serverNames)) //nolint:err113
		}

		servers = append(servers, ServerWithInterface{
			Name:      serverNames[0],
			Interface: ifName,
		})
	}

	return servers, nil
}

type MultiHomedServer struct {
	Server      *wiringapi.Server
	Connections []*wiringapi.Connection
	SwitchConns map[string][]*wiringapi.Connection
}

// find maxNum (or all of them, if 0) multihomed unbundled servers, i.e. servers with
// two or more unbundled connections to different switches
func findUnbundledMHServers(ctx context.Context, kube kclient.Client, maxNum int) ([]MultiHomedServer, error) {
	serverList := wiringapi.ServerList{}
	mhServers := []MultiHomedServer{}
	if err := kube.List(ctx, &serverList); err != nil {
		return mhServers, fmt.Errorf("listing servers: %w", err)
	}
	for i, server := range serverList.Items {
		if maxNum > 0 && len(mhServers) >= maxNum {
			break
		}
		connList := &wiringapi.ConnectionList{}
		if err := kube.List(ctx, connList, kclient.MatchingLabels{
			wiringapi.LabelConnectionType:          wiringapi.ConnectionTypeUnbundled,
			wiringapi.ListLabelServer(server.Name): wiringapi.ListLabelValue,
		}); err != nil {
			return mhServers, fmt.Errorf("listing connections: %w", err)
		}
		if len(connList.Items) < 2 {
			continue
		}
		switches := map[string][]*wiringapi.Connection{}
		for _, conn := range connList.Items {
			if conn.Spec.Unbundled != nil {
				devName := conn.Spec.Unbundled.Link.Switch.DeviceName()
				switches[devName] = append(switches[devName], &conn)
			}
		}
		if len(switches) >= 2 {
			mhs := MultiHomedServer{
				Server:      &serverList.Items[i],
				Connections: make([]*wiringapi.Connection, len(connList.Items)),
				SwitchConns: switches,
			}
			for j, conn := range connList.Items {
				mhs.Connections[j] = &conn
			}
			mhServers = append(mhServers, mhs)
		}
	}

	return mhServers, nil
}

// vpcSubnetAllocator provides sequential VLAN and /24 subnet allocation from namespace objects.
// Call stop() when done (typically via defer alloc.stop()).
type vpcSubnetAllocator struct {
	nextVLAN   func() (uint16, bool)
	stopVLAN   func()
	nextPrefix func() (netip.Prefix, bool)
	stopPrefix func()
}

// newVPCSubnetAllocator initializes iterators over VLANs and /24 subnets from the named
// VLAN and IPv4 namespaces. Caller must call stop() when done.
func newVPCSubnetAllocator(ctx context.Context, kube kclient.Client, vlanNamespace, ipv4Namespace string) (*vpcSubnetAllocator, error) {
	vlanNS := &wiringapi.VLANNamespace{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: vlanNamespace, Namespace: kmetav1.NamespaceDefault}, vlanNS); err != nil {
		return nil, fmt.Errorf("getting VLAN namespace %s: %w", vlanNamespace, err)
	}
	nextVLAN, stopVLAN := iter.Pull(VLANsFrom(vlanNS.Spec.Ranges...))

	ipNS := &vpcapi.IPv4Namespace{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: ipv4Namespace, Namespace: kmetav1.NamespaceDefault}, ipNS); err != nil {
		stopVLAN()

		return nil, fmt.Errorf("getting IPv4 namespace %s: %w", ipv4Namespace, err)
	}
	prefixes := make([]netip.Prefix, 0, len(ipNS.Spec.Subnets))
	for _, p := range ipNS.Spec.Subnets {
		parsed, err := netip.ParsePrefix(p)
		if err != nil {
			stopVLAN()

			return nil, fmt.Errorf("parsing IPv4 namespace prefix %q: %w", p, err)
		}
		prefixes = append(prefixes, parsed)
	}
	nextPrefix, stopPrefix := iter.Pull(SubPrefixesFrom(24, prefixes...))

	return &vpcSubnetAllocator{
		nextVLAN:   nextVLAN,
		stopVLAN:   stopVLAN,
		nextPrefix: nextPrefix,
		stopPrefix: stopPrefix,
	}, nil
}

func (a *vpcSubnetAllocator) stop() {
	a.stopVLAN()
	a.stopPrefix()
}

func (a *vpcSubnetAllocator) allocVLAN() (uint16, error) {
	v, ok := a.nextVLAN()
	if !ok {
		return 0, fmt.Errorf("no more VLANs available") //nolint:err113
	}

	return v, nil
}

func (a *vpcSubnetAllocator) allocSubnet() (netip.Prefix, error) {
	p, ok := a.nextPrefix()
	if !ok {
		return p, fmt.Errorf("no more subnets available") //nolint:err113
	}

	return p, nil
}

// makeVPCAttachment creates a VPCAttachment with the standard {conn}--{vpc}--{subnet} naming.
func makeVPCAttachment(connName, vpcName, subnetName string) *vpcapi.VPCAttachment {
	return &vpcapi.VPCAttachment{
		Name:      fmt.Sprintf("%s--%s--%s", connName, vpcName, subnetName),
		Namespace: kmetav1.NamespaceDefault,
		Spec: vpcapi.VPCAttachmentSpec{
			Connection: connName,
			Subnet:     fmt.Sprintf("%s/%s", vpcName, subnetName),
		},
	}
}

// gatewayPeeringSpec peers two VPCs through the gateway group.
func gatewayPeeringSpec(vpc1, vpc2 *vpcapi.VPC) (peeringSpecs, error) {
	specs := emptyPeeringSpecs()
	err := appendGwPeeringSpec(specs.Gateway, vpc1, vpc2, nil)

	return specs, err
}

// listGatewayPods lists the pods of the gateway, the gateway controller labels them with the daemonset name.
func listGatewayPods(ctx context.Context, kube kclient.Reader, gwName string) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := kube.List(ctx, pods, kclient.InNamespace(comp.FabNamespace), kclient.MatchingLabels{gwPodNameLabel: gwapi.DaemonSetName(gwName)}); err != nil {
		return nil, fmt.Errorf("listing pods of gateway %s: %w", gwName, err)
	}

	return pods.Items, nil
}

func podReady(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && slices.ContainsFunc(pod.Status.Conditions, func(cond corev1.PodCondition) bool {
		return cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue
	})
}

// checkGatewayTraffic waits for the datapath after a gateway change and runs a short connectivity check.
func (testCtx *VPCPeeringTestCtx) checkGatewayTraffic(ctx context.Context, matrix *ConnectivityMatrix, tcOpts TestConnectivityOpts) error {
	// Give the gateway time to react
	slog.Info("Waiting a few seconds for gateway to react...")
	time.Sleep(5 * time.Second)
	if err := WaitReady(ctx, testCtx.kube, testCtx.wrOpts); err != nil {
		return fmt.Errorf("waiting for ready: %w", err)
	}
	if err := testCtx.waitForDatapathConverged(ctx, tcOpts, matrix, defaultDatapathConvergeTimeout, 1); err != nil {
		return fmt.Errorf("datapath convergence: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, tcOpts, matrix); err != nil {
		return fmt.Errorf("testing connectivity: %w", err)
	}

	return nil
}
