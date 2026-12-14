// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package recipe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/samber/lo"
	"go.githedgehog.com/fabric/pkg/util/logutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/fab/comp/zot"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
)

const (
	InstallLog            = "/var/log/install.log"
	HedgehogDir           = "/opt/hedgehog"
	InstallMarkerFile     = HedgehogDir + "/.install"
	InstallMarkerComplete = "complete"
	// RebootMarkerFile holds the boot id and kernel args the node was rebooted for, until they're applied
	RebootMarkerFile = HedgehogDir + "/.reboot"
)

func DoInstall(ctx context.Context, workDir string, yes bool) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()

	rawMarker, err := os.ReadFile(InstallMarkerFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading install marker: %w", err)
	}
	if err == nil {
		marker := strings.TrimSpace(string(rawMarker))
		if marker == InstallMarkerComplete {
			slog.Info("Node seems to be already installed", "status", marker, "marker", InstallMarkerFile)

			return nil
		}

		slog.Info("Node seems to be partially installed, cleanup and re-run", "status", marker, "marker", InstallMarkerFile)

		return fmt.Errorf("partially installed: %s", marker) //nolint:err113
	}

	cfg, err := LoadConfig(workDir)
	if err != nil {
		return fmt.Errorf("loading recipe config: %w", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("getting hostname: %w", err)
	}

	if cfg.Name != hostname {
		return fmt.Errorf("hostname mismatch: running on %q while installer expects %q", hostname, cfg.Name) //nolint:err113
	}

	if err := os.MkdirAll(HedgehogDir, 0o755); err != nil {
		return fmt.Errorf("creating hedgehog dir %q: %w", HedgehogDir, err)
	}

	switch cfg.Type {
	case TypeControl:
		l := apiutil.NewLoader()
		fabData, err := os.ReadFile(filepath.Join(workDir, FabName))
		if err != nil {
			return fmt.Errorf("reading fab: %w", err)
		}

		if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, fabData); err != nil {
			return fmt.Errorf("loading fab: %w", err)
		}

		f, controls, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient())
		if err != nil {
			return fmt.Errorf("getting fabricator and controls nodes: %w", err)
		}

		if len(controls) != 1 {
			return fmt.Errorf("expected exactly 1 control node, got %d", len(controls)) //nolint:err113
		}

		includeData, err := os.ReadFile(filepath.Join(workDir, IncludeName))
		if err != nil {
			return fmt.Errorf("reading include: %w", err)
		}

		if err := l.LoadAddWiring(ctx, includeData); err != nil {
			return fmt.Errorf("loading include: %w", err)
		}

		regUsers, err := zot.NewUsers()
		if err != nil {
			return fmt.Errorf("generating zot users: %w", err)
		}

		if err := (&ControlInstall{
			ControlUpgrade: &ControlUpgrade{
				WorkDir: workDir,
				Yes:     yes,
				Fab:     f,
				Control: controls[0],
				Nodes:   nodes,
			},
			WorkDir:  workDir,
			Fab:      f,
			Control:  controls[0],
			Include:  l.GetClient(),
			RegUsers: regUsers,
		}).Run(ctx); err != nil {
			return fmt.Errorf("running control install: %w", err)
		}
	case TypeNode:
		l := apiutil.NewLoader()
		fabCfg, err := os.ReadFile(filepath.Join(workDir, FabName))
		if err != nil {
			return fmt.Errorf("reading fab config: %w", err)
		}

		if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, fabCfg); err != nil {
			return fmt.Errorf("loading fab config: %w", err)
		}

		f, _, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient(), fab.GetFabAndNodesOpts{AllowNoControls: true})
		if err != nil {
			return fmt.Errorf("getting fabricator and nodes: %w", err)
		}

		if len(nodes) != 1 {
			return fmt.Errorf("expected exactly 1 node, got %d", len(nodes)) //nolint:err113
		}

		if err := (&NodeInstallUpgrade{
			WorkDir: workDir,
			Fab:     f,
			Node:    nodes[0],
		}).Run(ctx, false); err != nil {
			return fmt.Errorf("running node install: %w", err)
		}
	default:
		return fmt.Errorf("unknown installer type %q", cfg.Type) //nolint:err113
	}

	if err := os.WriteFile(InstallMarkerFile, []byte(InstallMarkerComplete), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing install marker: %w", err)
	}

	return nil
}

