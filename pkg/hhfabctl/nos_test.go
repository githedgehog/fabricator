// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfabctl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	fmeta "go.githedgehog.com/fabric/api/meta"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"k8s.io/apimachinery/pkg/runtime"
	"oras.land/oras-go/v2/content/file"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// the boot server pulls NOS images into an oras file store and expects exactly one file, so push straight into one
func TestPushFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "cumulus-linux-5.19.0-mlx-amd64.bin")
	require.NoError(t, os.WriteFile(src, []byte("signed installer"), 0o600))

	dst := t.TempDir()
	fs, err := file.New(dst)
	require.NoError(t, err)
	require.NoError(t, pushFile(t.Context(), fs, "v5.19.0", src))
	require.NoError(t, fs.Close())

	entries, err := os.ReadDir(dst)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, filepath.Base(src), entries[0].Name())

	data, err := os.ReadFile(filepath.Join(dst, entries[0].Name()))
	require.NoError(t, err)
	require.Equal(t, "signed installer", string(data))
}

func TestGetNOSBootConfig(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, fabapi.AddToScheme(scheme))

	f := &fabapi.Fabricator{Name: comp.FabName, Namespace: comp.FabNamespace, Spec: fabapi.FabricatorSpec{Config: fab.DefaultConfig}}
	f.Spec.Config.Control.VIP = "172.30.0.1/32"
	f.Spec.Config.Fabric.IncludeCumulus = true

	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(f).Build()

	_, _, err := getNOSBootConfig(t.Context(), kube)
	require.ErrorContains(t, err, "no NOS versions yet")

	// the version from the status is used as is, even if it's not what this binary would calculate
	f.Status.Versions.Fabric.NOS = map[fmeta.NOSType]meta.Version{ //nolint:exhaustive
		fmeta.NOSTypeCumulusMlx: "v5.0.0-custom",
		fmeta.NOSTypeCumulusVX:  "v5.16.5",
	}
	kube = fake.NewClientBuilder().WithScheme(scheme).WithObjects(f).Build()

	bootCfg, registry, err := getNOSBootConfig(t.Context(), kube)
	require.NoError(t, err)
	require.Equal(t, "172.30.0.1:31000", registry)
	require.Equal(t, map[fmeta.NOSType]string{fmeta.NOSTypeCumulusMlx: "v5.0.0-custom"}, bootCfg.NOSVersions) //nolint:exhaustive
	require.Equal(t, "172.30.0.1:31000/githedgehog/cumulus-private/cumulus-mlx", bootCfg.NOSRepos[fmeta.NOSTypeCumulusMlx])
}
