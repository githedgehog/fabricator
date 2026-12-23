// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"fmt"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.githedgehog.com/fabric/api/meta"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
	kmetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestVLANsFrom(t *testing.T) {
	for _, test := range []struct {
		name     string
		ranges   []meta.VLANRange
		expected []uint16
	}{
		{
			name: "empty",
		},
		{
			name: "one range",
			ranges: []meta.VLANRange{
				{From: 100, To: 105},
			},
			expected: []uint16{100, 101, 102, 103, 104, 105},
		},
		{
			name: "multiple ranges",
			ranges: []meta.VLANRange{
				{From: 100, To: 105},
				{From: 200, To: 202},
			},
			expected: []uint16{100, 101, 102, 103, 104, 105, 200, 201, 202},
		},
		{
			name: "invalid range",
			ranges: []meta.VLANRange{
				{From: 100, To: 99},
			},
		},
		{
			name: "single elem range",
			ranges: []meta.VLANRange{
				{From: 100, To: 100},
			},
			expected: []uint16{100},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := slices.Collect(VLANsFrom(test.ranges...))

			require.Equal(t, test.expected, got)
		})
	}
}

func TestAddrsFrom(t *testing.T) {
	for _, test := range []struct {
		name     string
		prefixes []netip.Prefix
		expected []netip.Prefix
	}{
		{
			name: "empty",
		},
		{
			name: "one addr prefix",
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/32"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/32"),
			},
		},
		{
			name: "one addr multi prefix",
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/32"),
				netip.MustParsePrefix("10.0.1.0/32"),
				netip.MustParsePrefix("10.0.1.2/32"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/32"),
				netip.MustParsePrefix("10.0.1.0/32"),
				netip.MustParsePrefix("10.0.1.2/32"),
			},
		},
		{
			name: "multi prefix",
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/30"),
				netip.MustParsePrefix("10.0.2.5/32"),
				netip.MustParsePrefix("10.0.1.100/31"),
				netip.MustParsePrefix("10.0.1.199/31"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/30"),
				netip.MustParsePrefix("10.0.0.1/30"),
				netip.MustParsePrefix("10.0.0.2/30"),
				netip.MustParsePrefix("10.0.0.3/30"),
				netip.MustParsePrefix("10.0.2.5/32"),
				netip.MustParsePrefix("10.0.1.100/31"),
				netip.MustParsePrefix("10.0.1.101/31"),
				netip.MustParsePrefix("10.0.1.198/31"),
				netip.MustParsePrefix("10.0.1.199/31"),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := slices.Collect(AddrsFrom(test.prefixes...))

			gotStr := mapSlice(prefixToString, got)
			expectedStr := mapSlice(prefixToString, test.expected)

			require.Equal(t, expectedStr, gotStr)
		})
	}
}