func DoUpgrade(ctx context.Context, workDir string, yes, skipChecks bool, overrides OverridesMode) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Minute)
	defer cancel()

	if !slices.Contains(OverridesModes, overrides) {
		return fmt.Errorf("invalid overrides mode %q, expected one of %v", overrides, OverridesModes) //nolint:err113
	}

	rawMarker, err := os.ReadFile(InstallMarkerFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading install marker: %w", err)
	}
	if err == nil {
		marker := strings.TrimSpace(string(rawMarker))
		if marker != InstallMarkerComplete {
			slog.Info("Node seems to be not installed successfully", "status", marker, "marker", InstallMarkerFile)

			return nil
		}
	} else {
		slog.Info("Node seems to be not installed", "marker", InstallMarkerFile)

		return fmt.Errorf("install marker file not found: %w", err)
	}

	cfg, err := LoadConfig(workDir)
	if err != nil {
		return fmt.Errorf("loading recipe config: %w", err)
	}

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("getting hostname: %w", err)
	}

	if cfg.Name != hostname {
		return fmt.Errorf("hostname mismatch: running on %q while upgrader expects %q", hostname, cfg.Name) //nolint:err113
	}

	bundled, nodes, err := loadBundledFab(ctx, workDir)
	if err != nil {
		return err
	}

	switch cfg.Type {
	case TypeControl:
		if err := (&ControlUpgrade{
			WorkDir:         workDir,
			Yes:             yes,
			SkipChecks:      skipChecks,
			Overrides:       overrides,
			BundleOverrides: bundled.Spec.Overrides,
		}).Run(ctx); err != nil {
			return fmt.Errorf("running control upgrade: %w", err)
		}
	case TypeNode:
		if len(nodes) != 1 {
			return fmt.Errorf("expected exactly 1 node, got %d", len(nodes)) //nolint:err113
		}

		if err := (&NodeInstallUpgrade{
			WorkDir: workDir,
			Fab:     bundled,
			Node:    nodes[0],
		}).Run(ctx, true); err != nil {
			return fmt.Errorf("running node upgrade: %w", err)
		}
	default:
		return fmt.Errorf("unknown upgrader type %q", cfg.Type) //nolint:err113
	}

	if err := os.WriteFile(InstallMarkerFile, []byte(InstallMarkerComplete), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing install marker: %w", err)
	}

	return nil
}

// loadBundledFab loads the fab.yaml the installer was built with
func loadBundledFab(ctx context.Context, workDir string) (fabapi.Fabricator, []fabapi.FabNode, error) {
	l := apiutil.NewLoader()
	fabCfg, err := os.ReadFile(filepath.Join(workDir, FabName))
	if err != nil {
		return fabapi.Fabricator{}, nil, fmt.Errorf("reading fab config: %w", err)
	}

	if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, fabCfg); err != nil {
		return fabapi.Fabricator{}, nil, fmt.Errorf("loading fab config: %w", err)
	}

	f, _, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient(), fab.GetFabAndNodesOpts{AllowNoControls: true})
	if err != nil {
		return fabapi.Fabricator{}, nil, fmt.Errorf("getting fabricator and nodes: %w", err)
	}

	return f, nodes, nil
}

func setupTimesync(ctx context.Context, controlVIP string) error {
	if ubuntu, err := isUbuntu(); err == nil && ubuntu {
		// TODO do something on ubuntu
		slog.Warn("Skipping timesync conf on ubuntu")

		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	slog.Info("Setting up timesync")

	// TODO remove if it'll be managed by control agent?

	cfg := []byte(fmt.Sprintf("[Time]\nNTP=%s\n", controlVIP))
	if err := os.WriteFile("/etc/systemd/timesyncd.conf", cfg, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing timesyncd.conf: %w", err)
	}

	cmd := exec.CommandContext(ctx, "systemctl", "restart", "systemd-timesyncd")
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "systemctl: ")
	cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "systemctl: ")

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restarting systemd-timesyncd: %w", err)
	}

	// TODO check `timedatectl timesync-status` output

	return nil
}

