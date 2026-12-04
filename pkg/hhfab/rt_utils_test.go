// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.githedgehog.com/fabric/api/meta"
)

func TestVPCAttachmentName(t *testing.T) {
	for _, test := range []struct {
		name     string
		conn     string
		vpc      string
		subnet   string
		expected string
	}{
		{
			name:     "short",
			conn:     "server-01--unbundled--leaf-01",
			vpc:      "vpc-01",
			subnet:   "subnet-01",
			expected: "server-01--unbundled--leaf-01--vpc-01--subnet-01",
		},
		{
			name:     "exactly at the limit",
			conn:     "server-022--eslag--sn4700-01--sn5610-01",
			vpc:      "regular-01",
			subnet:   "subnet-01",
			expected: "server-022--eslag--sn4700-01--sn5610-01--regular-01--subnet-01",
		},
		{
			name:   "over the limit",
			conn:   "server-02--eslag--sn4600c-01--sn4600c-02",
			vpc:    "regular-01",
			subnet: "subnet-01",
		},
		{
			name:   "cut lands on a dash",
			conn:   "server-02--eslag--sn4600c-01--sn4600c-0--x",
			vpc:    "regular-01",
			subnet: "subnet-01",
		},
		{
			name:   "very long connection",
			conn:   strings.Repeat("a", meta.MaxNameLength),
			vpc:    "vpc-01",
			subnet: "subnet-01",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := vpcAttachmentName(test.conn, test.vpc, test.subnet)
			require.LessOrEqual(t, len(got), meta.MaxNameLength)
			require.NoError(t, meta.ValidateName("attachment", got))
			require.True(t, strings.HasSuffix(got, "--"+test.vpc+"--"+test.subnet), "name %q keeps the VPC and subnet", got)
			require.Equal(t, got, vpcAttachmentName(test.conn, test.vpc, test.subnet), "deterministic")
			if test.expected != "" {
				require.Equal(t, test.expected, got)
			}
		})
	}

	// these differ only in the part that gets cut, so only the hash tells them apart
	a := vpcAttachmentName("server-01--eslag--sn4600c-01--sn4600c-02", "regular-01", "subnet-01")
	b := vpcAttachmentName("server-01--eslag--sn4600c-01--sn4600c-03", "regular-01", "subnet-01")
	hashAndRest := len("-01234567--regular-01--subnet-01")
	require.Equal(t, a[:len(a)-hashAndRest], b[:len(b)-hashAndRest], "both keep the same connection prefix")
	require.NotEqual(t, a, b, "connections sharing the cut prefix get different names")
}