func TestSubPrefixesFrom(t *testing.T) {
	for _, test := range []struct {
		name     string
		bits     int
		prefixes []netip.Prefix
		expected []netip.Prefix
	}{
		{
			name: "no prefixes",
			bits: 24,
		},
		{
			name: "prefixes smaller than bits",
			bits: 24,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/25"),
				netip.MustParsePrefix("10.0.1.0/25"),
				netip.MustParsePrefix("10.0.2.0/25"),
			},
		},
		{
			name: "one prefix same len",
			bits: 24,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/24"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/24"),
			},
		},
		{
			name: "one prefix bigger len",
			bits: 24,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/21"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/24"),
				netip.MustParsePrefix("10.0.1.0/24"),
				netip.MustParsePrefix("10.0.2.0/24"),
				netip.MustParsePrefix("10.0.3.0/24"),
				netip.MustParsePrefix("10.0.4.0/24"),
				netip.MustParsePrefix("10.0.5.0/24"),
				netip.MustParsePrefix("10.0.6.0/24"),
				netip.MustParsePrefix("10.0.7.0/24"),
			},
		},
		{
			name: "one unmasked prefix bigger len",
			bits: 24,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.1.42/21"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.0/24"),
				netip.MustParsePrefix("10.0.1.0/24"),
				netip.MustParsePrefix("10.0.2.0/24"),
				netip.MustParsePrefix("10.0.3.0/24"),
				netip.MustParsePrefix("10.0.4.0/24"),
				netip.MustParsePrefix("10.0.5.0/24"),
				netip.MustParsePrefix("10.0.6.0/24"),
				netip.MustParsePrefix("10.0.7.0/24"),
			},
		},
		{
			name: "one prefix smaller bits",
			bits: 31,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/29"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/31"),
				netip.MustParsePrefix("10.0.0.98/31"),
				netip.MustParsePrefix("10.0.0.100/31"),
				netip.MustParsePrefix("10.0.0.102/31"),
			},
		},
		{
			name: "one prefix min bits",
			bits: 32,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/31"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/32"),
				netip.MustParsePrefix("10.0.0.97/32"),
			},
		},
		{
			name: "multiple prefix smaller bits",
			bits: 31,
			prefixes: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/29"),
				netip.MustParsePrefix("10.0.0.205/29"),
			},
			expected: []netip.Prefix{
				netip.MustParsePrefix("10.0.0.96/31"),
				netip.MustParsePrefix("10.0.0.98/31"),
				netip.MustParsePrefix("10.0.0.100/31"),
				netip.MustParsePrefix("10.0.0.102/31"),
				netip.MustParsePrefix("10.0.0.200/31"),
				netip.MustParsePrefix("10.0.0.202/31"),
				netip.MustParsePrefix("10.0.0.204/31"),
				netip.MustParsePrefix("10.0.0.206/31"),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := slices.Collect(SubPrefixesFrom(test.bits, test.prefixes...))

			gotStr := mapSlice(prefixToString, got)
			expectedStr := mapSlice(prefixToString, test.expected)

			require.Equal(t, expectedStr, gotStr)
		})
	}
}

func TestCollectN(t *testing.T) {
	for _, test := range []struct {
		name     string
		n        int
		seq      []int
		expected []int
	}{
		{
			name: "empty",
			n:    3,
		},
		{
			name:     "less than n",
			n:        5,
			seq:      []int{1, 2, 3},
			expected: []int{1, 2, 3},
		},
		{
			name:     "equal to n",
			n:        3,
			seq:      []int{1, 2, 3},
			expected: []int{1, 2, 3},
		},
		{
			name:     "more than n",
			n:        2,
			seq:      []int{1, 2, 3},
			expected: []int{1, 2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := CollectN(test.n, slices.Values(test.seq))

			require.Equal(t, test.expected, got)
		})
	}
}

