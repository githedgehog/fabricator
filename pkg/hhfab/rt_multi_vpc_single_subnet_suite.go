// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	gwapi "go.githedgehog.com/fabric/api/gateway/v1alpha1"
	gwintapi "go.githedgehog.com/fabric/api/gwint/v1alpha1"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	"go.githedgehog.com/fabricator/pkg/util/sshutil"
)

func makeMultiVPCSingleSubnetSuite() *JUnitTestSuite {
	suite := &JUnitTestSuite{
		Name: "Multi-VPC Single-Subnet Suite",
	}
	suite.TestCases = []JUnitTestCase{
		{
			Name: "Starter Test",
			F:    vpcPeeringsStarterTest,
			SkipFlags: SkipFlags{
				NoBGPExternals: true,
				SubInterfaces:  true,
				NoServers:      true,
				SonicVS:        true,
			},
		},
		{
			Name: "Only Externals",
			F:    vpcPeeringsOnlyExternalsTest,
			SkipFlags: SkipFlags{
				NoBGPExternals: true,
				SubInterfaces:  true,
				NoServers:      true,
				SonicVS:        true,
			},
		},
		{
			Name: "Full Mesh All Externals",
			F:    vpcPeeringsFullMeshAllExternalsTest,
			SkipFlags: SkipFlags{
				SubInterfaces: true,
				NoServers:     true,
			},
		},
		{
			Name: "Full Loop All Externals",
			F:    vpcPeeringsFullLoopAllExternalsTest,
			SkipFlags: SkipFlags{
				SubInterfaces: true,
				NoServers:     true,
				SonicVS:       true,
			},
		},
		{
			Name: "Sergei's Special Test",
			F:    vpcPeeringsSergeisSpecialTest,
			SkipFlags: SkipFlags{
				NoBGPExternals: true,
				SubInterfaces:  true,
				NoServers:      true,
			},
		},
		{
			Name: "Gateway Peering",
			F:    gatewayPeeringTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Gateway Peering Counters",
			F:    gatewayPeeringCountersTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Gateway Peering Expose Not",
			F:    gatewayPeeringExposeNotTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Gateway Peering Expose Not Unused",
			F:    gatewayPeeringExposeNotUnusedTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Gateway Failover",
			F:    gatewayFailoverTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Gateway Peering Loop",
			F:    gatewayPeeringLoopTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Mixed VPC and Gateway Peering Loop",
			F:    gatewayMixedPeeringLoopTest,
			SkipFlags: SkipFlags{
				NoGateway: true,
				NoServers: true,
			},
		},
		{
			Name: "Mixed Gateway and Fabric External Peering",
			F:    mixedGatewayAndFabricExternals,
			SkipFlags: SkipFlags{
				NoBGPExternals: true,
				NoGateway:      true,
				NoServers:      true,
				SonicVS:        true,
				CumulusVX:      true,
			},
		},
		{
			Name: "Static External Peering",
			F:    staticExternalPeeringTest,
			SkipFlags: SkipFlags{
				NoStaticExternals: true,
				SubInterfaces:     true,
				NoServers:         true,
			},
		},
	}

	suite.Tests = len(suite.TestCases)

	return suite
}

