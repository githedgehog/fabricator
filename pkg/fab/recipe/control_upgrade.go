// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/Masterminds/semver/v3"
	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	helmapi "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	agentapi "go.githedgehog.com/fabric/api/agent/v1beta1"
	fcintapi "go.githedgehog.com/fabric/api/fcint/v1alpha1"
	gwapi "go.githedgehog.com/fabric/api/gateway/v1alpha1"
	fmeta "go.githedgehog.com/fabric/api/meta"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	"go.githedgehog.com/fabric/pkg/util/kubeutil"
	"go.githedgehog.com/fabric/pkg/util/logutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/artificer"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/fab/comp/f8r"
	"go.githedgehog.com/fabricator/pkg/fab/comp/fabric"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/fab/comp/k3s"
	"go.githedgehog.com/fabricator/pkg/fab/comp/k9s"
	"go.githedgehog.com/fabricator/pkg/fab/comp/zot"
	fabnode "go.githedgehog.com/fabricator/pkg/fab/node"
	appsapi "k8s.io/api/apps/v1"
	coreapi "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	kapierrors "k8s.io/apimachinery/pkg/api/errors"
	kmetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// OverridesMode is what the upgrade does when the Fabricator spec.overrides don't match the installer ones
type OverridesMode string

const (
	OverridesReject OverridesMode = "reject"
	OverridesAccept OverridesMode = "accept"
	OverridesReset  OverridesMode = "reset"
)

var OverridesModes = []OverridesMode{OverridesReject, OverridesAccept, OverridesReset}

type ControlUpgrade struct {
	WorkDir    string
	Yes        bool
	SkipChecks bool
	Overrides  OverridesMode
	// BundleOverrides are the ones the installer was built with
	BundleOverrides fabapi.FabOverrides
	Fab             fabapi.Fabricator
	Control         fabapi.ControlNode
	Nodes           []fabapi.FabNode

	setOverrides bool
}