func TestParsePingLostSeqs(t *testing.T) {
	// Fixtures are real `ping -i 0.5 -c N -W 1` stdout captured from CI job
	// https://github.com/githedgehog/fabricator/actions/runs/28009366936/job/82899549177
	// (h-gw-iso-l2vni-rt), pasted verbatim from the "Ping result" debug lines.

	// 5/5 clean.
	const allReceived = `PING 10.20.1.4 (10.20.1.4) 56(84) bytes of data.
64 bytes from 10.20.1.4: icmp_seq=1 ttl=62 time=0.253 ms
64 bytes from 10.20.1.4: icmp_seq=2 ttl=62 time=0.400 ms
64 bytes from 10.20.1.4: icmp_seq=3 ttl=62 time=0.487 ms
64 bytes from 10.20.1.4: icmp_seq=4 ttl=62 time=0.425 ms
64 bytes from 10.20.1.4: icmp_seq=5 ttl=62 time=0.478 ms
--- 10.20.1.4 ping statistics ---
5 packets transmitted, 5 received, 0% packet loss, time 2016ms
rtt min/avg/max/mdev = 0.253/0.408/0.487/0.084 ms
`

	// The actual flake: sent 5, rcvd 4, first reply is icmp_seq=2 (seq 1 dropped
	// during next-hop resolution / convergence tail).
	const firstLost = `PING 10.20.4.2 (10.20.4.2) 56(84) bytes of data.
64 bytes from 10.20.4.2: icmp_seq=2 ttl=61 time=0.611 ms
64 bytes from 10.20.4.2: icmp_seq=3 ttl=61 time=0.844 ms
64 bytes from 10.20.4.2: icmp_seq=4 ttl=61 time=0.885 ms
64 bytes from 10.20.4.2: icmp_seq=5 ttl=61 time=1.31 ms
--- 10.20.4.2 ping statistics ---
5 packets transmitted, 4 received, 20% packet loss, time 2010ms
rtt min/avg/max/mdev = 0.611/0.912/1.308/0.251 ms
`

	// 100% loss (no reply lines at all).
	const allLost = `PING 10.20.2.3 (10.20.2.3) 56(84) bytes of data.
--- 10.20.2.3 ping statistics ---
5 packets transmitted, 0 received, 100% packet loss, time 2014ms
`

	// Derived from the real reply format above, dropping a middle / last reply.
	const middleLost = `PING 10.20.1.4 (10.20.1.4) 56(84) bytes of data.
64 bytes from 10.20.1.4: icmp_seq=1 ttl=62 time=0.253 ms
64 bytes from 10.20.1.4: icmp_seq=2 ttl=62 time=0.400 ms
64 bytes from 10.20.1.4: icmp_seq=4 ttl=62 time=0.425 ms
64 bytes from 10.20.1.4: icmp_seq=5 ttl=62 time=0.478 ms
--- 10.20.1.4 ping statistics ---
5 packets transmitted, 4 received, 20% packet loss, time 2016ms
`

	const lastLost = `PING 10.20.1.4 (10.20.1.4) 56(84) bytes of data.
64 bytes from 10.20.1.4: icmp_seq=1 ttl=62 time=0.253 ms
64 bytes from 10.20.1.4: icmp_seq=2 ttl=62 time=0.400 ms
64 bytes from 10.20.1.4: icmp_seq=3 ttl=62 time=0.487 ms
64 bytes from 10.20.1.4: icmp_seq=4 ttl=62 time=0.425 ms
--- 10.20.1.4 ping statistics ---
5 packets transmitted, 4 received, 20% packet loss, time 2016ms
`

	// Format guard for the "bytes from" check: an ICMP error line carries
	// icmp_seq= but is not an echo reply, so that seq must still count as lost.
	// iputils format; not captured in the run above (no unreachables occurred).
	const icmpError = `PING 10.20.4.2 (10.20.4.2) 56(84) bytes of data.
64 bytes from 10.20.4.2: icmp_seq=1 ttl=61 time=0.5 ms
From 10.20.4.1 icmp_seq=2 Destination Host Unreachable
64 bytes from 10.20.4.2: icmp_seq=3 ttl=61 time=0.5 ms
--- 10.20.4.2 ping statistics ---
3 packets transmitted, 2 received, 33% packet loss, time 2010ms
`

	// Same first-packet loss but with -D reply timestamps ([unixtime] prefix, real
	// `ping -D` format from iputils 20240117); the prefix must not confuse parsing.
	const firstLostTimestamped = `PING 10.20.4.2 (10.20.4.2) 56(84) bytes of data.
[1782458023.423317] 64 bytes from 10.20.4.2: icmp_seq=2 ttl=61 time=0.611 ms
[1782458023.927269] 64 bytes from 10.20.4.2: icmp_seq=3 ttl=61 time=0.844 ms
[1782458024.431201] 64 bytes from 10.20.4.2: icmp_seq=4 ttl=61 time=0.885 ms
[1782458024.935112] 64 bytes from 10.20.4.2: icmp_seq=5 ttl=61 time=1.31 ms
--- 10.20.4.2 ping statistics ---
5 packets transmitted, 4 received, 20% packet loss, time 2010ms
rtt min/avg/max/mdev = 0.611/0.912/1.308/0.251 ms
`

	// Same loss with the -D -O pair the probe now runs: -O adds a line per
	// unanswered seq, which is neither a reply nor the summary.
	const middleLostReported = `PING 10.20.1.4 (10.20.1.4) 56(84) bytes of data.
[1782458023.423317] 64 bytes from 10.20.1.4: icmp_seq=1 ttl=62 time=0.253 ms
[1782458023.927269] 64 bytes from 10.20.1.4: icmp_seq=2 ttl=62 time=0.400 ms
[1782458024.935112] no answer yet for icmp_seq=3
[1782458024.935634] 64 bytes from 10.20.1.4: icmp_seq=4 ttl=62 time=0.425 ms
[1782458025.439488] 64 bytes from 10.20.1.4: icmp_seq=5 ttl=62 time=0.478 ms
--- 10.20.1.4 ping statistics ---
5 packets transmitted, 4 received, 20% packet loss, time 2016ms
`

	for _, test := range []struct {
		name     string
		stdout   string
		sent     int
		expected []int
	}{
		{name: "all received", stdout: allReceived, sent: 5},
		{name: "first lost (real flake)", stdout: firstLost, sent: 5, expected: []int{1}},
		{name: "first lost with -D timestamps", stdout: firstLostTimestamped, sent: 5, expected: []int{1}},
		{name: "middle lost with -D -O", stdout: middleLostReported, sent: 5, expected: []int{3}},
		{name: "middle lost", stdout: middleLost, sent: 5, expected: []int{3}},
		{name: "last lost", stdout: lastLost, sent: 5, expected: []int{5}},
		{name: "all lost", stdout: allLost, sent: 5, expected: []int{1, 2, 3, 4, 5}},
		{name: "icmp error line is not a reply", stdout: icmpError, sent: 3, expected: []int{2}},
		{name: "sent zero returns nil", stdout: allReceived, sent: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.expected, parsePingLostSeqs(test.stdout, test.sent))
		})
	}
}

