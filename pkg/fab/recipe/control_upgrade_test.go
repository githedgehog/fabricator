// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	fcintapi "go.githedgehog.com/fabric/api/fcint/v1alpha1"
	fmeta "go.githedgehog.com/fabric/api/meta"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	kmetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The k3s config is rewritten on upgrade only when it differs, since a write
// is what makes the upgrade restart k3s.
func TestUpdateConfigFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")

	changed, err := updateConfigFile(path, "a: 1\n")
	require.NoError(t, err)
	require.True(t, changed, "a missing file is a change")

	changed, err = updateConfigFile(path, "a: 1\n")
	require.NoError(t, err)
	require.False(t, changed, "the same content must not count as a change")

	changed, err = updateConfigFile(path, "a: 2\n")
	require.NoError(t, err)
	require.True(t, changed)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "a: 2\n", string(got))
}

// Failing to get the fabric controller is retried, but it being unready fails right away.
func TestCheckFabricCtrlReady(t *testing.T) {
	t.Parallel()

	fc := func(initialized string, ready kmetav1.ConditionStatus) *fcintapi.FabricController {
		return &fcintapi.FabricController{
			Name: fcintapi.FabricControllerName, Namespace: comp.FabNamespace,
			Status: fcintapi.FabricControllerStatus{
				Version:            "v1",
				InitializedVersion: initialized,
				Conditions:         []kmetav1.Condition{{Type: fcintapi.ConditionReady, Status: ready}},
			},
		}
	}

	for name, test := range map[string]struct {
		obj      *fcintapi.FabricController
		failGets int
		err      string
		gets     int
	}{
		"ready":                {obj: fc("v1", kmetav1.ConditionTrue), gets: 1},
		"connection reset":     {obj: fc("v1", kmetav1.ConditionTrue), failGets: 2, gets: 3},
		"not ready":            {obj: fc("v1", kmetav1.ConditionFalse), err: "is not ready", gets: 1},
		"previous initialized": {obj: fc("v0", kmetav1.ConditionTrue), err: "is not ready", gets: 1},
		"not found":            {err: "not found", gets: 1},
		"reset then not ready": {obj: fc("v1", kmetav1.ConditionFalse), failGets: 1, err: "is not ready", gets: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			require.NoError(t, fcintapi.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if test.obj != nil {
				builder = builder.WithObjects(test.obj)
			}

			gets := 0
			kube := builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, kube kclient.WithWatch, key kclient.ObjectKey, obj kclient.Object, opts ...kclient.GetOption) error {
					gets++
					if gets <= test.failGets {
						return fmt.Errorf("getting: %w", syscall.ECONNRESET)
					}

					return kube.Get(ctx, key, obj, opts...)
				},
			}).Build()

			err := checkFabricCtrlReady(t.Context(), kube)
			if test.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.err)
			}
			require.Equal(t, test.gets, gets)
		})
	}
}

func TestIsBroadcomSONiC(t *testing.T) {
	t.Parallel()

	for nosType, want := range map[fmeta.NOSType]bool{
		"":                                true,
		fmeta.NOSTypeSONiCBCMBase:         true,
		fmeta.NOSTypeSONiCBCMCampus:       true,
		fmeta.NOSTypeSONiCBCMVS:           true,
		fmeta.NOSTypeSONiCCLSPlusBroadcom: false,
		fmeta.NOSTypeSONiCCLSPlusVS:       false,
		fmeta.NOSTypeSONiCCLSPlusMarvell:  false,
		fmeta.NOSTypeCumulusVX:            false,
		fmeta.NOSTypeCumulusMlx:           false,
	} {
		require.Equal(t, want, isBroadcomSONiC(&wiringapi.SwitchProfileSpec{NOSType: nosType}), "NOS type %q", nosType)
	}
	require.True(t, isBroadcomSONiC(nil), "no switch profile")
}

