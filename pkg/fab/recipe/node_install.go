// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.githedgehog.com/fabric/pkg/util/logutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/artificer"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/fab/comp/f8r"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/fab/comp/gateway"
	"go.githedgehog.com/fabricator/pkg/fab/comp/k3s"
	coreapi "k8s.io/api/core/v1"
)

const (
	dropVXLANService  = "hh-drop-vxlan.service"
	dropVXLANUnitPath = "/etc/systemd/system/" + dropVXLANService
)

type NodeInstallUpgrade struct {
	WorkDir string
	Yes     bool
	Fab     fabapi.Fabricator
	Node    fabapi.FabNode
}

func (c *NodeInstallUpgrade) Run(ctx context.Context, upgrade bool) error {
	mode := "install"
	if upgrade {
		mode = "upgrade"
	}
	slog.Info("Running node "+mode, "name", c.Node.Name, "roles", c.Node.Spec.Roles)

	checkGateway := false
	var kernelArgs []string
	var pages1G, pages2M int
	if slices.Contains(c.Node.Spec.Roles, fabapi.NodeRoleGateway) {
		var err error
		if pages1G, pages2M, err = c.Node.HugePages(); err != nil {
			return fmt.Errorf("gateway hugepages: %w", err)
		}
		kernelArgs = gateway.KernelArgs(pages1G, pages2M)

		ubuntu, err := isUbuntu()
		if err != nil {
			return fmt.Errorf("checking os: %w", err)
		}
		if ubuntu {
			slog.Warn("Skipping gateway kernel args and hugepages checks on ubuntu, make sure they're set", "args", kernelArgs)
		}
		checkGateway = !ubuntu
	}

	if checkGateway {
		if err := ensureKernelArgs(ctx, gateway.KernelArgKeys, kernelArgs); err != nil {
			return fmt.Errorf("ensuring kernel args: %w", err)
		}

		if err := checkIOMMU(sysClassIOMMU); err != nil {
			return err
		}
	}

	if err := checkIfaceAddresses(c.Node.Spec.Management.Interface,
		string(c.Node.Spec.Management.IP),
	); err != nil {
		return fmt.Errorf("checking management addresses: %w", err)
	}

	// TODO dedup
	slog.Info("Wait for registry on control node(s)")

	regURL, err := comp.RegistryURL(c.Fab)
	if err != nil {
		return fmt.Errorf("getting registry URL: %w", err)
	}

	if err := waitURL(ctx, "https://"+regURL+"/v2/_catalog", ""); err != nil {
		return fmt.Errorf("waiting for zot endpoint: %w", err)
	}

	controlVIP, err := c.Fab.Spec.Config.Control.VIP.Parse()
	if err != nil {
		return fmt.Errorf("parsing control VIP: %w", err)
	}

	if err := setupTimesync(ctx, controlVIP.Addr().String()); err != nil {
		return fmt.Errorf("setting up timesync: %w", err)
	}

	// kubelet only advertises the hugepages available when it starts, joining k8s (re)starts it
	if checkGateway {
		if err := checkHugePages(1<<20, pages1G); err != nil { // 1G
			return err
		}
		if err := checkHugePages(2<<10, pages2M); err != nil { // 2M
			return err
		}
	}

	if err := c.joinK8s(ctx); err != nil {
		return fmt.Errorf("joining k8s cluster: %w", err)
	}

	if err := installToolbox(ctx, c.Fab); err != nil {
		return fmt.Errorf("installing toolbox: %w", err)
	}

	if slices.Contains(c.Node.Spec.Roles, fabapi.NodeRoleGateway) {
		// TODO remove after dataplane takes care of it
		if err := c.prepForDataplane(ctx); err != nil {
			return fmt.Errorf("preparing node for dataplane: %w", err)
		}

		if err := c.enableLLDPOnAllEther(ctx); err != nil {
			return fmt.Errorf("enabling LLDP on all ether interfaces: %w", err)
		}
	}

	if upgrade {
		if err := maskSystemdSysupdate(ctx, c.WorkDir); err != nil {
			return fmt.Errorf("maskSystemdSysupdate service: %w", err)
		}

		if err := installVLABVirtioNames(); err != nil {
			return err
		}

		if err := upgradeFlatcar(ctx, string(flatcar.Version(c.Fab)), c.Yes); err != nil {
			return fmt.Errorf("upgrading Flatcar: %w", err)
		}
	}

	slog.Info("Node " + mode + " completed")

	return nil
}