func TestParsePingDuplicates(t *testing.T) {
	// Real `ping -i 0.5 -c 5 -W 1 -D -O` stdout from a scheduled Cumulus VX run,
	// pasted verbatim from its "Ping result" debug line: every reply but the last
	// arrived twice.
	const duplicated = `PING 10.0.2.3 (10.0.2.3) 56(84) bytes of data.
[1796799397.997713] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=63 time=1.32 ms
[1796799397.999452] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=62 time=1.86 ms (DUP!)
[1796799398.498177] 64 bytes from 10.0.2.3: icmp_seq=2 ttl=63 time=1.09 ms
[1796799398.498207] 64 bytes from 10.0.2.3: icmp_seq=2 ttl=62 time=1.09 ms (DUP!)
[1796799398.998597] 64 bytes from 10.0.2.3: icmp_seq=3 ttl=63 time=0.812 ms
[1796799398.998613] 64 bytes from 10.0.2.3: icmp_seq=3 ttl=62 time=0.812 ms (DUP!)
[1796799399.506614] 64 bytes from 10.0.2.3: icmp_seq=4 ttl=63 time=1.11 ms
[1796799399.506627] 64 bytes from 10.0.2.3: icmp_seq=4 ttl=62 time=1.11 ms (DUP!)
[1796799400.007109] 64 bytes from 10.0.2.3: icmp_seq=5 ttl=63 time=0.927 ms
--- 10.0.2.3 ping statistics ---
5 packets transmitted, 5 received, +4 duplicates, 0% packet loss, time 2010ms
rtt min/avg/max/mdev = 0.812/1.125/1.863/0.302 ms
`

	// Derived from the capture above: the same exchange without the duplicates.
	const clean = `PING 10.0.2.3 (10.0.2.3) 56(84) bytes of data.
[1796799397.997713] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=63 time=1.32 ms
[1796799398.498177] 64 bytes from 10.0.2.3: icmp_seq=2 ttl=63 time=1.09 ms
[1796799398.998597] 64 bytes from 10.0.2.3: icmp_seq=3 ttl=63 time=0.812 ms
[1796799399.506614] 64 bytes from 10.0.2.3: icmp_seq=4 ttl=63 time=1.11 ms
[1796799400.007109] 64 bytes from 10.0.2.3: icmp_seq=5 ttl=63 time=0.927 ms
--- 10.0.2.3 ping statistics ---
5 packets transmitted, 5 received, 0% packet loss, time 2010ms
rtt min/avg/max/mdev = 0.812/1.096/1.32/0.172 ms
`

	// Derived, loss and duplicates together: the duplicates field sits between received
	// and the loss percentage, and a seq duplicated twice is listed once.
	const lostAndDuplicated = `PING 10.0.2.3 (10.0.2.3) 56(84) bytes of data.
[1796799397.997713] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=63 time=1.32 ms
[1796799397.999452] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=62 time=1.86 ms (DUP!)
[1796799397.999460] 64 bytes from 10.0.2.3: icmp_seq=1 ttl=62 time=1.87 ms (DUP!)
[1796799398.998597] no answer yet for icmp_seq=2
[1796799398.998597] 64 bytes from 10.0.2.3: icmp_seq=3 ttl=63 time=0.812 ms
--- 10.0.2.3 ping statistics ---
3 packets transmitted, 2 received, +2 duplicates, 33.3333% packet loss, time 1010ms
`

	for _, test := range []struct {
		name          string
		stdout        string
		expectedCount int
		expectedSeqs  []int
	}{
		{name: "duplicated", stdout: duplicated, expectedCount: 4, expectedSeqs: []int{1, 2, 3, 4}},
		{name: "clean", stdout: clean},
		{name: "lost and duplicated", stdout: lostAndDuplicated, expectedCount: 2, expectedSeqs: []int{1}},
		{name: "no output", stdout: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			count, seqs := parsePingDuplicates(test.stdout)
			require.Equal(t, test.expectedCount, count)
			require.Equal(t, test.expectedSeqs, seqs)
		})
	}
}