func (c *ControlUpgrade) Run(ctx context.Context) error {
	slog.Info("Running control node upgrade")

	kube, err := kubeutil.NewClient(ctx, k3s.KubeConfigPath,
		coreapi.AddToScheme, appsapi.AddToScheme,
		helmapi.AddToScheme, cmapi.AddToScheme, cmmeta.AddToScheme,
		wiringapi.AddToScheme, vpcapi.AddToScheme, agentapi.AddToScheme, fabapi.AddToScheme,
		fcintapi.AddToScheme, gwapi.AddToScheme,
	)
	if err != nil {
		return fmt.Errorf("creating kube client: %w", err)
	}

	backoff := wait.Backoff{
		Steps:    17,
		Duration: 500 * time.Millisecond,
		Factor:   1.5,
		Jitter:   0.1,
	}

	if err := retry.OnError(backoff, func(error) bool {
		return true
	}, func() error {
		f, control, _, err := fab.GetFabAndNodes(ctx, kube)
		if err != nil {
			return fmt.Errorf("getting fabricator and control nodes: %w", err)
		}

		if len(control) != 1 {
			return fmt.Errorf("expected 1 control node, got %d", len(control)) //nolint:err113
		}

		c.Fab = f
		c.Control = control[0]

		return nil
	}); err != nil {
		return fmt.Errorf("retrying getting fabricator and control nodes: %w", err)
	}

	if err := c.handleOverrides(); err != nil {
		return fmt.Errorf("checking overrides: %w", err)
	}

	if err := waitKube(ctx, kube, c.Control.Name, "",
		&comp.Node{}, func(obj *comp.Node) (bool, error) {
			for _, cond := range obj.Status.Conditions {
				if cond.Type == comp.NodeReady && cond.Status == comp.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		}); err != nil {
		return fmt.Errorf("waiting for k8s node ready: %w", err)
	}

	if !c.SkipChecks {
		if err := c.checkUpgradeConstraints(ctx, kube); err != nil {
			return fmt.Errorf("checking upgrade constraints: %w", err)
		}
	}

	c.Fab.Status.IsBootstrap = false
	c.Fab.Status.IsInstall = true

	controlVIP, err := c.Fab.Spec.Config.Control.VIP.Parse()
	if err != nil {
		return fmt.Errorf("parsing control VIP: %w", err)
	}

	if err := setupTimesync(ctx, controlVIP.Addr().String()); err != nil {
		return fmt.Errorf("setting up timesync: %w", err)
	}

	if err := c.waitRegistry(ctx, kube); err != nil {
		return fmt.Errorf("waiting for registry: %w", err)
	}

	regSecret := coreapi.Secret{}
	if err := kube.Get(ctx, kclient.ObjectKey{
		Namespace: comp.FabNamespace,
		Name:      comp.RegistryUserWriterSecret,
	}, &regSecret); err != nil {
		return fmt.Errorf("getting registry user secret: %w", err)
	}

	regPassword, ok := regSecret.Data[comp.BasicAuthPasswordKey]
	if !ok {
		return errors.New("registry user secret missing password") //nolint:err113
	}

	if c.Fab.Spec.Config.Registry.IsAirgap() {
		if err := c.uploadAirgap(ctx, comp.RegistryUserWriter, string(regPassword)); err != nil {
			return fmt.Errorf("uploading airgap artifacts: %w", err)
		}
	}

	if err := c.preCacheZot(ctx); err != nil {
		return fmt.Errorf("pre-caching zot: %w", err)
	}

	if err := c.upgradeK8s(ctx, kube); err != nil {
		return fmt.Errorf("upgrading K8s: %w", err)
	}

	if err := installToolbox(ctx, c.Fab); err != nil {
		return fmt.Errorf("installing toolbox: %w", err)
	}

	dockerSecret := coreapi.Secret{}
	if err := kube.Get(ctx, kclient.ObjectKey{
		Namespace: comp.FabNamespace,
		Name:      comp.RegistryUserReaderSecret + comp.RegistryUserSecretDockerSuffix,
	}, &dockerSecret); err != nil {
		return fmt.Errorf("getting registry reader docker secret: %w", err)
	}
	if err := fabnode.EnforceDockerConfig(dockerSecret.Data[comp.DockerConfigJSONKey]); err != nil {
		return fmt.Errorf("enforcing docker config: %w", err)
	}

	if err := c.installK9s(); err != nil {
		return fmt.Errorf("installing k9s: %w", err)
	}

	if err := c.installFabricator(ctx, kube, false); err != nil {
		return fmt.Errorf("installing fabricator and config: %w", err)
	}

	if err := c.installFabricCtl(); err != nil {
		return fmt.Errorf("installing kubectl-fabric: %w", err)
	}
	if err := c.installSSHConfig(); err != nil {
		return fmt.Errorf("installing ssh configuration: %w", err)
	}

	if err := installFile(k9s.BinName, filepath.Join(k3s.BinDir, k9s.BinName), 0o755); err != nil {
		return fmt.Errorf("copying k9s bin: %w", err)
	}

	if err := c.setupFirewall(ctx); err != nil {
		return fmt.Errorf("setup firewall: %w", err)
	}

	if err := maskSystemdSysupdate(ctx, c.WorkDir); err != nil {
		return fmt.Errorf("maskSystemdSysupdate service: %w", err)
	}

	if err := installVLABVirtioNames(); err != nil {
		return err
	}

	if err := upgradeFlatcar(ctx, string(flatcar.Version(c.Fab)), c.Yes); err != nil {
		return fmt.Errorf("upgrading Flatcar: %w", err)
	}

	slog.Info("Control node upgrade complete")

	return nil
}

func (c *ControlUpgrade) checkUpgradeConstraints(ctx context.Context, kube kclient.Reader) error {
	f := &fabapi.Fabricator{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: comp.FabName, Namespace: comp.FabNamespace}, f); err != nil {
		return fmt.Errorf("getting fabricator: %w", err)
	}

	{
		fabCtrlConstr, err := semver.NewConstraint(fab.FabricatorCtrlConstraint)
		if err != nil {
			return fmt.Errorf("parsing fabricator control constraint: %w", err)
		}

		fabCtrlVersion, err := semver.NewVersion(string(f.Status.Versions.Fabricator.Controller))
		if err != nil {
			return fmt.Errorf("parsing fabricator ctrl version: %w", err)
		}

		if !fabCtrlConstr.Check(fabCtrlVersion) {
			return fmt.Errorf("fabricator ctrl version %s does not satisfy constraint %s", fabCtrlVersion, fabCtrlConstr) //nolint:err113
		}
	}

	{
		fabAgentConstr, err := semver.NewConstraint(fab.FabricAgentConstraint)
		if err != nil {
			return fmt.Errorf("parsing fabricator agent constraint: %w", err)
		}
		fabNOSConstr, err := semver.NewConstraint(fab.FabricNOSConstraint)
		if err != nil {
			return fmt.Errorf("parsing fabricator NOS constraint: %w", err)
		}

		ags := &agentapi.AgentList{}
		if err := kube.List(ctx, ags); err != nil {
			return fmt.Errorf("listing switch agents: %w", err)
		}
		for _, ag := range ags.Items {
			if ag.Status.LastAppliedGen != ag.Generation {
				return fmt.Errorf("agent %s is not ready", ag.Name) //nolint:err113
			}

			agVersion, err := semver.NewVersion(ag.Status.Version)
			if err != nil {
				return fmt.Errorf("parsing agent %s version: %w", ag.Name, err)
			}

			if !fabAgentConstr.Check(agVersion) {
				return fmt.Errorf("agent %s version %s does not satisfy constraint %s", ag.Name, agVersion, fabAgentConstr) //nolint:err113
			}

			if !isBroadcomSONiC(ag.Spec.SwitchProfile) {
				continue
			}

			nosVersion, err := semver.NewVersion(fab.CleanupFabricNOSVersion(ag.Status.State.NOS.SoftwareVersion))
			if err != nil {
				return fmt.Errorf("parsing agent %s NOS version: %w", ag.Name, err)
			}

			if !fabNOSConstr.Check(nosVersion) {
				return fmt.Errorf("agent %s NOS version %s does not satisfy constraint %s", ag.Name, nosVersion, fabNOSConstr) //nolint:err113
			}
		}
	}

	// not starting the upgrade if the running fabric controller isn't done with all objects
	return checkFabricCtrlReady(ctx, kube)
}