// The starter test is presumably an arbitrary point in the space of possible VPC peering configurations.
// It was presumably chosen because going from this to a full mesh configuration could trigger
// the gNMI bug. Note that in order to reproduce it one should disable the forced cleanup between
// tests.
func vpcPeeringsStarterTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	// 1+2 1+3 3+5 2+4 4+6 5+6 6+7 7+8 8+9  5~default--5835:s=subnet-01 6~default--5835:s=subnet-01  1~default--5835:s=subnet-01  2~default--5835:s=subnet-01  9~default--5835:s=subnet-01  7~default--5835:s=subnet-01
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 9 {
		return true, nil, errNotEnoughVPCs
	}

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 9)
	appendVpcPeeringSpec(vpcPeerings, 1, 2, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 1, 3, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 3, 5, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 2, 4, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 4, 6, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 5, 6, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 6, 7, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 7, 8, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 8, 9, []string{}, []string{})

	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 6)
	appendExtPeeringSpec(externalPeerings, 5, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	appendExtPeeringSpec(externalPeerings, 6, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	appendExtPeeringSpec(externalPeerings, 1, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	appendExtPeeringSpec(externalPeerings, 2, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	appendExtPeeringSpec(externalPeerings, 9, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	appendExtPeeringSpec(externalPeerings, 7, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
		return false, nil, fmt.Errorf("setting up peerings: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, err
	}

	return false, nil, nil
}

// Test connectivity between all VPCs in a full mesh configuration, including all externals
// Then, remove one external peering and test connectivity again.
func vpcPeeringsFullMeshAllExternalsTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 15)
	if err := populateFullMeshVpcPeerings(ctx, testCtx.kube, vpcPeerings); err != nil {
		return false, nil, fmt.Errorf("populating full mesh VPC peerings: %w", err)
	}

	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 6)
	if err := populateAllExternalVpcPeerings(ctx, testCtx.kube, externalPeerings); err != nil {
		return false, nil, fmt.Errorf("populating all external VPC peerings: %w", err)
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
		return false, nil, fmt.Errorf("setting up peerings: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, err
	}

	// bonus: remove one external to make sure we do not leak access to it, test again
	if len(externalPeerings) < 2 {
		slog.Warn("Not enough external peerings to remove one and check for leaks, skipping next step")
	} else {
		slog.Debug("Removing one external peering...")
		for key := range externalPeerings {
			delete(externalPeerings, key)

			break
		}
		if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
			return false, nil, fmt.Errorf("setting up peerings: %w", err)
		}
		if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
			return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
		}
		if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
			return false, nil, err
		}
	}

	return false, nil, nil
}

// Test connectivity between all VPCs with no peering except of the external ones.
func vpcPeeringsOnlyExternalsTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 6)
	if err := populateAllExternalVpcPeerings(ctx, testCtx.kube, externalPeerings); err != nil {
		return false, nil, fmt.Errorf("populating all external VPC peerings: %w", err)
	}
	if len(externalPeerings) == 0 {
		slog.Info("No external peerings found, skipping test")

		return true, nil, errNoExternals
	}
	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
		return false, nil, fmt.Errorf("setting up peerings: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, err
	}

	return false, nil, nil
}

// Test connectivity between all VPCs in a full loop configuration, including all externals.
func vpcPeeringsFullLoopAllExternalsTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 6)
	if err := populateFullLoopVpcPeerings(ctx, testCtx.kube, vpcPeerings); err != nil {
		return false, nil, fmt.Errorf("populating full loop VPC peerings: %w", err)
	}
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 6)
	if err := populateAllExternalVpcPeerings(ctx, testCtx.kube, externalPeerings); err != nil {
		return false, nil, fmt.Errorf("populating all external VPC peerings: %w", err)
	}
	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
		return false, nil, fmt.Errorf("setting up peerings: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, err
	}

	return false, nil, nil
}

// Arbitrary configuration which again was shown to occasionally trigger the gNMI bug.
func vpcPeeringsSergeisSpecialTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	// 1+2 2+3 2+4 6+5 1~default--5835:s=subnet-01
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 6 {
		return true, nil, errNotEnoughVPCs
	}

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 4)
	appendVpcPeeringSpec(vpcPeerings, 1, 2, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 2, 3, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 2, 4, []string{}, []string{})
	appendVpcPeeringSpec(vpcPeerings, 6, 5, []string{}, []string{})
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 6)
	appendExtPeeringSpec(externalPeerings, 1, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, nil, true); err != nil {
		return false, nil, fmt.Errorf("setting up peerings: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, err
	}

	return false, nil, nil
}

// Test basic gateway peering connectivity between two VPCs.
// Creates a gateway peering between the first two VPCs found, exposing all subnets
// from each VPC, then tests connectivity to ensure traffic flows through the gateway.
func gatewayPeeringTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 2 {
		return true, nil, fmt.Errorf("not enough VPCs for gateway peering test") //nolint:err113
	}

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, 1)

	vpc1 := &vpcs.Items[0]
	vpc2 := &vpcs.Items[1]

	// Use all subnets from both VPCs by passing empty subnet lists
	if err := appendGwPeeringSpec(gwPeerings, vpc1, vpc2, nil); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peerings: %w", err)
	}

	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}

	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing gateway peering connectivity: %w", err)
	}

	return false, nil, nil
}

