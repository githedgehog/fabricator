// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package fab_test

import (
	"fmt"
	"testing"

	"dario.cat/mergo"
	"github.com/stretchr/testify/require"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
)

func TestInitConfig(t *testing.T) {
	ctx := t.Context()

	for _, test := range []struct {
		name        string
		in          fab.InitConfigInput
		expectedFab fabapi.Fabricator
		initErr     bool
		validErr    bool
	}{
		{
			name:     "default",
			in:       fab.InitConfigInput{},
			validErr: true,
		},
		{
			name: "user-provided-nos-without-installers",
			in: fab.InitConfigInput{
				Dev:                  true,
				UserProvidedNOS:      true,
				ExcludeNOSInstallers: true,
			},
			validErr: true,
		},
		{
			name: "dev",
			in: fab.InitConfigInput{
				Dev: true,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "input",
			in: fab.InitConfigInput{
				TLSSAN:                []string{"foo"},
				DefaultPasswordHash:   "$5$bar",
				DefaultAuthorizedKeys: []string{"baz"},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							TLSSAN: []string{"foo"},
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{"baz"},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "input-special-chars",
			in: fab.InitConfigInput{
				TLSSAN:                []string{"!foo: #1"},
				DefaultPasswordHash:   "$5$bar",
				DefaultAuthorizedKeys: []string{`from="10.0.0.0/8" ssh-ed25519 AAAA "user\1"`},
				O11yLabels:            map[string]string{`env: "x"`: `!prod <eu> & #1`},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							TLSSAN: []string{"!foo: #1"},
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{`from="10.0.0.0/8" ssh-ed25519 AAAA "user\1"`},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{`from="10.0.0.0/8" ssh-ed25519 AAAA "user\1"`},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{`from="10.0.0.0/8" ssh-ed25519 AAAA "user\1"`},
								},
							},
						},
						Observability: fabapi.ObservabilityConfig{
							Labels: map[string]string{`env: "x"`: `!prod <eu> & #1`},
						},
					},
				},
			},
		},
		{
			name: "input-dev",
			in: fab.InitConfigInput{
				TLSSAN:                []string{"foo"},
				DefaultAuthorizedKeys: []string{"baz"},
				Dev:                   true,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							TLSSAN: []string{"foo"},
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{"baz", fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{"baz", fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{"baz", fab.DevSSHKey},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "passwd-dev",
			in: fab.InitConfigInput{
				DefaultPasswordHash: "$5$bar",
				Dev:                 true,
			},
			initErr: true,
		},
		{
			// noPassAuth: true with keys present -> rendered into config and round-trips
			name: "no-pass-auth",
			in: fab.InitConfigInput{
				DefaultPasswordHash:   "$5$bar",
				DefaultAuthorizedKeys: []string{"baz"},
				NoPassAuth:            true,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							NoPassAuth: true,
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{"baz"},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
							},
						},
					},
				},
			},
		},
		{
			// noPassAuth: true with NO keys -> InitConfig must fail fast (empty-keys guard)
			name: "no-pass-auth-no-keys",
			in: fab.InitConfigInput{
				DefaultPasswordHash: "$5$bar",
				NoPassAuth:          true,
			},
			initErr: true,
		},
		{
			// dev mode resets NoPassAuth to false even if requested, so password auth stays on
			name: "no-pass-auth-dev",
			in: fab.InitConfigInput{
				Dev:        true,
				NoPassAuth: true,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							// NoPassAuth intentionally omitted (false) — reset by dev mode
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "include-onie-import-upstream",
			in: fab.InitConfigInput{
				DefaultPasswordHash:   "$5$bar",
				DefaultAuthorizedKeys: []string{"baz"},
				IncludeONIE:           true,
				RegUpstream: &fabapi.ControlConfigRegistryUpstream{ //nolint:gosec // test credentials
					Repo:        "repo",
					Prefix:      "prefix",
					NoTLSVerify: true,
					Username:    "user: name",
					Password:    `!pa"ss\word #1`,
				},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Registry: fabapi.RegistryConfig{
							Mode: fabapi.RegistryModeUpstream,
							Upstream: &fabapi.ControlConfigRegistryUpstream{ //nolint:gosec // test credentials
								Repo:        "repo",
								Prefix:      "prefix",
								NoTLSVerify: true,
								Username:    "user: name",
								Password:    `!pa"ss\word #1`,
							},
						},
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{"baz"},
							},
						},
						Fabric: fabapi.FabricConfig{
							IncludeONIE: true,
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "include-cls",
			in: fab.InitConfigInput{
				DefaultPasswordHash:   "$5$bar",
				IncludeCLSP:           true,
				DefaultAuthorizedKeys: []string{"baz"},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{"baz"},
							},
						},
						Fabric: fabapi.FabricConfig{
							IncludeCLSP: true,
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "control-node-management-link",
			in: fab.InitConfigInput{
				DefaultPasswordHash:   "$5$bar",
				DefaultAuthorizedKeys: []string{"baz"},
				NodeManagementLinks: map[string]string{
					"control-1": "pci@0000:00:00.0",
				},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   "$5$bar",
								AuthorizedKeys: []string{"baz"},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   "$5$bar",
									AuthorizedKeys: []string{"baz"},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "gateway",
			in: fab.InitConfigInput{
				Dev:     true,
				Gateway: true,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
							},
						},
						Gateway: fabapi.GatewayConfig{
							Enable: true,
						},
					},
				},
			},
		},
		{
			name: "gateways",
			in: fab.InitConfigInput{
				Dev:      true,
				Gateways: 2,
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
							},
						},
						Gateway: fabapi.GatewayConfig{
							Enable: true,
						},
					},
				},
			},
		},
		{
			name: "gateways--node-management-links",
			in: fab.InitConfigInput{
				Dev:      true,
				Gateways: 2,
				NodeManagementLinks: map[string]string{
					"control-1": "pci@0000:00:00.0",
					"gateway-1": "pci@0000:00:00.1",
					"gateway-2": "pci@0000:00:00.2",
				},
			},
			expectedFab: fabapi.Fabricator{
				Name:      comp.FabName,
				Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config: fabapi.FabConfig{
						Control: fabapi.ControlConfig{
							DefaultUser: fabapi.ControlUser{
								PasswordHash:   fab.DevAdminPasswordHash,
								AuthorizedKeys: []string{fab.DevSSHKey},
							},
						},
						Fabric: fabapi.FabricConfig{
							DefaultSwitchUsers: map[string]fabapi.SwitchUser{
								"admin": {
									Role:           "admin",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
								"op": {
									Role:           "operator",
									PasswordHash:   fab.DevAdminPasswordHash,
									AuthorizedKeys: []string{fab.DevSSHKey},
								},
							},
						},
						Gateway: fabapi.GatewayConfig{
							Enable: true,
						},
					},
				},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectedControls := []fabapi.ControlNode{
				{
					Name:      "control-1",
					Namespace: comp.FabNamespace,
					Spec: fabapi.ControlNodeSpec{
						Bootstrap: fabapi.ControlNodeBootstrap{
							Disk: "/dev/sda",
						},
						Management: fabapi.ControlNodeManagement{
							Interface: "enp2s1",
						},
						External: fabapi.ControlNodeExternal{
							Interface: "enp2s0",
							IP:        meta.PrefixDHCP,
						},
					},
				},
			}

			expectedNodes := []fabapi.FabNode{}
			if test.in.Gateway || test.in.Gateways > 0 {
				test.in.Gateways = max(test.in.Gateways, 1)

				for idx := range test.in.Gateways {
					expectedNodes = append(expectedNodes, fabapi.FabNode{
						Name:      fmt.Sprintf("gateway-%d", idx+1),
						Namespace: comp.FabNamespace,
						Spec: fabapi.FabNodeSpec{
							Roles: []fabapi.FabNodeRole{fabapi.NodeRoleGateway},
							Bootstrap: fabapi.ControlNodeBootstrap{
								Disk: "/dev/sda",
							},
							Management: fabapi.ControlNodeManagement{
								Interface: "enp2s0",
							},
						},
					})
				}
			}

			for name, link := range test.in.NodeManagementLinks {
				for idx, control := range expectedControls {
					if control.Name != name {
						continue
					}

					control.Annotations = map[string]string{
						"link.hhfab.githedgehog.com/enp2s1": link,
					}
					expectedControls[idx] = control
				}

				for idx, node := range expectedNodes {
					if node.Name != name {
						continue
					}

					node.Annotations = map[string]string{
						"link.hhfab.githedgehog.com/enp2s0": link,
					}
					expectedNodes[idx] = node
				}
			}

			test.expectedFab.Default()

			data, err := fab.InitConfig(ctx, test.in)
			if test.initErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)

			l := apiutil.NewLoader()
			require.NoError(t, l.LoadAdd(ctx, apiutil.FabricatorGVKs, data))

			f, controls, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient(), fab.GetFabAndNodesOpts{AllowNotHydrated: true})
			if test.validErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)

			f.APIVersion = ""
			f.Kind = ""
			f.ResourceVersion = ""
			f.Status = fabapi.FabricatorStatus{}
			f.Spec.Config.Control.JoinToken = ""

			require.NotNil(t, controls)

			for i := range controls {
				controls[i].APIVersion = ""
				controls[i].Kind = ""
				controls[i].ResourceVersion = ""
				controls[i].Status = fabapi.ControlNodeStatus{}
			}

			for i := range nodes {
				nodes[i].APIVersion = ""
				nodes[i].Kind = ""
				nodes[i].ResourceVersion = ""
				nodes[i].Status = fabapi.FabNodeStatus{}
			}

			expectedFab := test.expectedFab
			if err := mergo.Merge(&expectedFab.Spec.Config, *fab.DefaultConfig.DeepCopy()); err != nil {
				require.NoError(t, err)
			}

			require.Equal(t, expectedFab, f)
			require.Equal(t, expectedControls, controls)
			require.Equal(t, expectedNodes, nodes)
		})
	}
}
