// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"testing"

	"github.com/stretchr/testify/require"
	fmeta "go.githedgehog.com/fabric/api/meta"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
)

func TestUserProvidedNOS(t *testing.T) {
	f := fabapi.Fabricator{Spec: fabapi.FabricatorSpec{Config: fab.DefaultConfig}}
	f.Spec.Config.Control.VIP = "172.30.0.1/32"
	f.Spec.Config.Fabric.IncludeCumulus = true
	f.Status.Versions.Fabric.NOS = map[fmeta.NOSType]meta.Version{ //nolint:exhaustive
		fmeta.NOSTypeCumulusMlx: "v5.19.0",
	}

	nosRef := CumulusRefBase + "/" + string(fmeta.NOSTypeCumulusMlx)

	arts, err := Artifacts(f)
	require.NoError(t, err)
	require.Contains(t, arts, nosRef)

	f.Spec.Config.Fabric.UserProvidedNOS = true

	arts, err = Artifacts(f)
	require.NoError(t, err)
	require.NotContains(t, arts, nosRef, "user-provided NOS isn't bundled")

	cfg, err := GetFabricBootConfig(f)
	require.NoError(t, err)
	require.Equal(t, "172.30.0.1:31000/githedgehog/"+nosRef, cfg.NOSRepos[fmeta.NOSTypeCumulusMlx], "user-provided NOS is still served")
	require.Equal(t, "v5.19.0", cfg.NOSVersions[fmeta.NOSTypeCumulusMlx])
}