// isBroadcomSONiC reports whether the NOS constraint applies to the agent's switch. A missing NOS type counts as
// Broadcom SONiC, so the check isn't silently skipped.
func isBroadcomSONiC(sp *wiringapi.SwitchProfileSpec) bool {
	return sp == nil || sp.NOSType == "" || slices.Contains(fmeta.NOSTypesSONiCBCM, sp.NOSType)
}

func overridesString(o fabapi.FabOverrides) (string, error) {
	// Semantic treats nil and empty maps as equal
	if apiequality.Semantic.DeepEqual(o, fabapi.FabOverrides{}) {
		return "none", nil
	}

	data, err := json.Marshal(o)
	if err != nil {
		return "", fmt.Errorf("marshaling overrides: %w", err)
	}

	return string(data), nil
}

// handleOverrides applies the overrides mode if the Fabricator overrides don't match the installer ones, as only the
// versions the installer was built with are available. Reset replaces them with the installer ones (none if it has
// none) for the upgrade here and in the cluster in installFabricator.
func (c *ControlUpgrade) handleOverrides() error {
	if apiequality.Semantic.DeepEqual(c.Fab.Spec.Overrides, c.BundleOverrides) {
		return nil
	}

	overrides, err := overridesString(c.Fab.Spec.Overrides)
	if err != nil {
		return err
	}
	bundle, err := overridesString(c.BundleOverrides)
	if err != nil {
		return err
	}

	switch c.Overrides {
	case OverridesAccept:
		slog.Warn("Upgrading with version overrides not matching the installer, they're kept after the upgrade",
			"overrides", overrides, "installer", bundle)
	case OverridesReset:
		slog.Warn("Resetting version overrides to the installer ones", "overrides", overrides, "installer", bundle)

		c.Fab.Spec.Overrides = c.BundleOverrides
		if err := c.Fab.CalculateVersions(fab.Versions); err != nil {
			return fmt.Errorf("calculating versions: %w", err)
		}
		c.setOverrides = true
	case OverridesReject:
		return fmt.Errorf("fabricator version overrides %s don't match the installer ones (%s), "+ //nolint:err113
			"use --overrides=%s to keep them or --overrides=%s to reset them to the installer ones",
			overrides, bundle, OverridesAccept, OverridesReset)
	default:
		return fmt.Errorf("unknown overrides mode %q", c.Overrides) //nolint:err113
	}

	return nil
}