func TestPingVerdict(t *testing.T) {
	// The counts of the duplicated capture in TestParsePingDuplicates.
	duplicated := PingError{Sent: 5, Received: 5, Duplicates: 4, DupSeqs: []int{1, 2, 3, 4}}
	clean := PingError{Sent: 5, Received: 5}

	for _, test := range []struct {
		name            string
		pe              PingError
		reachable       bool
		virtualSwitches bool
		expected        string
	}{
		{name: "duplicated on hardware", pe: duplicated, reachable: true, expected: "should be reachable but ping got duplicate replies"},
		{name: "duplicated on virtual switches", pe: duplicated, reachable: true, virtualSwitches: true},
		{name: "clean on hardware", pe: clean, reachable: true},
		{name: "clean on virtual switches", pe: clean, reachable: true, virtualSwitches: true},
		{name: "duplicated but denied on hardware", pe: duplicated, expected: "should not be reachable but ping succeeded"},
		{name: "duplicated but denied on virtual switches", pe: duplicated, virtualSwitches: true, expected: "should not be reachable but ping succeeded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.expected, pingVerdict(&test.pe, nil, Reachability{Reachable: test.reachable}, test.virtualSwitches))
		})
	}
}

func TestUDPReportDuplicated(t *testing.T) {
	// Real client report of the UDP probe command against a VLAB path that
	// delivered every datagram twice (iperf 3.21).
	data, err := os.ReadFile("testdata/iperf3-udp-client-duplicated.json")
	require.NoError(t, err)

	report, err := parseIPerf3Report(data)
	require.NoError(t, err)

	sent, rcvd, duplicated := udpReportDuplicated(report)
	require.True(t, duplicated)
	require.Equal(t, int64(376000), sent)
	require.Equal(t, int64(752000), rcvd)

	// Derived from the report above: every datagram received once, then some lost.
	for _, test := range []struct {
		name string
		rcvd int64
	}{
		{name: "clean", rcvd: 376000},
		{name: "lossy", rcvd: 300000},
		{name: "nothing received", rcvd: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			clean := *report
			clean.End.SumReceived.Bytes = test.rcvd
			_, _, duplicated := udpReportDuplicated(&clean)
			require.False(t, duplicated)
		})
	}
}