// TODO dedup with contol node's k3s install
func (c *NodeInstallUpgrade) joinK8s(ctx context.Context) error {
	slog.Info("Joining k8s cluster")

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if err := installFile(k3s.BinName, filepath.Join(k3s.BinDir, k3s.BinName), 0o755); err != nil {
		return fmt.Errorf("copying k3s bin: %w", err)
	}

	if err := os.MkdirAll(k3s.ImagesDir, 0o755); err != nil {
		return fmt.Errorf("creating k3s images dir %q: %w", k3s.ImagesDir, err)
	}

	if err := installFile(k3s.AirgapName, filepath.Join(k3s.ImagesDir, k3s.AirgapName), 0o644); err != nil {
		return fmt.Errorf("copying k3s airgap: %w", err)
	}

	nodeConfigRef, err := comp.ImageURL(c.Fab, f8r.NodeConfigRef)
	if err != nil {
		return fmt.Errorf("getting node config image URL: %w", err)
	}

	if err := artificer.InstallOCIArchive(ctx, ".", f8r.NodeConfigRef,
		c.Fab.Status.Versions.Fabricator.NodeConfig,
		filepath.Join(k3s.ImagesDir, f8r.NodeConfigAirgapName),
		nodeConfigRef+":"+string(c.Fab.Status.Versions.Fabricator.NodeConfig),
	); err != nil {
		// error is hardcoded in the lib and so we can't match it
		if strings.Contains(err.Error(), "docker-archive doesn't support modifying existing images") {
			slog.Warn("Node config airgap image already loaded, skipping")
		} else {
			return fmt.Errorf("installing node config airgap image: %w", err)
		}
	}

	if err := os.MkdirAll(k3s.ConfigDir, 0o755); err != nil {
		return fmt.Errorf("creating k3s config dir %q: %w", k3s.ConfigPath, err)
	}

	k3sCfg, err := k3s.AgentConfig(c.Fab, c.Node)
	if err != nil {
		return fmt.Errorf("k3s config: %w", err)
	}
	if err := os.WriteFile(k3s.ConfigPath, []byte(k3sCfg), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing file %q: %w", k3s.ConfigPath, err)
	}

	k3sInstall := "./" + k3s.InstallName
	if err := os.Chmod(k3sInstall, 0o755); err != nil { //nolint:gosec // executable script
		return fmt.Errorf("chmod k3s install: %w", err)
	}

	controlVIP, err := c.Fab.Spec.Config.Control.VIP.Parse()
	if err != nil {
		return fmt.Errorf("parsing control VIP: %w", err)
	}

	args := []string{}
	for _, role := range c.Node.Spec.Roles {
		args = append(args,
			"--node-label", fabapi.RoleLabelKey(role)+"="+fabapi.RoleLabelValue,
			"--node-taint", fabapi.RoleTaintKey(role)+":"+string(coreapi.TaintEffectNoExecute),
		)
	}

	slog.Debug("Running k3s install")
	cmd := exec.CommandContext(ctx, k3sInstall, args...)
	cmd.Env = append(os.Environ(),
		"INSTALL_K3S_SKIP_DOWNLOAD=true",
		"INSTALL_K3S_BIN_DIR=/opt/bin",
		fmt.Sprintf("K3S_URL=https://%s:%d", controlVIP.Addr().String(), k3s.APIPort),
		"K3S_TOKEN="+c.Fab.Spec.Config.Control.JoinToken,
	)
	cmd.Dir = c.WorkDir
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "k3s: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "k3s: ")

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running k3s install: %w", err)
	}

	return nil
}

func (c *NodeInstallUpgrade) prepForDataplane(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()

	slog.Debug("Dropping VXLAN traffic (4789/udp)")

	if err := os.WriteFile(dropVXLANUnitPath, //nolint:gosec
		[]byte(`
[Unit]
Description=Drop inbound VXLAN (4789/udp)
Wants=network-pre.target
Before=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'iptables -C INPUT -p udp --dport 4789 -j DROP 2>/dev/null || iptables -I INPUT 1 -p udp --dport 4789 -j DROP'
ExecStop=/bin/sh -c 'iptables -D INPUT -p udp --dport 4789 -j DROP || true'

[Install]
WantedBy=multi-user.target
`), 0o644); err != nil {
		return fmt.Errorf("writing drop vxlan unit: %w", err)
	}

	cmd := exec.CommandContext(ctx, "systemctl", "daemon-reload")
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("error on systemctl daemon-reload: %w", err)
	}

	cmd = exec.CommandContext(ctx, "systemctl", "enable", "--now", dropVXLANService)
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("error on systemctl enable --now %s: %w", dropVXLANService, err)
	}

	return nil
}

func (c *NodeInstallUpgrade) enableLLDPOnAllEther(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()

	slog.Debug("Enabling LLDP on all ether interfaces")

	if err := os.WriteFile("/etc/systemd/network/90-lldp.network", //nolint:gosec
		[]byte(`# Enable LLDP on all ether interfaces
[Match]
Name=*
Type=ether
Driver=!veth
Kind=!*

[Network]
KeepConfiguration=yes
DHCP=no
IPv6AcceptRA=no
IPv6SendRA=no
LinkLocalAddressing=no
LLDP=yes
EmitLLDP=yes
`), 0o644); err != nil {
		return fmt.Errorf("writing 90-lldp.network: %w", err)
	}

	cmd := exec.CommandContext(ctx, "networkctl", "reload")
	cmd.Dir = c.WorkDir
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "networkctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "networkctl: ")

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running networkctl reload: %w", err)
	}

	return nil
}