// replaceOverrides replaces spec.overrides of the Fabricator as a whole and returns its new generation
func replaceOverrides(ctx context.Context, kube kclient.Client, o fabapi.FabOverrides) (int64, error) {
	value, err := json.Marshal(o)
	if err != nil {
		return 0, fmt.Errorf("marshaling overrides: %w", err)
	}

	// JSON patch add replaces the existing value, while a merge patch would keep the keys missing in the new one
	patch := fmt.Appendf(nil, `[{"op":"add","path":"/spec/overrides","value":%s}]`, value)
	f := &fabapi.Fabricator{Name: comp.FabName, Namespace: comp.FabNamespace}
	if err := kube.Patch(ctx, f, kclient.RawPatch(ktypes.JSONPatchType, patch)); err != nil {
		return 0, fmt.Errorf("setting fabricator overrides: %w", err)
	}

	return f.Generation, nil
}

func (c *ControlUpgrade) uploadAirgap(ctx context.Context, username, password string) error {
	slog.Info("Uploading airgap artifacts")

	regURL, err := comp.RegistryURL(c.Fab)
	if err != nil {
		return fmt.Errorf("getting registry URL: %w", err)
	}

	arts := slices.Clone(AirgapArtifactsBase)
	if c.Fab.Spec.Config.Gateway.Enable {
		arts = append(arts, AirgapArtifactsGateway...)
	}
	airgapArts, err := comp.CollectArtifacts(c.Fab, arts...)
	if err != nil {
		return fmt.Errorf("collecting airgap artifacts: %w", err)
	}

	backoff := wait.Backoff{
		Steps:    17,
		Duration: 500 * time.Millisecond,
		Factor:   1.5,
		Jitter:   0.1,
	}

	for ref, version := range airgapArts {
		slog.Debug("Uploading airgap artifact", "ref", ref, "version", version)

		attempt := 0
		if err := retry.OnError(backoff, func(error) bool {
			return true
		}, func() error {
			if attempt > 0 {
				slog.Debug("Retrying uploading airgap artifact", "name", ref, "version", version, "attempt", attempt)
			}

			attempt++

			if err := artificer.UploadOCIArchive(ctx, c.WorkDir, ref, version, regURL, comp.RegPrefix, username, password); err != nil {
				return fmt.Errorf("uploading airgap artifact %q: %w", ref, err)
			}

			return nil
		}); err != nil {
			return fmt.Errorf("retrying uploading airgap artifact %q: %w", ref, err)
		}
	}

	return nil
}