func upgradeFlatcar(ctx context.Context, targetVersion string, yes bool) error {
	osRelease, err := readOSRelease()
	if err != nil {
		return err
	}

	switch id := osRelease["ID"]; id {
	case "flatcar":
	case "ubuntu":
		// TODO do something on ubuntu
		slog.Warn("Skipping flatcar upgrade on ubuntu")

		return nil
	default:
		return fmt.Errorf("unsupported os %q, expected flatcar or ubuntu", id) //nolint:err113
	}

	slog.Info("Upgrading Flatcar")

	version := osRelease["VERSION_ID"]
	if version == "" {
		return fmt.Errorf("could not find flatcar version in /etc/os-release") //nolint:err113
	}

	if version == strings.TrimPrefix(targetVersion, "v") {
		slog.Info("System already running desired Flatcar", "version", targetVersion)

		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	applied, err := flatcarUpdateApplied(ctx, targetVersion)
	if err != nil {
		return err
	}
	if applied {
		slog.Info("Flatcar upgrade already applied, reboot pending", "version", targetVersion)
	} else if err := runFlatcarUpdate(ctx, targetVersion); err != nil {
		return err
	}

	reboot := yes
	if !reboot && isatty.IsTerminal(os.Stdout.Fd()) {
		ok, err := askForConfirmation("Do you really want to reboot your system?")
		if err != nil {
			slog.Warn("Failed asking for confirmation, assuming 'no'", "err", err)
		}
		if ok {
			reboot = true
		}
	}

	if reboot {
		slog.Info("Rebooting node")

		cmd := exec.CommandContext(ctx, "reboot")
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "reboot: ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "reboot: ")

		if err := cmd.Run(); err != nil {
			return fmt.Errorf("rebooting: %w", err)
		}

		return nil
	}

	slog.Warn("A reboot is necessary for the changes to take effect")

	return nil
}

// flatcarUpdateApplied reports whether the target version is already applied and waiting for a reboot. A pending
// update to another version is an error, as flatcar-update refuses to run until it's rebooted into or discarded.
func flatcarUpdateApplied(ctx context.Context, targetVersion string) (bool, error) {
	out, err := exec.CommandContext(ctx, "update_engine_client", "-status").Output()
	if err != nil {
		slog.Warn("Failed to get update_engine status, assuming no pending update", "err", err)

		return false, nil
	}

	// same KEY=value format as os-release
	status := parseOSRelease(string(out))
	if status["CURRENT_OP"] != "UPDATE_STATUS_UPDATED_NEED_REBOOT" {
		return false, nil
	}

	pending := status["NEW_VERSION"]
	if strings.TrimPrefix(pending, "v") == strings.TrimPrefix(targetVersion, "v") {
		return true, nil
	}

	// update_engine only keeps the version in memory, it's reset to 0.0.0 on restart
	if pending == "" || pending == "0.0.0" {
		pending = "unknown"
	}

	return false, fmt.Errorf("flatcar %q is applied and pending a reboot, reboot into it and consider re-running", pending) //nolint:err113
}

func runFlatcarUpdate(ctx context.Context, targetVersion string) error {
	slog.Info("Upgrading Flatcar to", "version", targetVersion)

	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			slog.Debug("Retrying upgrading Flatcar", "attempt", attempt)
		}

		cmd := exec.CommandContext(ctx, "flatcar-update", "--to-version", targetVersion, "--to-payload", flatcar.UpdateBinName)
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "flatcar-update: ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "flatcar-update: ")

		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("running flatcar-update: %w", err)

			continue
		}

		lastErr = nil
		slog.Info("Flatcar upgrade completed")

		break
	}
	if lastErr != nil {
		cmd := exec.CommandContext(ctx, "journalctl", "-t", "update_engine", "-n", "100")
		cmd.Stdout = logutil.NewSink(ctx, slog.Debug, "update_engine: ")
		cmd.Stderr = logutil.NewSink(ctx, slog.Debug, "update_engine: ")

		if err := cmd.Run(); err != nil {
			slog.Warn("Failed to print update_engine logs", "err", err)
		}

		return fmt.Errorf("retrying upgrading Flatcar: %w", lastErr)
	}

	return nil
}

func askForConfirmation(s string) (bool, error) {
	reader := bufio.NewReader(os.Stdin)

	for {
		fmt.Fprintf(os.Stdout, "%s [y/n]: ", s)

		response, err := reader.ReadString('\n')
		if err != nil {
			return false, fmt.Errorf("reading response: %w", err)
		}

		response = strings.ToLower(strings.TrimSpace(response))

		if response == "y" || response == "yes" {
			return true, nil
		} else if response == "n" || response == "no" {
			return false, nil
		}
	}
}

func waitURL(ctx context.Context, url string, ca string) error {
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	if ca != "" {
		rootCAs := x509.NewCertPool()
		if !rootCAs.AppendCertsFromPEM([]byte(ca)) {
			return errors.New("failed to append CA cert to rootCAs") //nolint:err113
		}

		baseTransport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: false,
			RootCAs:            rootCAs,
		}
	} else {
		baseTransport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec
		}
	}

	client := &http.Client{
		Transport: baseTransport,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for URL %s: %w", url, ctx.Err())
		case <-time.After(15 * time.Second):
			resp, err := client.Do(req)
			if err != nil {
				slog.Debug("Waiting for URL (not an error)", "reason", err)

				continue
			}
			resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
	}
}