func TestUDPProbeVerdict(t *testing.T) {
	// Real client report of a UDP probe whose every datagram arrived twice, see TestUDPReportDuplicated.
	data, err := os.ReadFile("testdata/iperf3-udp-client-duplicated.json")
	require.NoError(t, err)
	duplicated, err := parseIPerf3Report(data)
	require.NoError(t, err)

	// Derived from the report above: every datagram received once.
	clean := *duplicated
	clean.End.SumReceived.Bytes = clean.End.SumSent.Bytes
	clean.End.Sum.LostPackets = 0
	clean.End.Sum.LostPercent = 0

	const dupMsg = "the server received duplicates: 752000 bytes received for 376000 sent"
	for _, test := range []struct {
		name            string
		report          *iperf3Report
		reachable       bool
		virtualSwitches bool
		expected        string
	}{
		{name: "duplicated on hardware", report: duplicated, reachable: true, expected: dupMsg},
		{name: "duplicated on virtual switches", report: duplicated, reachable: true, virtualSwitches: true},
		{name: "clean on hardware", report: &clean, reachable: true},
		{name: "clean on virtual switches", report: &clean, reachable: true, virtualSwitches: true},
		{name: "duplicated but denied on hardware", report: duplicated, expected: dupMsg},
		{
			name: "duplicated but denied on virtual switches", report: duplicated, virtualSwitches: true,
			expected: "should not be reachable but UDP datagrams were delivered (server received 752000 bytes, with duplicates)",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ie := &IperfError{Source: "server-01", Destination: "10.0.3.2:5201"}
			require.Equal(t, test.expected, udpProbeVerdict(ie, test.report, Reachability{Reachable: test.reachable}, test.virtualSwitches))
		})
	}
}

func TestGetServerHostBGPCmd(t *testing.T) {
	unbundled := func(port string) *wiringapi.Connection {
		return &wiringapi.Connection{Spec: wiringapi.ConnectionSpec{
			Unbundled: &wiringapi.ConnUnbundled{
				Link: wiringapi.ServerToSwitchLink{Server: wiringapi.BasePortName{Port: port}},
			},
		}}
	}
	bundled := func(ports ...string) *wiringapi.Connection {
		links := []wiringapi.ServerToSwitchLink{} //nolint:prealloc
		for _, port := range ports {
			links = append(links, wiringapi.ServerToSwitchLink{Server: wiringapi.BasePortName{Port: port}})
		}

		return &wiringapi.Connection{Spec: wiringapi.ConnectionSpec{Bundled: &wiringapi.ConnBundled{Links: links}}}
	}

	for _, test := range []struct {
		name     string
		params   []HostBGPParams
		expected string
		wantErr  bool
	}{
		{name: "no params", wantErr: true},
		{
			name: "single vpc single connection",
			params: []HostBGPParams{{
				VPCLabel:    "vpc-01",
				Connections: []*wiringapi.Connection{unbundled("server-01/enp2s1")},
				VLAN:        1001,
				Subnet:      netip.MustParsePrefix("10.0.1.0/24"),
			}},
			expected: "vpc-01:v=1001:i=enp2s1:a=10.0.1.0/32",
		},
		{
			name: "server offset walks the subnet",
			params: []HostBGPParams{{
				VPCLabel:     "vpc-01",
				Connections:  []*wiringapi.Connection{bundled("server-01/enp2s1", "server-01/enp2s2")},
				VLAN:         1001,
				Subnet:       netip.MustParsePrefix("10.0.1.0/24"),
				ServerOffset: 3,
			}},
			expected: "vpc-01:v=1001:i=enp2s1:i=enp2s2:a=10.0.1.3/32",
		},
		{
			name: "two vpcs are space separated",
			params: []HostBGPParams{
				{
					VPCLabel:    "vpc-01",
					Connections: []*wiringapi.Connection{unbundled("server-01/enp2s1")},
					VLAN:        1001,
					Subnet:      netip.MustParsePrefix("10.0.1.0/24"),
				},
				{
					VPCLabel:     "vpc-02",
					Connections:  []*wiringapi.Connection{unbundled("server-01/enp2s2"), unbundled("server-01/enp2s3")},
					VLAN:         1002,
					Subnet:       netip.MustParsePrefix("10.0.2.0/24"),
					ServerOffset: 1,
				},
			},
			expected: "vpc-01:v=1001:i=enp2s1:a=10.0.1.0/32 vpc-02:v=1002:i=enp2s2:i=enp2s3:a=10.0.2.1/32",
		},
		{
			name:    "no connections",
			params:  []HostBGPParams{{VPCLabel: "vpc-01", VLAN: 1001, Subnet: netip.MustParsePrefix("10.0.1.0/24")}},
			wantErr: true,
		},
		{
			name:    "nil connection",
			params:  []HostBGPParams{{VPCLabel: "vpc-01", Connections: []*wiringapi.Connection{nil}, VLAN: 1001}},
			wantErr: true,
		},
		{
			name: "unsupported connection type",
			params: []HostBGPParams{{
				VPCLabel:    "vpc-01",
				Connections: []*wiringapi.Connection{{Spec: wiringapi.ConnectionSpec{}}},
				VLAN:        1001,
			}},
			wantErr: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd, err := getServerHostBGPCmd(test.params)
			if test.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, test.expected, cmd)
		})
	}
}