// Test that the gateway counts the traffic of a peering. A known number of pings of a known
// size must show up exactly in the peering and VPC counters of the GatewayAgent status,
// summed over all gateways since requests and replies may cross different ones. Pings that
// expire on the gateway must be counted as drops and not as forwarded traffic.
func gatewayPeeringCountersTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	const (
		pings       = 50
		pingPayload = 1000
		// the dataplane counts the inner frame: payload, ICMP 8, IPv4 20 and Ethernet 14 octets
		pingFrame = pingPayload + 42
		// TTL 2 is used up by the source leaf and the gateway, so the gateway drops the pings
		expiring     = 20
		settle       = 20 * time.Second // longer than the 15 s status refresh
		quietReads   = 3                // 60 s without change, counts were seen arriving 50 s late
		pollInterval = 5 * time.Second
		waitTimeout  = 2 * time.Minute
		// covers the iperf traffic of the connectivity check settling, plus the quiet reads
		baselineTimeout = 4 * time.Minute
	)

	skipped, reverts, err := testCtx.runNATTest(ctx, matrix, natTestSpec{
		Name:      "gateway peering counters",
		BuildSpec: gatewayPeeringSpec,
	})
	if skipped || err != nil {
		return skipped, reverts, err
	}

	vpc1, vpc2, err := firstTwoVPCs(ctx, testCtx.kube)
	if err != nil {
		return false, nil, fmt.Errorf("gateway peering counters: %w", err)
	}

	var src, dst *ServerEndpoint
	for _, ep := range matrix.AllEndpoints {
		if ep.Server == nil || ep.Server.HostBGP {
			continue
		}
		if src == nil && ep.Server.VPC == vpc1.Name {
			src = ep.Server
		}
		if dst == nil && ep.Server.VPC == vpc2.Name {
			dst = ep.Server
		}
	}
	if src == nil || dst == nil {
		return true, nil, fmt.Errorf("no server to ping from %s to %s", vpc1.Name, vpc2.Name) //nolint:err113
	}
	srcSSH, err := testCtx.getSSH(ctx, src.Name)
	if err != nil {
		return false, nil, fmt.Errorf("getting ssh config for %s: %w", src.Name, err)
	}

	// counters summed over all gateways, keyed by "peering <src>-><dst>" and "vpc <name>"
	type pbd struct{ P, B, D uint64 }
	fwd, rev := vpc1.Name+"->"+vpc2.Name, vpc2.Name+"->"+vpc1.Name
	// also returns when each gateway last collected its counters from the dataplane
	read := func() (map[string]pbd, map[string]time.Time, error) {
		gwags := &gwintapi.GatewayAgentList{}
		if err := testCtx.kube.List(ctx, gwags); err != nil {
			return nil, nil, fmt.Errorf("listing gateway agents: %w", err)
		}
		sum, collected := map[string]pbd{}, map[string]time.Time{}
		for _, ag := range gwags.Items {
			collected[ag.Name] = ag.Status.State.LastCollectedTime.Time
			// the peerings map is absent until the first traffic, a missing entry reads as zero
			for _, key := range []string{fwd, rev} {
				s, v := ag.Status.State.Peerings[key], sum["peering "+key]
				sum["peering "+key] = pbd{v.P + s.Packets, v.B + s.Bytes, v.D + s.Drops}
			}
			for _, key := range []string{vpc1.Name, vpc2.Name} {
				s, v := ag.Status.State.VPCs[key], sum["vpc "+key]
				sum["vpc "+key] = pbd{v.P + s.Packets, v.B + s.Bytes, v.D + s.Drops}
			}
		}
		slog.Debug("Gateway counters", "counters", sum, "collected", collected)

		return sum, collected, nil
	}
	sleep := func(d time.Duration) error {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for gateway counters: %w", ctx.Err())
		case <-time.After(d):
			return nil
		}
	}
	// Waits until the counters grew by exactly want since base, on a collection from every
	// gateway made after the traffic ended, and still on the next collection from every
	// gateway, so a gateway yet to report cannot hide extra counts. They only grow, so
	// overshooting fails right away. Called right after the traffic ends, and compares
	// collection times with each other only, as they come from the gateway clocks.
	waitFor := func(step string, base, want map[string]pbd) error {
		_, ended, err := read()
		if err != nil {
			return err
		}
		var got map[string]pbd
		// when every gateway collected the first matching read
		var matched map[string]time.Time
		for deadline := time.Now().Add(waitTimeout); time.Now().Before(deadline); {
			if err := sleep(pollInterval); err != nil {
				return err
			}
			now, collected, err := read()
			if err != nil {
				return err
			}
			got = map[string]pbd{}
			over := false
			for key, b := range base {
				n, w := now[key], want[key]
				got[key] = pbd{n.P - b.P, n.B - b.B, n.D - b.D}
				over = over || got[key].P > w.P || got[key].B > w.B || got[key].D > w.D
			}
			if over {
				break
			}
			fresh, again := true, matched != nil
			for gw, at := range collected {
				fresh = fresh && at.After(ended[gw])
				again = again && at.After(matched[gw])
			}
			switch {
			case !fresh || !maps.Equal(got, want):
				matched = nil
			case matched == nil:
				matched = collected
			case again:
				slog.Info("Gateway counters match", "step", step, "delta", got)

				return nil
			}
		}

		return fmt.Errorf("%s: gateway counters grew by %v, expected %v", step, got, want) //nolint:err113
	}

	// The dataplane keeps adding the traffic of the connectivity check above to the counters
	// for tens of seconds after it stops. Take the baseline once the counters stayed the same
	// over enough reads, each from a new collection on every gateway, since two reads of the
	// same collection are equal whether the counters settled or not.
	base, collected, err := read()
	if err != nil {
		return false, nil, err
	}
	for quiet, deadline := 0, time.Now().Add(baselineTimeout); quiet < quietReads; {
		if time.Now().After(deadline) {
			return false, nil, fmt.Errorf("gateway counters not settled after %s: %v", baselineTimeout, base) //nolint:err113
		}
		if err := sleep(settle); err != nil {
			return false, nil, err
		}
		next, nextCollected, err := read()
		if err != nil {
			return false, nil, err
		}
		fresh := true
		for gw, at := range nextCollected {
			fresh = fresh && at.After(collected[gw])
		}
		switch {
		case !maps.Equal(base, next):
			quiet = 0
		case fresh:
			quiet++
		}
		base, collected = next, nextCollected
	}

	// no retries: rerunning a ping that was cut short would send more packets than expected
	cmd := fmt.Sprintf("ping -c %d -s %d -i 0.2 -W 1 %s", pings, pingPayload, dst.IP)
	slog.Info("Sending pings through the gateway peering", "from", src.Name, "to", dst.Name, "cmd", cmd)
	out, stderr, err := srcSSH.Run(ctx, cmd)
	if err != nil {
		return false, nil, fmt.Errorf("pinging %s from %s, all pings must get a reply: %w: %s %s", dst.Name, src.Name, err, out, stderr)
	}
	if !strings.Contains(out, fmt.Sprintf("%d packets transmitted, %d received,", pings, pings)) {
		return false, nil, fmt.Errorf("pinging %s from %s, all pings must get a reply: %s", dst.Name, src.Name, out) //nolint:err113
	}
	want := map[string]pbd{
		"peering " + fwd:   {P: pings, B: pings * pingFrame},
		"peering " + rev:   {P: pings, B: pings * pingFrame},
		"vpc " + vpc1.Name: {P: pings, B: pings * pingFrame},
		"vpc " + vpc2.Name: {P: pings, B: pings * pingFrame},
	}
	if err := waitFor("forwarded pings", base, want); err != nil {
		return false, nil, err
	}

	if base, _, err = read(); err != nil {
		return false, nil, err
	}
	cmd = fmt.Sprintf("ping -c %d -t 2 -i 0.2 -W 1 %s", expiring, dst.IP)
	slog.Info("Sending pings that expire on the gateway", "from", src.Name, "to", dst.Name, "cmd", cmd)
	out, stderr, err = srcSSH.Run(ctx, cmd)
	// ping exits with 1 when no reply comes back
	if status, ok := sshutil.ExitStatus(err); err != nil && (!ok || status != 1) {
		return false, nil, fmt.Errorf("pinging %s from %s with TTL 2: %w: %s %s", dst.Name, src.Name, err, out, stderr)
	}
	if err == nil || !strings.Contains(out, fmt.Sprintf("%d packets transmitted, 0 received", expiring)) {
		return false, nil, fmt.Errorf("pinging %s from %s with TTL 2, no ping must get a reply: %s", dst.Name, src.Name, out) //nolint:err113
	}
	want = map[string]pbd{
		"peering " + fwd:   {D: expiring},
		"peering " + rev:   {},
		"vpc " + vpc1.Name: {D: expiring},
		"vpc " + vpc2.Name: {},
	}
	if err := waitFor("expired pings", base, want); err != nil {
		return false, nil, err
	}

	return false, nil, nil
}