func (c *ControlUpgrade) preCacheZot(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	slog.Info("Pre-caching Zot image")

	repo, err := zot.ImageURL(c.Fab)
	if err != nil {
		return fmt.Errorf("getting zot image URL: %w", err)
	}
	img := repo + ":" + string(zot.Version(c.Fab))

	slog.Debug("Pre-caching", "image", img)

	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("waiting to retry running crictl: %w", ctx.Err())
			case <-time.After(15 * time.Second):
			}
		}

		cmd := exec.CommandContext(ctx, "/opt/bin/k3s", "crictl", "pull", img)
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "crictl: ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "crictl: ")

		if err := cmd.Run(); err != nil {
			slog.Debug("Failed to pre-cache Zot image", "image", img, "attempt", attempt, "err", err)

			if attempt >= 10 {
				return fmt.Errorf("running crictl pull: %w", err)
			}

			continue
		}

		break
	}

	return nil
}

func (c *ControlUpgrade) installFabricator(ctx context.Context, kube kclient.Client, installConfig bool) error {
	slog.Info("Installing fabricator")

	if err := comp.EnforceKubeInstall(ctx, kube, c.Fab, f8r.Install); err != nil {
		return fmt.Errorf("enforcing fabricactor install: %w", err)
	}

	// set along with the controller upgrade, the waits below make sure the new controller applied them
	minGen := int64(0)
	if c.setOverrides {
		gen, err := replaceOverrides(ctx, kube, c.Fab.Spec.Overrides)
		if err != nil {
			return err
		}
		minGen = gen
	}

	repo, err := comp.ImageURL(c.Fab, f8r.CtrlRef)
	if err != nil {
		return fmt.Errorf("getting image URL for %q: %w", f8r.CtrlRef, err)
	}
	image := repo + ":" + string(c.Fab.Status.Versions.Fabricator.Controller)

	slog.Debug("Expected fabricator-ctrl", "image", image)

	if err := waitKube(ctx, kube, "fabricator-ctrl", comp.FabNamespace,
		&comp.Deployment{}, func(obj *comp.Deployment) (bool, error) {
			for _, c := range obj.Spec.Template.Spec.Containers {
				if c.Image != image {
					return false, nil
				}
			}

			if obj.Status.UpdatedReplicas == 0 {
				return false, nil
			}

			for _, cond := range obj.Status.Conditions {
				if cond.Type == comp.DeploymentAvailable && cond.Status == comp.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		}); err != nil {
		return fmt.Errorf("waiting for fabricator-ctrl ready: %w", err)
	}

	// TODO remove if it'll be managed by control agent?
	if err := installFile(f8r.CtlBinName, filepath.Join(f8r.BinDir, f8r.CtlDestBinName), 0o755); err != nil {
		return fmt.Errorf("copying hhfabctl bin: %w", err)
	}

	if installConfig {
		// TODO only install control node if it's not the first one and we're joining the cluster
		if err := comp.EnforceKubeInstall(ctx, kube, c.Fab, f8r.InstallFabAndControl(c.Control)); err != nil {
			return fmt.Errorf("installing fabricator config and control nodes: %w", err)
		}

		if err := comp.EnforceKubeInstall(ctx, kube, c.Fab, f8r.InstallNodes(c.Nodes)); err != nil {
			return fmt.Errorf("installing fabricator nodes: %w", err)
		}
	}

	slog.Info("Waiting for fabricator applied")

	version := string(c.Fab.Status.Versions.Fabricator.Controller)
	if err := waitKube(ctx, kube, comp.FabName, comp.FabNamespace,
		&fabapi.Fabricator{}, func(obj *fabapi.Fabricator) (bool, error) {
			for _, cond := range obj.Status.Conditions {
				if obj.Status.LastAppliedController != version || obj.Status.LastAppliedGen < minGen {
					return false, nil
				}
				if cond.Type == fabapi.ConditionApplied && cond.Status == kmetav1.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		}); err != nil {
		return fmt.Errorf("waiting for fabricator applied: %w", err)
	}

	slog.Info("Waiting for fabricator ready, may take 2-5 minutes")

	if err := waitKube(ctx, kube, comp.FabName, comp.FabNamespace,
		&fabapi.Fabricator{}, func(obj *fabapi.Fabricator) (bool, error) {
			for _, cond := range obj.Status.Conditions {
				if obj.Status.LastAppliedController != version || obj.Status.LastAppliedGen < minGen {
					return false, nil
				}
				if time.Since(obj.Status.LastStatusCheck.Time) > 2*time.Minute {
					return false, nil
				}
				if cond.Type == fabapi.ConditionReady && cond.Status == kmetav1.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		}); err != nil {
		return fmt.Errorf("waiting for fabricator ready: %w", err)
	}

	return nil
}

// checkFabricCtrlReady makes sure the running fabric controller refreshed all objects with its defaults and is ready.
// Only failing to get it is retried, not it being unready.
func checkFabricCtrlReady(ctx context.Context, kube kclient.Reader) error {
	fc := &fcintapi.FabricController{}
	if err := retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return !kapierrors.IsNotFound(err)
	}, func() error {
		return kube.Get(ctx, kclient.ObjectKey{Name: fcintapi.FabricControllerName, Namespace: comp.FabNamespace}, fc)
	}); err != nil {
		return fmt.Errorf("getting fabric controller: %w", err)
	}

	if !fc.IsReady(fc.Status.Version) {
		return fmt.Errorf("fabric controller %s is not ready, initialized %q, error %q", fc.Status.Version, fc.Status.InitializedVersion, fc.Status.Error) //nolint:err113
	}

	return nil
}

func (c *ControlUpgrade) installFabricCtl() error {
	slog.Info("Installing kubectl-fabric")

	// TODO remove if it'll be managed by control agent?
	if err := installFile(fabric.CtlBinName, filepath.Join(fabric.BinDir, fabric.CtlDestBinName), 0o755); err != nil {
		return fmt.Errorf("copying fabricctl bin: %w", err)
	}

	return nil
}

func (c *ControlUpgrade) setupFirewall(ctx context.Context) error {
	slog.Info("Configuring nftables")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Write the rules file. Ignition creates the parent dir on fresh installs;
	// on upgrade we must ensure it exists ourselves before writing.
	nftRulesContents, err := renderNftablesRules(c.Control.Spec.External.Interface)
	if err != nil {
		return fmt.Errorf("rendering nftables rules file: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(nftablesRulesFilePath), 0o755); err != nil {
		return fmt.Errorf("creating nftables rules dir: %w", err)
	}
	if err := os.WriteFile(nftablesRulesFilePath, []byte(nftRulesContents), 0o600); err != nil {
		return fmt.Errorf("writing nftables rules: %w", err)
	}

	nftUnitFile, err := renderNftablesSystemdUnit()
	if err != nil {
		return fmt.Errorf("rendering nftables service unit: %w", err)
	}
	if err := os.WriteFile(nftUnitFilePath, []byte(nftUnitFile), 0o600); err != nil {
		return fmt.Errorf("writing nftables service unit: %w", err)
	}

	cmd := exec.CommandContext(ctx, "systemctl", "daemon-reload")
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("error on systemctl daemon-reload: %w", err)
	}

	cmd = exec.CommandContext(ctx, "systemctl", "enable", "--now", nftServiceName)
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("error on systemctl enable --now %s: %w", nftServiceName, err)
	}

	return nil
}