func TestUDPProbeCmd(t *testing.T) {
	for _, test := range []struct {
		name      string
		secs      int
		reachable bool
		expected  string
	}{
		{
			name:     "deny probe bounds the control connect",
			secs:     3,
			expected: "sudo docker exec iperf3 timeout -k 5 18 iperf3 -u -J --connect-timeout 5000 -c 10.0.1.2 -p 5201 -t 3 -b 1M -l 1000",
		},
		{
			name:      "allow probe gets the longer connect budget",
			secs:      3,
			reachable: true,
			expected:  "sudo docker exec iperf3 timeout -k 5 28 iperf3 -u -J --connect-timeout 15000 -c 10.0.1.2 -p 5201 -t 3 -b 1M -l 1000",
		},
		{
			name:     "extended run stretches the backstop",
			secs:     10,
			expected: "sudo docker exec iperf3 timeout -k 5 25 iperf3 -u -J --connect-timeout 5000 -c 10.0.1.2 -p 5201 -t 10 -b 1M -l 1000",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			timing := udpProbeTimingFor(test.secs, test.reachable)
			require.Equal(t, test.expected, udpProbeCmd(netip.MustParseAddr("10.0.1.2"), 5201, test.secs, timing))
			// The SSH deadline must outlive the backstop, or a probe that ran to
			// completion is reported as having produced no result.
			require.Greater(t, timing.outer, timing.inner+20*time.Second)
		})
	}
}

func mapSlice[IN, OUT any](f func(IN) OUT, in []IN) []OUT {
	out := make([]OUT, len(in))
	for i, v := range in {
		out[i] = f(v)
	}

	return out
}

func prefixToString(prefix netip.Prefix) string {
	return prefix.String()
}