// Test gateway peering between two VPCs with one server's address excluded by an expose
// `Not`. The gateway subtracts the excluded range from the exposed prefixes, so that server
// is unreachable in both directions across the peering and every other pair stays up.
func gatewayPeeringExposeNotTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 2 {
		return true, nil, fmt.Errorf("not enough VPCs for gateway peering expose-not test: %w", errNotEnoughVPCs)
	}

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, 1)

	vpc1 := &vpcs.Items[0]
	vpc2 := &vpcs.Items[1]

	// Exclude the first discovered IPv4 server attachment in vpc2 as a /32.
	excluded := ""
	var excludedServer string
	for _, ep := range matrix.AllEndpoints {
		if ep.Server == nil || ep.Server.VPC != vpc2.Name {
			continue
		}
		addr := ep.Server.IP.Unmap()
		if !addr.Is4() {
			continue
		}
		excluded = addr.String() + "/32"
		excludedServer = ep.Server.Name

		break
	}
	if excluded == "" {
		return true, nil, fmt.Errorf("no IPv4 server attachment discovered in VPC %s to exclude", vpc2.Name) //nolint:err113
	}
	slog.Info("Excluding server address from gateway peering expose", "server", excludedServer, "vpc", vpc2.Name, "not", excluded)

	if err := appendGwPeeringSpec(gwPeerings, vpc1, vpc2, &GwPeeringOptions{
		VPC2NotCIDRs: []string{excluded},
	}); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peerings: %w", err)
	}

	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}

	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing gateway peering connectivity with excluded %s: %w", excluded, err)
	}

	return false, nil, nil
}