// waitForDocker blocks until the docker daemon answers or the context is done. Docker is socket activated, but it can
// still refuse connections while it starts, so the toolbox commands wait for it instead of failing on the first call.
func waitForDocker(ctx context.Context) error {
	for {
		cmd := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "docker-version: ")
		err := cmd.Run()
		if err == nil {
			return nil
		}

		slog.Debug("Waiting for docker", "err", err)

		select {
		case <-ctx.Done():
			return fmt.Errorf("docker still unreachable: %w (last error: %w)", ctx.Err(), err)
		case <-time.After(2 * time.Second):
		}
	}
}

// logDockerDiagnostics logs the state of the docker units into the install output, which is the only place that
// survives a failed install: the VM is usually gone before the show-tech can be collected.
func logDockerDiagnostics(ctx context.Context) {
	// the install context may already be expired, which is usually why this runs
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	for _, args := range [][]string{
		{"systemctl", "status", "--no-pager", "-l", "docker.socket", "docker.service", "containerd.service"},
		{"journalctl", "-b", "--no-pager", "-o", "short-precise", "-u", "docker.socket", "-u", "docker.service", "-u", "containerd.service", "-u", "systemd-sysext.service"},
		{"systemd-sysext", "status"},
		{"ls", "-l", "/var/run/docker.sock"},
	} {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec
		cmd.Stdout = logutil.NewSink(ctx, slog.Warn, "diag-"+args[0]+": ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Warn, "diag-"+args[0]+": ")
		// failing is expected here, e.g. systemctl status exits non-zero for inactive units
		_ = cmd.Run()
	}
}

func installToolbox(ctx context.Context, f fabapi.Fabricator) error {
	if ubuntu, err := isUbuntu(); err == nil && ubuntu {
		// TODO do something on ubuntu
		slog.Warn("Skipping toolbox on ubuntu")

		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	image, err := flatcar.ToolboxImageURL(f)
	if err != nil {
		return fmt.Errorf("getting toolbox image URL: %w", err)
	}

	slog.Info("Installing toolbox", "image", image)

	if err := waitForDocker(ctx); err != nil {
		logDockerDiagnostics(ctx)

		return fmt.Errorf("waiting for docker: %w", err)
	}

	// the archive is tagged as latest, tag it as the versioned registry image so it can be pulled if missing
	archiveImage := flatcar.ToolboxImage + ":" + flatcar.ToolboxTag
	for _, args := range [][]string{{"load", "-i", flatcar.ToolboxArchiveBin}, {"tag", archiveImage, image}, {"rmi", archiveImage}} {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "docker-"+args[0]+": ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "docker-"+args[0]+": ")
		if err := cmd.Run(); err != nil {
			logDockerDiagnostics(ctx)

			return fmt.Errorf("docker %s: %w", args[0], err)
		}
	}

	repo := strings.TrimSuffix(image, ":"+string(flatcar.ToolboxVersion(f)))
	out, err := exec.CommandContext(ctx, "docker", "images", repo, "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		return fmt.Errorf("listing toolbox images: %w", err)
	}
	for old := range strings.Lines(string(out)) {
		old = strings.TrimSpace(old)
		if old == "" || old == image {
			continue
		}

		// not fatal: it may be in use by a running toolbox
		cmd := exec.CommandContext(ctx, "docker", "rmi", old)
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "docker-rmi: ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "docker-rmi: ")
		if err := cmd.Run(); err != nil {
			slog.Warn("Failed to remove old toolbox image", "image", old, "err", err)
		}
	}

	if err := os.MkdirAll(filepath.Dir(flatcar.ToolboxEnvPath), 0o755); err != nil {
		return fmt.Errorf("creating toolbox env dir: %w", err)
	}
	if err := os.WriteFile(flatcar.ToolboxEnvPath, []byte(flatcar.ToolboxEnv(image)), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing toolbox env: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(flatcar.HHToolboxPath), 0o755); err != nil {
		return fmt.Errorf("creating toolbox script dir: %w", err)
	}
	if err := os.WriteFile(flatcar.HHToolboxPath, flatcar.HHToolbox, 0o755); err != nil { //nolint:gosec // executable script
		return fmt.Errorf("writing toolbox script: %w", err)
	}

	if err := os.WriteFile(flatcar.ToolboxHandoffPath, []byte(flatcar.ToolboxHandoff), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing toolbox handoff: %w", err)
	}

	return nil
}

func maskSystemdSysupdate(ctx context.Context, workDir string) error {
	ctx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()

	run := func(name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = workDir
		sink := logutil.NewSink(ctx, slog.Debug, name+": ")
		cmd.Stdout, cmd.Stderr = sink, sink
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("running %s %s: %w", name, strings.Join(args, " "), err)
		}

		return nil
	}
	systemdCmds := [][]string{
		{"systemctl", "mask", "--now", "systemd-sysupdate.timer"},
		{"systemctl", "mask", "--now", "systemd-sysupdate-reboot.timer"},
		{"systemctl", "mask", "--now", "systemd-sysupdate.service"},
		{"systemctl", "mask", "--now", "systemd-sysupdate-reboot.service"},
		{"systemctl", "reset-failed", "systemd-sysupdate*"},
	}
	for _, cmd := range systemdCmds {
		if err := run(cmd[0], cmd[1:]...); err != nil {
			return err
		}
	}

	return nil
}