func TestHandleOverrides(t *testing.T) {
	t.Parallel()

	pinned := fabapi.FabOverrides{Versions: fabapi.Versions{Fabric: fabapi.FabricVersions{Agent: "v0.0.1"}}}
	bundle := fabapi.FabOverrides{Versions: fabapi.Versions{Fabric: fabapi.FabricVersions{Agent: "v0.0.2"}}}
	ctrlPinned := fabapi.FabOverrides{Versions: fabapi.Versions{Fabricator: fabapi.FabricatorVersions{Controller: "v0.0.1"}}}
	emptyMaps := fabapi.FabOverrides{Versions: fabapi.Versions{Fabric: fabapi.FabricVersions{
		NOS:  map[fmeta.NOSType]meta.Version{}, //nolint:exhaustive
		ONIE: map[string]meta.Version{},
	}}}

	for name, test := range map[string]struct {
		overrides fabapi.FabOverrides
		bundle    fabapi.FabOverrides
		mode      OverridesMode
		err       string
		set       bool
		want      fabapi.FabOverrides
	}{
		"none":                    {mode: OverridesReject},
		"empty maps":              {overrides: emptyMaps, mode: OverridesReject, want: emptyMaps},
		"reject":                  {overrides: pinned, mode: OverridesReject, err: "--overrides=accept"},
		"unknown mode":            {overrides: pinned, mode: "keep", err: "unknown overrides mode"},
		"accept":                  {overrides: pinned, mode: OverridesAccept, want: pinned},
		"reset":                   {overrides: pinned, mode: OverridesReset, set: true},
		"reset but none":          {mode: OverridesReset},
		"reset fabricator pinned": {overrides: ctrlPinned, mode: OverridesReset, set: true},
		"bundle same":             {overrides: bundle, bundle: bundle, mode: OverridesReject, want: bundle},
		"bundle empty maps":       {overrides: emptyMaps, bundle: fabapi.FabOverrides{}, mode: OverridesReject, want: emptyMaps},
		"bundle reject":           {bundle: bundle, mode: OverridesReject, err: "don't match the installer"},
		"bundle reject different": {overrides: pinned, bundle: bundle, mode: OverridesReject, err: "don't match the installer"},
		"bundle accept":           {overrides: pinned, bundle: bundle, mode: OverridesAccept, want: pinned},
		"bundle accept none":      {bundle: bundle, mode: OverridesAccept},
		"bundle reset":            {overrides: ctrlPinned, bundle: bundle, mode: OverridesReset, set: true, want: bundle},
		"bundle reset none":       {bundle: bundle, mode: OverridesReset, set: true, want: bundle},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := &ControlUpgrade{
				Overrides:       test.mode,
				BundleOverrides: test.bundle,
				Fab:             fabapi.Fabricator{Spec: fabapi.FabricatorSpec{Overrides: test.overrides}},
			}
			require.NoError(t, c.Fab.CalculateVersions(fab.Versions))

			err := c.handleOverrides()
			if test.err != "" {
				require.ErrorContains(t, err, test.err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, test.set, c.setOverrides)
			require.Equal(t, test.want, c.Fab.Spec.Overrides)

			// versions are calculated from the overrides used
			expected := fabapi.Fabricator{Spec: fabapi.FabricatorSpec{Overrides: test.want}}
			require.NoError(t, expected.CalculateVersions(fab.Versions))
			require.Equal(t, expected.Status.Versions, c.Fab.Status.Versions)
		})
	}
}

func TestReplaceOverrides(t *testing.T) {
	t.Parallel()

	for name, overrides := range map[string]fabapi.FabOverrides{
		"clear":   {},
		"replace": {Versions: fabapi.Versions{Fabric: fabapi.FabricVersions{Controller: "v0.0.2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			require.NoError(t, fabapi.AddToScheme(scheme))
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&fabapi.Fabricator{
				Name: comp.FabName, Namespace: comp.FabNamespace,
				Spec: fabapi.FabricatorSpec{
					Config:    fabapi.FabConfig{Control: fabapi.ControlConfig{JoinToken: "keep"}},
					Overrides: fabapi.FabOverrides{Versions: fabapi.Versions{Fabric: fabapi.FabricVersions{Agent: "v0.0.1"}}},
				},
			}).Build()

			_, err := replaceOverrides(t.Context(), kube, overrides)
			require.NoError(t, err)

			f := &fabapi.Fabricator{}
			require.NoError(t, kube.Get(t.Context(), kclient.ObjectKey{Name: comp.FabName, Namespace: comp.FabNamespace}, f))
			require.True(t, apiequality.Semantic.DeepEqual(overrides, f.Spec.Overrides), "overrides must be replaced, got %+v", f.Spec.Overrides)
			require.Equal(t, "keep", f.Spec.Config.Control.JoinToken)
		})
	}
}