func (c *ControlUpgrade) installSSHConfig() error {
	// We do not support making changes and doing upgrades in the same step
	// So this configuration comes from the running instance, and changing
	// NoPassAuth on it takes effect with the next upgrade.
	fileContents, err := renderSSHDConfig(c.Fab.Spec.Config.Control.NoPassAuth)
	if err != nil {
		return fmt.Errorf("rendering sshd config: %w", err)
	}

	if err := os.WriteFile(sshdConfigPath, []byte(fileContents+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing ssh config: %w", err)
	}
	// There is no need to reload the sshd. flatcar linux uses socket activation for sshd
	// which is similar to inetd mode. Each new ssh connection reads the configuration files on start
	// So the next connection will be using the new config after it is written.
	// Restarting existing connections is undesirable in an upgrade context.

	return nil
}

func (c *ControlUpgrade) upgradeK8s(ctx context.Context, kube kclient.Reader) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()

	node := &comp.Node{}
	if err := kube.Get(ctx, kclient.ObjectKey{
		Name: c.Control.Name,
	}, node); err != nil {
		return fmt.Errorf("getting control node: %w", err)
	}

	actual := node.Status.NodeInfo.KubeletVersion
	desired := k3s.KubeVersion(c.Fab)
	upgrade := actual != desired

	// The server config is only written at install otherwise, so a release that
	// changes it would never reach an upgraded cluster. Render it every time
	// and restart k3s for it if it changed, even with no new k3s to install.
	cfg, err := k3s.ServerConfig(c.Fab, c.Control)
	if err != nil {
		return fmt.Errorf("generating k3s config: %w", err)
	}
	cfgChanged, err := updateConfigFile(k3s.ConfigPath, cfg)
	if err != nil {
		return fmt.Errorf("updating k3s config: %w", err)
	}

	if !upgrade && !cfgChanged {
		slog.Info("System already running desired K8s version and config", "version", desired)

		return nil
	}

	if cfgChanged {
		slog.Warn("K3s config updated, any local changes to it are replaced", "path", k3s.ConfigPath, "dropIns", k3s.ConfigDropInDir)
	}

	if upgrade {
		slog.Info("Upgrading K8s", "from", actual, "to", desired)

		if err := installFile(k3s.BinName, filepath.Join(k3s.BinDir, k3s.BinName), 0o755); err != nil {
			return fmt.Errorf("copying k3s bin: %w", err)
		}

		if err := os.MkdirAll(k3s.ImagesDir, 0o755); err != nil {
			return fmt.Errorf("creating k3s images dir %q: %w", k3s.ImagesDir, err)
		}

		if err := installFile(k3s.AirgapName, filepath.Join(k3s.ImagesDir, k3s.AirgapName), 0o644); err != nil {
			return fmt.Errorf("copying k3s airgap: %w", err)
		}
	} else {
		slog.Info("Restarting K8s to apply the updated config", "version", desired)
	}

	slog.Debug("Restarting K3s")

	cmd := exec.CommandContext(ctx, "systemctl", "restart", k3s.ServerServiceName) //nolint:gosec
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restarting k3s: %w", err)
	}

	slog.Info("Waiting for K8s node ready with new version", "version", desired)

	if err := waitKube(ctx, kube, c.Control.Name, "",
		&comp.Node{}, func(node *comp.Node) (bool, error) {
			if node.Status.NodeInfo.KubeletVersion != desired {
				return false, nil
			}

			for _, cond := range node.Status.Conditions {
				if cond.Type == comp.NodeReady && cond.Status == comp.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		}); err != nil {
		return fmt.Errorf("waiting for k8s node ready: %w", err)
	}

	slog.Debug("K8s node ready with new version", "version", desired)

	slog.Debug("Waiting for registry after K8s upgrade")

	// make sure registry is ready after K8s upgrade and up for at least a minute
	for range 2 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting before registry check after upgrade: %w", ctx.Err())
		case <-time.After(30 * time.Second):
		}

		if err := c.waitRegistry(ctx, kube); err != nil {
			return fmt.Errorf("waiting for registry after k8s upgrade: %w", err)
		}
	}

	slog.Debug("Registry ready after K8s upgrade")

	return nil
}