// Test gateway peering between two VPCs with a `Not` for a /32 no endpoint uses, so every
// pair stays reachable. Subtracting a /32 fragments the exposed /24 into pieces that no
// longer include the /24 itself; if that took the whole subnet down,
// gatewayPeeringExposeNotTest could not tell it apart from the excluded host being denied,
// having no other endpoint left in that VPC to probe.
func gatewayPeeringExposeNotUnusedTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 2 {
		return true, nil, fmt.Errorf("not enough VPCs for gateway peering expose-not-unused test: %w", errNotEnoughVPCs)
	}

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, 1)

	vpc1 := &vpcs.Items[0]
	vpc2 := &vpcs.Items[1]

	if len(vpc2.Spec.Subnets) == 0 {
		return true, nil, fmt.Errorf("VPC %s has no subnets to derive an unused address from", vpc2.Name) //nolint:err113
	}
	subnetNames := make([]string, 0, len(vpc2.Spec.Subnets))
	for name := range vpc2.Spec.Subnets {
		subnetNames = append(subnetNames, name)
	}
	slices.Sort(subnetNames)
	cidr := vpc2.Spec.Subnets[subnetNames[0]].Subnet

	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return false, nil, fmt.Errorf("parsing subnet %s of VPC %s: %w", cidr, vpc2.Name, err)
	}

	usedIPs := make(map[netip.Addr]bool, len(matrix.AllEndpoints))
	for _, ep := range matrix.AllEndpoints {
		if ep.Server == nil {
			continue
		}
		addr := ep.Server.IP.Unmap()
		if !addr.Is4() {
			continue
		}
		usedIPs[addr] = true
	}

	unused, err := pickUnusedHostAddress(prefix, usedIPs)
	if err != nil {
		return false, nil, fmt.Errorf("picking an unused address in subnet %s of VPC %s: %w", prefix, vpc2.Name, err)
	}
	excluded := unused.String() + "/32"
	slog.Info("Excluding an unused address from gateway peering expose", "vpc", vpc2.Name, "subnet", prefix, "not", excluded)

	if err := appendGwPeeringSpec(gwPeerings, vpc1, vpc2, &GwPeeringOptions{
		VPC2NotCIDRs: []string{excluded},
	}); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peerings: %w", err)
	}

	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}

	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing gateway peering connectivity with unused exclusion %s: %w", excluded, err)
	}

	return false, nil, nil
}