func TestExpectationWhy(t *testing.T) {
	for _, test := range []struct {
		name     string
		r        Reachability
		expected string
	}{
		{
			name:     "allow names the peering that grants it",
			r:        Reachability{Reachable: true, Reason: ReachabilityReasonGatewayPeering, Peering: "vpc-01--vpc-02"},
			expected: `gateway-peering "vpc-01--vpc-02"`,
		},
		{
			name:     "allow with no peering falls back to the reason alone",
			r:        Reachability{Reachable: true, Reason: ReachabilityReasonIntraVPC},
			expected: "intra-vpc",
		},
		{
			name:     "an ACL deny reads as withholding a peered pair",
			r:        Reachability{Reason: ReachabilityReasonGatewayPeering, Peering: "vpc-01--vpc-02", Detail: "ACL"},
			expected: `ACL on gateway-peering "vpc-01--vpc-02"`,
		},
		{
			name:     "a deny on a peered pair with no detail still reads as a deny",
			r:        Reachability{Reason: ReachabilityReasonGatewayPeering, Peering: "vpc-01--vpc-02"},
			expected: `gateway-peering "vpc-01--vpc-02" does not allow it`,
		},
		{
			name:     "a deny with only a detail reports it",
			r:        Reachability{Detail: "gw peering with non-empty expose 'As'"},
			expected: "gw peering with non-empty expose 'As'",
		},
		{
			name:     "a pair no peering covers says so",
			r:        Reachability{},
			expected: "no peering allows it",
		},
		{
			name:     "an allow with nothing recorded admits it",
			r:        Reachability{Reachable: true},
			expected: "no reason recorded",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.expected, expectationWhy(test.r))
		})
	}
}

func TestServerTopology(t *testing.T) {
	t.Parallel()

	switches := map[string]*wiringapi.Switch{
		"leaf-01": {Spec: wiringapi.SwitchSpec{}},
		"leaf-02": {Spec: wiringapi.SwitchSpec{Topology: wiringapi.SwitchTopology{Domains: []string{"domain-b", "default"}}}},
		"leaf-03": {Spec: wiringapi.SwitchSpec{Topology: wiringapi.SwitchTopology{Domains: []string{"domain-b"}}}},
		"leaf-b1": {Spec: wiringapi.SwitchSpec{Topology: wiringapi.SwitchTopology{Fabric: "fab-b"}}},
	}
	for _, sw := range switches {
		sw.Default()
	}

	for _, test := range []struct {
		name     string
		leaves   []string
		expected vpcapi.VPCTopology
		err      string
	}{
		{
			name:     "default domain",
			leaves:   []string{"leaf-01"},
			expected: vpcapi.VPCTopology{Fabric: "default", Domains: []string{"default"}},
		},
		{
			name:     "shared leaf keeps both domains",
			leaves:   []string{"leaf-02"},
			expected: vpcapi.VPCTopology{Fabric: "default", Domains: []string{"default", "domain-b"}},
		},
		{
			name:     "intersection",
			leaves:   []string{"leaf-02", "leaf-03"},
			expected: vpcapi.VPCTopology{Fabric: "default", Domains: []string{"domain-b"}},
		},
		{
			name:     "no domain in common",
			leaves:   []string{"leaf-01", "leaf-03"},
			expected: vpcapi.VPCTopology{Fabric: "default", Domains: []string{}},
		},
		{
			name:   "two fabrics",
			leaves: []string{"leaf-01", "leaf-b1"},
			err:    "attached to fabrics default and fab-b",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			l := apiutil.NewLoader()
			for idx, leaf := range test.leaves {
				conn := &wiringapi.Connection{
					Name: fmt.Sprintf("conn-%d", idx), Namespace: kmetav1.NamespaceDefault,
					Spec: wiringapi.ConnectionSpec{Unbundled: &wiringapi.ConnUnbundled{Link: wiringapi.ServerToSwitchLink{
						Server: wiringapi.BasePortName{Port: fmt.Sprintf("server-01/enp2s%d", idx+1)},
						Switch: wiringapi.BasePortName{Port: leaf + "/E1/1"},
					}}},
				}
				conn.Default()
				require.NoError(t, l.Add(t.Context(), conn))
			}

			server := &wiringapi.Server{Name: "server-01"}
			topology, err := serverTopology(t.Context(), l.GetClient(), server, switches)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, test.expected, topology)
		})
	}
}