func installFile(src, dst string, mode os.FileMode) error {
	srcF, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("opening %q: %w", src, err)
	}
	defer srcF.Close()

	// write next to dst and rename over it, so a running binary (e.g. open k9s) can be replaced
	tmpF, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temp file for %q: %w", dst, err)
	}
	defer os.Remove(tmpF.Name())
	defer tmpF.Close()

	if _, err := io.Copy(tmpF, srcF); err != nil {
		return fmt.Errorf("copying file %q to %q: %w", src, dst, err)
	}

	if mode == 0 {
		mode = 0o644
	}
	if err := tmpF.Chmod(mode); err != nil {
		return fmt.Errorf("chmod %q: %w", tmpF.Name(), err)
	}

	if err := tmpF.Sync(); err != nil {
		return fmt.Errorf("syncing %q: %w", tmpF.Name(), err)
	}

	if err := tmpF.Close(); err != nil {
		return fmt.Errorf("closing %q: %w", tmpF.Name(), err)
	}

	if err := os.Rename(tmpF.Name(), dst); err != nil {
		return fmt.Errorf("renaming %q to %q: %w", tmpF.Name(), dst, err)
	}

	return nil
}

func checkIfaceAddresses(ifaceName string, expected ...string) error {
	var res error

	for attempt := range 6 {
		if attempt > 0 {
			slog.Debug("Retrying checking addresses in 30 seconds")
			time.Sleep(30 * time.Second)
		}

		if res = func() error {
			iface, err := net.InterfaceByName(ifaceName)
			if err != nil {
				return fmt.Errorf("getting interface %q: %w", ifaceName, err)
			}

			actual := map[string]bool{}
			if addrs, err := iface.Addrs(); err != nil {
				return fmt.Errorf("getting addresses for interface %q: %w", ifaceName, err)
			} else {
				for _, addr := range addrs {
					actual[addr.String()] = true
				}
			}

			slog.Info("Interface addresses", "iface", ifaceName, "expected", expected, "actual", lo.Keys(actual))

			for _, exp := range expected {
				if !actual[exp] {
					return fmt.Errorf("expected address %q not found on interface %q", exp, ifaceName) //nolint:err113
				}
			}

			return nil
		}(); res != nil {
			slog.Warn("Checking addresses failed", "iface", ifaceName, "err", res)
		} else {
			break
		}
	}

	return res
}

//go:embed bashcompletion/profile.sh
var bashCompletionProfileScript []byte

func installBashCompletion(_ context.Context, workDir string, version string) error {
	versionStr := strings.TrimPrefix(version, "v")
	slog.Info("Installing bash-completion", "version", versionStr)

	installDir := "/opt/bash-completion"
	bashCompletionDir := filepath.Join(installDir, "bash_completion.d")

	if err := os.MkdirAll(bashCompletionDir, 0o755); err != nil {
		return fmt.Errorf("creating directory %s: %w", bashCompletionDir, err)
	}

	bashCompletionSrc := filepath.Join(workDir, "bash-completion", "bash_completion")
	bashCompletionDst := filepath.Join(installDir, "bash_completion")
	if err := installFile(bashCompletionSrc, bashCompletionDst, 0o644); err != nil {
		return fmt.Errorf("copying bash_completion file: %w", err)
	}

	compatSrc := filepath.Join(workDir, "bash-completion", "000_bash_completion_compat.bash")
	compatDst := filepath.Join(bashCompletionDir, "000_bash_completion_compat.bash")
	if err := installFile(compatSrc, compatDst, 0o644); err != nil {
		return fmt.Errorf("copying bash_completion.d compat file: %w", err)
	}

	licenseSrc := filepath.Join(workDir, "bash-completion", "COPYING")
	licenseDst := filepath.Join(installDir, "COPYING")
	if err := installFile(licenseSrc, licenseDst, 0o644); err != nil {
		return fmt.Errorf("copying license file: %w", err)
	}

	profilePath := filepath.Join("/etc/profile.d", "bash-completion.sh")
	if err := os.WriteFile(profilePath, bashCompletionProfileScript, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing bash-completion profile script: %w", err)
	}

	slog.Info("Successfully installed bash-completion")

	return nil
}