// Test gateway peering in a loop configuration where each VPC peers with the next one.
// VPC1↔VPC2↔VPC3↔...↔VPCn↔VPC1. Test connectivity in a complete loop.
func gatewayPeeringLoopTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 3 {
		return true, nil, fmt.Errorf("not enough VPCs for gateway peering loop test (need at least 3)") //nolint:err113
	}

	// Sort VPCs by name to ensure proper loop order
	slices.SortFunc(vpcs.Items, func(a, b vpcapi.VPC) int {
		return strings.Compare(a.Name, b.Name)
	})

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, len(vpcs.Items))

	// Create loop: VPC0↔VPC1↔VPC2↔...↔VPCn-1↔VPC0
	for i := range len(vpcs.Items) {
		vpc1 := &vpcs.Items[i]
		vpc2 := &vpcs.Items[(i+1)%len(vpcs.Items)] // wrap around to create loop

		// Use all subnets from both VPCs by passing empty subnet lists
		if err := appendGwPeeringSpec(gwPeerings, vpc1, vpc2, nil); err != nil {
			return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
		}
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up gateway loop peerings: %w", err)
	}

	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}

	// Wait for EVPN Type-5 routes to be installed in leaf switch RIBs before
	// running connectivity tests. WaitReady only confirms frr-reload.py exited;
	// the ZEBRA CPI blast + BGP UPDATE propagation to leaves takes 26-38s more.
	// Pinging before leaves have the routes causes intermittent failures.
	for i, vpc := range vpcs.Items {
		prevVPC := vpcs.Items[(i-1+len(vpcs.Items))%len(vpcs.Items)]
		nextVPC := vpcs.Items[(i+1)%len(vpcs.Items)]

		var peerRoutes []string
		for _, s := range prevVPC.Spec.Subnets {
			peerRoutes = append(peerRoutes, s.Subnet)
		}
		for _, s := range nextVPC.Spec.Subnets {
			peerRoutes = append(peerRoutes, s.Subnet)
		}

		leavesForVPC, err := getSwitchesForVPC(ctx, testCtx.kube, vpc.Name)
		if err != nil {
			return false, nil, fmt.Errorf("getting switches for vpc %s: %w", vpc.Name, err)
		}

		if len(leavesForVPC) == 0 || len(peerRoutes) == 0 {
			continue
		}

		vrfVPC := vpc.Name
		if vpc.Spec.Mode == vpcapi.VPCModeL3Flat {
			vrfVPC = ""
		}

		slog.Info("Waiting for gateway routes on leaves", "vpc", vpc.Name, "leaves", leavesForVPC, "routes", peerRoutes, "vrfVPC", vrfVPC)
		if err := testCtx.waitForRoutesInSwitches(ctx, leavesForVPC, peerRoutes,
			vrfVPC); err != nil {
			return false, nil, fmt.Errorf("waiting for gateway routes in vpc %s: %w", vpc.Name, err)
		}
	}

	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing gateway loop connectivity: %w", err)
	}

	return false, nil, nil
}