// installVLABVirtioNames writes the VLAB-only virtio NIC naming rule an install
// gets from its ignition, so upgrades keep it current. It matches only VLAB
// VMs, so writing it anywhere else changes nothing.
func installVLABVirtioNames() error {
	if err := os.MkdirAll(filepath.Dir(flatcar.VLABVirtioNamesLinkPath), 0o755); err != nil {
		return fmt.Errorf("creating %q: %w", filepath.Dir(flatcar.VLABVirtioNamesLinkPath), err)
	}

	changed, err := updateConfigFile(flatcar.VLABVirtioNamesLinkPath, flatcar.VLABVirtioNamesLink)
	if err != nil {
		return fmt.Errorf("writing VLAB virtio NIC naming: %w", err)
	}
	if changed {
		slog.Debug("Installed VLAB virtio NIC naming", "path", flatcar.VLABVirtioNamesLinkPath)
	}

	return nil
}

// updateConfigFile writes content to path unless it already holds exactly
// that, reporting whether it wrote. A missing file counts as changed.
func updateConfigFile(path, content string) (bool, error) {
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("reading %q: %w", path, err)
	}
	if err == nil && string(current) == content {
		return false, nil
	}

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // same mode the install writes it with
		return false, fmt.Errorf("writing %q: %w", path, err)
	}

	return true, nil
}