// Test combining VPC peering and gateway peering in an alternating loop configuration.
// Create alternating VPC and gateway peerings to form a complete loop through all VPCs.
func gatewayMixedPeeringLoopTest(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 4 {
		return true, nil, fmt.Errorf("not enough VPCs for mixed peering loop test (need at least 4)") //nolint:err113
	}

	// Sort VPCs by name to ensure consistent ordering
	slices.SortFunc(vpcs.Items, func(a, b vpcapi.VPC) int {
		return strings.Compare(a.Name, b.Name)
	})

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, 0)

	// Create alternating VPC and Gateway peerings to form a complete loop
	for i := range len(vpcs.Items) {
		vpc1 := &vpcs.Items[i]
		vpc2 := &vpcs.Items[(i+1)%len(vpcs.Items)] // wrap around to create loop

		if i%2 == 0 {
			// Even-indexed connections use VPC peering
			appendVpcPeeringSpecByName(vpcPeerings, vpc1.Name, vpc2.Name, []string{}, []string{})
		} else {
			// Odd-indexed connections use Gateway peering
			// Use all subnets from both VPCs by passing empty subnet lists
			if err := appendGwPeeringSpec(gwPeerings, vpc1, vpc2, nil); err != nil {
				return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
			}
		}
	}

	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up mixed peering loop: %w", err)
	}

	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}

	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing mixed peering loop connectivity: %w", err)
	}

	return false, nil, nil
}

// Test combining external peering via fabric and via gateway.
func mixedGatewayAndFabricExternals(ctx context.Context, testCtx *VPCPeeringTestCtx, matrix *ConnectivityMatrix) (bool, []RevertFunc, error) {
	vpcs := &vpcapi.VPCList{}
	if err := testCtx.kube.List(ctx, vpcs); err != nil {
		return false, nil, fmt.Errorf("listing VPCs: %w", err)
	}
	if len(vpcs.Items) < 4 {
		return true, nil, fmt.Errorf("need at least 4 VPCs: %w", errNotEnoughVPCs)
	}

	// Sort VPCs by name to ensure consistent ordering
	slices.SortFunc(vpcs.Items, func(a, b vpcapi.VPC) int {
		return strings.Compare(a.Name, b.Name)
	})

	vpcPeerings := make(map[string]*vpcapi.VPCPeeringSpec, 0)
	externalPeerings := make(map[string]*vpcapi.ExternalPeeringSpec, 0)
	gwPeerings := make(map[string]*gwapi.PeeringSpec, 0)

	// Create alternating VPC and Gateway peerings to form a complete loop
	for i, vpc := range vpcs.Items {
		if i%2 == 0 {
			// Even-indexed connections use fabric peering
			appendExtPeeringSpecByName(externalPeerings, vpc.Name, testCtx.extName, []string{"subnet-01"}, AllZeroPrefix)
		} else {
			// Odd-indexed connections use Gateway peering
			appendGwExtPeeringSpec(gwPeerings, &vpc, nil, testCtx.extName)
		}
	}

	slog.Debug("Creating external peering via the fabric (even VPCs) and via gateway (odd VPCs)")
	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up mixed peering loop: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing mixed peering loop connectivity: %w", err)
	}

	// now peer some VPCs to make sure we are not blocking traffic via the filters
	slog.Debug("Creating VPC peering between some VPCs to verify connectivity is not affected by mixed external peerings")
	appendVpcPeeringSpecByName(vpcPeerings, vpcs.Items[0].Name, vpcs.Items[1].Name, []string{}, []string{})
	if err := appendGwPeeringSpec(gwPeerings, &vpcs.Items[2], &vpcs.Items[3], nil); err != nil {
		return false, nil, fmt.Errorf("setting up gateway peering: %w", err)
	}
	if err := DoSetupPeerings(ctx, testCtx.kube, vpcPeerings, externalPeerings, gwPeerings, true); err != nil {
		return false, nil, fmt.Errorf("setting up mixed peering loop: %w", err)
	}
	if err := matrix.Repopulate(ctx, testCtx.kube); err != nil {
		return false, nil, fmt.Errorf("refreshing matrix after peerings: %w", err)
	}
	if err := DoVLABTestConnectivityWithMatrix(ctx, testCtx.vlabCfg.WorkDir, testCtx.vlabCfg.CacheDir, testCtx.tcOpts, matrix); err != nil {
		return false, nil, fmt.Errorf("testing mixed peering loop connectivity: %w", err)
	}

	return false, nil, nil
}