func (c *ControlUpgrade) installK9s() error {
	configDirPath := filepath.Join(k9s.HomeConfigDir, k9s.ConfigDir)
	if err := os.MkdirAll(configDirPath, 0o755); err != nil {
		return fmt.Errorf("creating k9s config dir %q: %w", configDirPath, err)
	}

	configPath := filepath.Join(configDirPath, k9s.ConfigFile)
	if err := os.WriteFile(configPath, k9s.Config, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing k9s config file %q: %w", k9s.ConfigFile, err)
	}

	pluginsPath := filepath.Join(configDirPath, k9s.PluginsFile)
	if err := os.WriteFile(pluginsPath, k9s.Plugins, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing k9s plugins file %q: %w", k9s.PluginsFile, err)
	}

	for _, path := range []string{
		k9s.HomeConfigDir,
		configDirPath,
		configPath,
		pluginsPath,
	} {
		if err := os.Chown(path, k9s.UserID, k9s.GroupID); err != nil {
			return fmt.Errorf("chown path %q: %w", path, err)
		}
	}

	if err := installFile(k9s.BinName, filepath.Join(k3s.BinDir, k9s.BinName), 0o755); err != nil {
		return fmt.Errorf("copying k9s bin: %w", err)
	}

	return nil
}

func (c *ControlUpgrade) waitRegistry(ctx context.Context, kube kclient.Reader) error {
	regURL, err := comp.RegistryURL(c.Fab)
	if err != nil {
		return fmt.Errorf("getting registry URL: %w", err)
	}

	caCM := coreapi.ConfigMap{}
	attempt := 0
	if err := retry.OnError(wait.Backoff{
		Steps:    17,
		Duration: 500 * time.Millisecond,
		Factor:   1.5,
		Jitter:   0.1,
	}, func(_ error) bool { return true }, func() error {
		if attempt > 0 {
			slog.Debug("Retrying getting CA", "attempt", attempt)
		}

		attempt++

		if err := kube.Get(ctx, kclient.ObjectKey{
			Namespace: comp.FabNamespace,
			Name:      comp.FabCAConfigMap,
		}, &caCM); err != nil {
			return fmt.Errorf("getting CA config map: %w", err)
		}

		return nil
	}); err != nil {
		return fmt.Errorf("retrying getting ca: %w", err)
	}

	if caCM.Data == nil || caCM.Data[comp.FabCAConfigMapKey] == "" {
		return errors.New("CA config map missing data") //nolint:err113
	}

	if err := waitURL(ctx, "https://"+regURL+"/v2/_catalog", caCM.Data[comp.FabCAConfigMapKey]); err != nil {
		return fmt.Errorf("waiting for zot endpoint: %w", err)
	}

	return nil
}
