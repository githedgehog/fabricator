// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/manifoldco/promptui"
	"github.com/samber/lo"
	dhcpapi "go.githedgehog.com/fabric/api/dhcp/v1beta1"
	"go.githedgehog.com/fabric/api/meta"
	wiringapi "go.githedgehog.com/fabric/api/wiring/v1beta1"
	"go.githedgehog.com/fabric/pkg/hhfctl"
	"go.githedgehog.com/fabric/pkg/util/kubeutil"
	"go.githedgehog.com/fabric/pkg/util/logutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/fab/comp/k3s"
	"go.githedgehog.com/fabricator/pkg/hhfab/pdu"
	"go.githedgehog.com/fabricator/pkg/support"
	"go.githedgehog.com/fabricator/pkg/util/sshutil"
	kmetav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type VLABAccessType string

const (
	VLABAccessSSH       VLABAccessType = "ssh"
	VLABAccessSCP       VLABAccessType = "scp"
	VLABAccessSerial    VLABAccessType = "serial"
	VLABAccessSerialLog VLABAccessType = "serial log"

	// ShowTechOutputDir is the default directory name for show-tech output
	ShowTechOutputDir = "show-tech-output"
)

const unknownErrorReason = "unknown error"

var SSHQuietFlags = []string{
	"-o", "GlobalKnownHostsFile=/dev/null",
	"-o", "UserKnownHostsFile=/dev/null",
	"-o", "StrictHostKeyChecking=no",
	"-o", "LogLevel=ERROR",
	"-o", "IdentitiesOnly=yes",
}

func (c *Config) VLABAccess(ctx context.Context, vlab *VLAB, t VLABAccessType, name, username string, inArgs []string) error {
	if len(inArgs) > 0 && t != VLABAccessSSH && t != VLABAccessSCP {
		return fmt.Errorf("arguments only supported for ssh and scp") //nolint:err113
	}

	if t == VLABAccessSSH && username == "" {
		return fmt.Errorf("username is required") //nolint:err113
	}
	if t != VLABAccessSSH && t != VLABAccessSCP && username != "" {
		return fmt.Errorf("username is only supported for ssh and scp") //nolint:err113
	}

	if err := c.checkForBins(); err != nil {
		return err
	}

	// Get VM and Switch entries from VLAB
	entries, err := c.getVLABEntries(ctx, vlab)
	if err != nil {
		return fmt.Errorf("retrieving VM and switch entries: %w", err)
	}

	if name == "" {
		names := []string{}

		for name := range entries {
			names = append(names, name)
		}

		slices.Sort(names)

		prompt := promptui.Select{
			Label: fmt.Sprintf("Select target for %s:", t),
			Items: names,
			Templates: &promptui.SelectTemplates{
				Label:    "{{ . }}",
				Active:   "\U0001F994 {{ . | cyan }}",
				Inactive: "{{ . | cyan }}",
				Selected: "\U0001F994 {{ . | red | cyan }}",
			},
			Size: 20,
			Searcher: func(input string, index int) bool {
				name := names[index]
				name = strings.ReplaceAll(strings.ToLower(name), " ", "")
				input = strings.ReplaceAll(strings.ToLower(input), " ", "")

				return strings.Contains(name, input)
			},
		}

		selected, _, err := prompt.Run()
		if err != nil {
			return fmt.Errorf("failed to select: %w", err)
		}

		name = names[selected]
	}

	entry, ok := entries[name]
	if !ok {
		return fmt.Errorf("access info not found: %s", name) //nolint:err113
	}

	sudo := false
	cmdName := ""
	var args []string

	switch t {
	case VLABAccessSSH:
		if entry.SSHPort > 0 { //nolint:gocritic
			slog.Info("SSH using local port", "name", name, "port", entry.SSHPort)

			cmdName = VLABCmdSSH
			args = append(slices.Clone(SSHQuietFlags),
				"-p", fmt.Sprintf("%d", entry.SSHPort),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
				"core@127.0.0.1",
			)
		} else if entry.IsSwitch {
			slog.Info("SSH through control node", "name", name, "type", "switch")

			swIP, err := c.getSwitchIP(ctx, name)
			if err != nil {
				return fmt.Errorf("getting switch IP: %w", err)
			}

			proxyCmd := fmt.Sprintf("ssh %s -i %s -W %%h:%%p -p %d core@127.0.0.1",
				strings.Join(SSHQuietFlags, " "),
				filepath.Join(VLABDir, VLABSSHKeyFile),
				getSSHPort(0), // TODO get control node ID
			)

			cmdName = VLABCmdSSH
			args = append(slices.Clone(SSHQuietFlags),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
				"-o", "ProxyCommand="+proxyCmd,
				username+"@"+swIP,
			)
		} else if entry.IsNode {
			slog.Info("SSH through control node", "name", name, "type", "gateway")

			nodeIP, err := c.getNodeIP(ctx, name)
			if err != nil {
				return fmt.Errorf("getting node IP: %w", err)
			}

			proxyCmd := fmt.Sprintf("ssh %s -i %s -W %%h:%%p -p %d core@127.0.0.1",
				strings.Join(SSHQuietFlags, " "),
				filepath.Join(VLABDir, VLABSSHKeyFile),
				getSSHPort(0), // TODO get control node ID
			)

			cmdName = VLABCmdSSH
			args = append(slices.Clone(SSHQuietFlags),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
				"-o", "ProxyCommand="+proxyCmd,
				"core@"+nodeIP,
			)
		} else {
			return fmt.Errorf("SSH not available: %s", name) //nolint:err113
		}

		if len(inArgs) > 0 {
			args = append(args, "PATH=$PATH:/opt/bin "+strings.Join(inArgs, " "))
		}
	case VLABAccessSCP:
		if len(inArgs) < 2 {
			return fmt.Errorf("scp requires source and destination arguments") //nolint:err113
		}

		if username == "" {
			if entry.IsSwitch {
				username = "admin"
			} else {
				username = "core"
			}
		}

		var remoteHost string

		if entry.SSHPort > 0 { //nolint:gocritic
			slog.Info("SCP using local port", "name", name, "port", entry.SSHPort)

			remoteHost = "127.0.0.1"
			cmdName = VLABCmdSCP
			args = append(slices.Clone(SSHQuietFlags),
				"-P", fmt.Sprintf("%d", entry.SSHPort),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
			)
		} else if entry.IsSwitch {
			slog.Info("SCP through control node", "name", name, "type", "switch")

			swIP, err := c.getSwitchIP(ctx, name)
			if err != nil {
				return fmt.Errorf("getting switch IP: %w", err)
			}

			remoteHost = swIP
			proxyCmd := fmt.Sprintf("ssh %s -i %s -W %%h:%%p -p %d core@127.0.0.1",
				strings.Join(SSHQuietFlags, " "),
				filepath.Join(VLABDir, VLABSSHKeyFile),
				getSSHPort(0), // TODO get control node ID
			)

			cmdName = VLABCmdSCP
			args = append(slices.Clone(SSHQuietFlags),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
				"-o", "ProxyCommand="+proxyCmd,
			)
		} else if entry.IsNode {
			slog.Info("SCP through control node", "name", name, "type", "gateway")

			nodeIP, err := c.getNodeIP(ctx, name)
			if err != nil {
				return fmt.Errorf("getting node IP: %w", err)
			}

			remoteHost = nodeIP
			proxyCmd := fmt.Sprintf("ssh %s -i %s -W %%h:%%p -p %d core@127.0.0.1",
				strings.Join(SSHQuietFlags, " "),
				filepath.Join(VLABDir, VLABSSHKeyFile),
				getSSHPort(0), // TODO get control node ID
			)

			cmdName = VLABCmdSCP
			args = append(slices.Clone(SSHQuietFlags),
				"-i", filepath.Join(VLABDir, VLABSSHKeyFile),
				"-o", "ProxyCommand="+proxyCmd,
			)
		} else {
			return fmt.Errorf("SCP not available: %s", name) //nolint:err113
		}

		var hasRemote bool
		for _, arg := range inArgs {
			if strings.HasPrefix(arg, ":") {
				hasRemote = true
				args = append(args, username+"@"+remoteHost+arg)
			} else {
				args = append(args, arg)
			}
		}
		if !hasRemote {
			return fmt.Errorf("scp requires at least one remote path; prefix the remote path with ':' (for example: hhfab vlab scp -n %s :/etc/hostname .)", name) //nolint:err113
		}
	case VLABAccessSerial:
		if entry.SerialSock != "" { //nolint:gocritic
			slog.Info("Serial using local socket", "name", name, "path", entry.SerialSock)

			sudo = true
			cmdName = VLABCmdSocat
			args = []string{
				"-,raw,echo=0,escape=0x1d",
				fmt.Sprintf("unix-connect:%s", entry.SerialSock),
			}
			slog.Info("Use Ctrl+] to escape, if no output try Enter, safe to use Ctrl+C/Ctrl+Z")
		} else if entry.RemoteSerial != "" {
			slog.Info("Remote serial (hardware)", "name", name, "remote", entry.RemoteSerial)

			parts := strings.SplitN(entry.RemoteSerial, ":", 2)
			if len(parts) != 2 {
				return fmt.Errorf("invalid remote serial (expected host:port): %s", entry.RemoteSerial) //nolint:err113
			}

			cmdName = VLABCmdSSH
			args = append(slices.Clone(SSHQuietFlags), "-p", parts[1], parts[0])
			slog.Info("Connected over SSH; use <Enter>~? to list SSH escape commands, safe to use Ctrl+C/Ctrl+Z")
		} else {
			return fmt.Errorf("serial not available: %s", name) //nolint:err113
		}
	case VLABAccessSerialLog:
		if entry.SerialLog != "" {
			slog.Info("Serial log", "name", name, "path", entry.SerialLog)

			cmdName = VLABCmdLess
			args = []string{"-r", entry.SerialLog}
		} else {
			return fmt.Errorf("serial log not available: %s", name) //nolint:err113
		}
	default:
		return fmt.Errorf("unknown access type: %s", t) //nolint:err113
	}

	slog.Debug("Running", "cmd", strings.Join(append([]string{cmdName}, args...), " "))

	if sudo {
		args = append([]string{cmdName}, args...)
		cmdName = VLABCmdSudo
	}

	cmd := exec.CommandContext(ctx, cmdName, args...)
	cmd.Dir = c.WorkDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout

	// Tee ssh's stderr so we can disambiguate the exit-255 case below without
	// hiding stderr from the user.
	var stderrBuf bytes.Buffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderrBuf)

	if err := cmd.Run(); err != nil {
		// OpenSSH returns exit 255 for any non-clean session end: user `~.`,
		// server-initiated close, SONiC idle auto-logout, parent process
		// killed, and also for genuine connect-time failures. The clean cases
		// either print a "Connection to <host>" line on stderr or print
		// nothing (signal kills); the failure cases print specific
		// auth/network/KEX error messages. Treat 255 as clean for the
		// hardware-serial path unless stderr matches a known fatal pattern.
		var exitErr *exec.ExitError
		if t == VLABAccessSerial && entry.RemoteSerial != "" &&
			errors.As(err, &exitErr) && exitErr.ExitCode() == 255 {
			fatal := false
			for _, sig := range []string{
				"Permission denied",
				"ssh: connect to host",
				"ssh: Could not resolve",
				"No route to host",
				"ssh_dispatch_run_fatal",
				"Bad packet length",
			} {
				if strings.Contains(stderrBuf.String(), sig) {
					fatal = true

					break
				}
			}
			if !fatal {
				slog.Info("Serial session ended")

				return nil
			}
		}

		return fmt.Errorf("failed to run command: %w", err)
	}

	return nil
}

type VLABAccessInfo struct {
	SSHPort      uint // local ssh port
	SerialSock   string
	SerialLog    string
	IsSwitch     bool // ssh through control node only
	IsControl    bool // Needed to distinguish VM type in show-tech
	IsServer     bool
	IsNode       bool // ssh through control node only
	IsExternal   bool
	RemoteSerial string // ssh to get serial
}

//go:embed vlabhelpers_reinstall.exp
var reinstallScript string

func (c *Config) prepareReinstallScript() (func(), string, error) {
	dir, err := os.MkdirTemp(c.CacheDir, "vlabhelpers_reinstall-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating temp dir for reinstall script: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) }

	path := filepath.Join(dir, "vlabhelpers_reinstall.exp")
	if err := os.WriteFile(path, []byte(reinstallScript), 0o700); err != nil { //nolint:gosec
		return cleanup, "", fmt.Errorf("failed to write reinstall script: %w", err)
	}

	return cleanup, path, nil
}

const (
	errorConsole = iota + 1
	errorLogin
	errorInstall
	errorHHFab
	errorUnknown
)

var (
	ErrConsole = errors.New("connection to console failed")
	ErrLogin   = errors.New("login to switch failed")
	ErrInstall = errors.New("os install failed")
	ErrHHFab   = errors.New("hhfab vlab serial failed")
	ErrUnknown = errors.New("unknown expect error")
)

func wrapError(switchName string, exitCode int) error {
	var baseErr error
	switch exitCode {
	case errorConsole:
		baseErr = ErrConsole
	case errorLogin:
		baseErr = ErrLogin
	case errorInstall:
		baseErr = ErrInstall
	case errorHHFab:
		baseErr = ErrHHFab
	case errorUnknown:
		baseErr = ErrUnknown
	default:
		return fmt.Errorf("%s: unknown error (exit code: %d)", switchName, exitCode) //nolint:err113
	}

	return fmt.Errorf("%s: %w (error code: %d)", switchName, baseErr, exitCode)
}

func (c *Config) VLABSwitchReinstall(ctx context.Context, opts SwitchReinstallOpts) error {
	start := time.Now()
	slog.Info("Reinstalling switches", "mode", opts.Mode, "switches", opts.Switches)

	_, err := exec.LookPath(VLABCmdExpect)
	if err != nil {
		return fmt.Errorf("required command %q is not available", VLABCmdExpect) //nolint:err113
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	switches := wiringapi.SwitchList{}
	if err := c.Client.List(ctx, &switches); err != nil {
		return fmt.Errorf("failed to list switches: %w", err)
	}

	if len(opts.Switches) > 0 {
		sws := map[string]bool{}
		for _, sw := range switches.Items {
			sws[sw.Name] = true
		}
		for _, sw := range opts.Switches {
			if !sws[sw] {
				return fmt.Errorf("switch not found: %s", sw) //nolint:err113
			}
		}
	}

	selected := []string{}
	cumulus := map[string]bool{}
	for _, sw := range switches.Items {
		if len(opts.Switches) > 0 && !slices.Contains(opts.Switches, sw.Name) {
			continue
		}
		selected = append(selected, sw.Name)

		sp := &wiringapi.SwitchProfile{}
		if err := c.Client.Get(ctx, kclient.ObjectKey{Name: sw.Spec.Profile, Namespace: kmetav1.NamespaceDefault}, sp); err != nil {
			return fmt.Errorf("getting switch profile %q of %s: %w", sw.Spec.Profile, sw.Name, err)
		}
		cumulus[sw.Name] = slices.Contains(meta.NOSTypesCumulus, sp.Spec.NOSType)
	}

	// the agents are in the cluster, not in the wiring
	var kube kclient.Reader
	if opts.WaitReady && slices.Contains(lo.Values(cumulus), true) {
		if kube, _, err = c.clusterFab(ctx); err != nil {
			return err
		}
	}

	// an interrupted reinstall must not leave the switch marked as installed
	for _, name := range selected {
		if err := c.resetHWInstalled(name); err != nil {
			return err
		}
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("getting executable path: %w", err)
	}
	if err := os.Setenv("HHFAB_BIN", self); err != nil {
		return fmt.Errorf("setting HHFAB_BIN env variable: %w", err)
	}

	cleanup, script, err := c.prepareReinstallScript()
	if err != nil {
		if cleanup != nil {
			cleanup()
		}

		return err
	}
	defer cleanup()

	var wg sync.WaitGroup
	var errs []error
	var mu sync.Mutex

	for _, sw := range switches.Items {
		if len(opts.Switches) > 0 && !slices.Contains(opts.Switches, sw.Name) {
			continue
		}

		wg.Add(1)
		go func(sw wiringapi.Switch) {
			defer wg.Done()

			maxAttempts := 3
			var lastErr error

			baseBackoff := 1

			for attempt := 1; attempt <= maxAttempts; attempt++ {
				func() {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()

					args := []string{script, sw.Name}
					if opts.Mode == ReinstallModeReboot {
						args = append(args, opts.SwitchUsername, opts.SwitchPassword)
					}
					if opts.WaitReady {
						args = append(args, "--wait-ready")
					}
					if cumulus[sw.Name] {
						args = append(args, "--cumulus")
					}
					args = append(args, "-v")

					// run via expect, not the script itself: a process forked elsewhere in hhfab while the script was
					// written can still hold it open for writing, and exec of the script then fails with text file busy
					cmd := exec.CommandContext(ctx, VLABCmdExpect, args...)
					cmd.Stdout = logutil.NewSink(ctx, slog.Debug, sw.Name+": ")
					cmd.Stderr = logutil.NewSink(ctx, slog.Debug, sw.Name+": ")

					err := cmd.Run()
					if err == nil {
						lastErr = nil

						return
					}

					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) && (exitErr.ExitCode() == errorConsole || exitErr.ExitCode() == errorInstall) {
						reason := "console connection error, initiating hard reset"
						if exitErr.ExitCode() == errorInstall {
							reason = "install did not complete, initiating hard reset"
						}
						backoffSeconds := baseBackoff * (1 << (attempt - 1))

						slog.Info("Reinstall attempt failed",
							"attempt", attempt,
							"switch", sw.Name,
							"reason", reason,
							"next_retry_delay", fmt.Sprintf("%ds", backoffSeconds))

						powerOpts := SwitchPowerOpts{
							Switches:    []string{sw.Name},
							Action:      pdu.ActionCycle,
							PDUUsername: opts.PDUUsername,
							PDUPassword: opts.PDUPassword,
						}
						if err := c.VLABSwitchPower(ctx, powerOpts); err != nil {
							slog.Error("Failed to perform hard reset for switch", "name", sw.Name, "error", err)
						}

						time.Sleep(time.Second * time.Duration(backoffSeconds))
						lastErr = wrapError(sw.Name, exitErr.ExitCode())

						return
					} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						lastErr = fmt.Errorf("%s: timeout (context deadline exceeded)", sw.Name) //nolint:err113

						return
					}

					backoffSeconds := baseBackoff * (1 << (attempt - 1))
					slog.Info("Reinstall attempt failed, retrying without hard reset",
						"attempt", attempt,
						"switch", sw.Name,
						"error", err,
						"next_retry_delay", fmt.Sprintf("%ds", backoffSeconds))
					time.Sleep(time.Second * time.Duration(backoffSeconds))

					lastErr = fmt.Errorf("%s: %w", sw.Name, err)
				}()

				if lastErr == nil {
					break
				}
			}

			// Cumulus prints no "System is ready", so the script returns at the login prompt and the agent is the readiness
			// signal
			if lastErr == nil && opts.WaitReady && cumulus[sw.Name] {
				slog.Info("Waiting for the Cumulus switch agent", "name", sw.Name)
				if err := c.waitSwitchAgents(ctx, kube, []string{sw.Name}, time.Now()); err != nil {
					lastErr = fmt.Errorf("%s: %w", sw.Name, err)
				}
			}

			if lastErr != nil {
				mu.Lock()
				errs = append(errs, lastErr)
				mu.Unlock()
				slog.Error("Failed to reinstall switch after retries", "name", sw.Name, "error", lastErr)
			} else {
				if opts.WaitReady {
					slog.Info("Switch reinstalled successfully", "name", sw.Name)
					if err := c.setHWInstalled(sw.Name); err != nil {
						slog.Warn("Failed to mark switch installed", "name", sw.Name, "err", err)
					}
				} else {
					slog.Info("Switch placed into NOS Install Mode", "name", sw.Name)
				}
			}
		}(sw)
	}

	if opts.Mode == ReinstallModeHardReset {
		time.Sleep(1 * time.Second)
		if err := c.VLABSwitchPower(ctx, SwitchPowerOpts{
			Switches:    opts.Switches,
			Action:      pdu.ActionCycle,
			PDUUsername: opts.PDUUsername,
			PDUPassword: opts.PDUPassword,
		}); err != nil {
			// the expect script is removed on return, so don't leave the switch goroutines running
			cancel()
			wg.Wait()

			return fmt.Errorf("executing hard-reset on switches: %w", err)
		}
		slog.Info("Switches power cycled")
	}

	wg.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("reinstalling switches: %w", errors.Join(errs...))
	}

	if opts.WaitReady {
		slog.Info("All switches reinstalled successfully", "took", time.Since(start))
	} else {
		slog.Info("All switches placed into NOS Install Mode", "took", time.Since(start))
	}

	return nil
}

func (c *Config) getVLABEntries(ctx context.Context, vlab *VLAB) (map[string]VLABAccessInfo, error) {
	entries := map[string]VLABAccessInfo{}

	// Gather VM entries
	for _, vm := range vlab.VMs {
		sshPort := uint(0)

		if len(vm.NICs) > 0 && strings.Contains(vm.NICs[0], "user,") && (vm.Type == VMTypeControl || vm.Type == VMTypeServer || vm.Type == VMTypeExternal) {
			sshPort = getSSHPort(vm.ID)
		}

		vmDir := filepath.Join(VLABDir, VLABVMsDir, vm.Name)
		entries[vm.Name] = VLABAccessInfo{
			SSHPort:    sshPort,
			SerialSock: filepath.Join(vmDir, VLABSerialSock),
			SerialLog:  filepath.Join(vmDir, VLABSerialLog),
			IsSwitch:   vm.Type == VMTypeSwitch,
			IsServer:   vm.Type == VMTypeServer,
			IsControl:  vm.Type == VMTypeControl,
			IsNode:     vm.Type == VMTypeGateway,
			IsExternal: vm.Type == VMTypeExternal,
		}
	}

	// Gather hardware node entries, ssh only as there is no local serial
	for _, node := range c.hardwareNodes() {
		entries[node.Name] = VLABAccessInfo{
			IsNode: true,
		}
	}

	// Gather switch entries
	switches := wiringapi.SwitchList{}
	if err := c.Client.List(ctx, &switches); err != nil {
		return nil, fmt.Errorf("failed to list switches: %w", err)
	}

	for _, sw := range switches.Items {
		entry := entries[sw.Name]
		entry.RemoteSerial = hhfctl.GetSerialInfo(&sw)
		entry.IsSwitch = true
		entries[sw.Name] = entry
	}

	return entries, nil
}

//go:embed show-tech/server.sh
var serverScript []byte

//go:embed show-tech/control.sh
var controlScript []byte

//go:embed show-tech/switch.sh
var switchScript []byte

//go:embed show-tech/switch-console.exp
var switchConsoleScript string

//go:embed show-tech/server-console.exp
var serverConsoleScript string

//go:embed show-tech/control-console.exp
var controlConsoleScript string

//go:embed show-tech/gateway-console.exp
var gatewayConsoleScript string

//go:embed show-tech/gateway.sh
var gatewayScript []byte

//go:embed show-tech/runner.sh
var runnerScript []byte

//go:embed show-tech/external-switch.sh
var externalSwitchScript []byte

//go:embed show-tech/external.sh
var externalScript []byte

type ShowTechScript struct {
	Scripts map[VMType][]byte
}

func DefaultShowTechScript() ShowTechScript {
	return ShowTechScript{
		Scripts: map[VMType][]byte{
			VMTypeServer:   serverScript,
			VMTypeControl:  controlScript,
			VMTypeSwitch:   switchScript,
			VMTypeGateway:  gatewayScript,
			VMTypeExternal: externalScript,
		},
	}
}

func (c *Config) prepareShowTechConsoleScript() (func(), string, error) {
	dir, err := os.MkdirTemp(c.CacheDir, "vlabhelpers_showtech_console-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating temp dir for show-tech console script: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) }

	path := filepath.Join(dir, "switch-console.exp")
	if err := os.WriteFile(path, []byte(switchConsoleScript), 0o700); err != nil { //nolint:gosec
		return cleanup, "", fmt.Errorf("failed to write show-tech console script: %w", err)
	}

	return cleanup, path, nil
}

func (c *Config) prepareShowTechServerConsoleScript() (func(), string, error) {
	dir, err := os.MkdirTemp(c.CacheDir, "vlabhelpers_showtech_server_console-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating temp dir for server show-tech console script: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) }

	path := filepath.Join(dir, "server-console.exp")
	if err := os.WriteFile(path, []byte(serverConsoleScript), 0o700); err != nil { //nolint:gosec
		return cleanup, "", fmt.Errorf("failed to write server show-tech console script: %w", err)
	}

	return cleanup, path, nil
}

func (c *Config) prepareShowTechVMConsoleScript(vmType, script string) (func(), string, error) {
	dir, err := os.MkdirTemp(c.CacheDir, "vlabhelpers_showtech_"+vmType+"_console-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating temp dir for %s show-tech console script: %w", vmType, err)
	}
	cleanup := func() { os.RemoveAll(dir) }

	path := filepath.Join(dir, vmType+"-console.exp")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec
		cleanup() // Clean up temp dir before returning error

		return nil, "", fmt.Errorf("failed to write %s show-tech console script: %w", vmType, err)
	}

	return cleanup, path, nil
}

type ShowTechOpts struct {
	// If empty, defaults to WorkDir/show-tech-output.
	OutputDir string
}

func (c *Config) VLABShowTech(ctx context.Context, vlab *VLAB, opts ShowTechOpts) error {
	scriptConfig := DefaultShowTechScript()

	outDir := filepath.Join(c.WorkDir, ShowTechOutputDir)
	if opts.OutputDir != "" {
		outDir = opts.OutputDir
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}

	if err := c.collectRunnerShowTech(ctx, outDir); err != nil {
		slog.Warn("Failed to collect runner diagnostics", "err", err)
	}

	// Get all switches from Kubernetes
	switches := wiringapi.SwitchList{}
	if err := c.Client.List(ctx, &switches); err != nil {
		slog.Warn("Failed to list switches", "err", err)
	}

	// Build hostname→IP map from DHCPSubnet status for peer server ping injection.
	// DHCP leases are runtime state, so read them from the live cluster (c.Client
	// is the in-memory wiring loader and never has them). Best-effort: if the
	// cluster is unreachable, peer pings are simply skipped.
	serverHostIPs := map[string]string{}
	kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)
	if kube, err := kubeutil.NewClient(ctx, kubeconfig, dhcpapi.AddToScheme); err != nil {
		slog.Warn("Failed to create kube client for peer server IPs", "err", err)
	} else {
		dhcpSubnets := &dhcpapi.DHCPSubnetList{}
		if err := kube.List(ctx, dhcpSubnets); err != nil {
			slog.Warn("Failed to list DHCPSubnets for peer server IPs", "err", err)
		} else {
			for _, subnet := range dhcpSubnets.Items {
				for _, alloc := range subnet.Status.Allocated {
					if alloc.Hostname == "" || alloc.IP == "" {
						continue
					}
					serverHostIPs[alloc.Hostname] = alloc.IP
				}
			}
		}
	}

	// Build list of all targets to collect from
	targets := make(map[string]VMType)
	for _, vm := range vlab.VMs {
		if script, ok := scriptConfig.Scripts[vm.Type]; ok && len(script) > 0 {
			targets[vm.Name] = vm.Type
		}
	}
	// Add hardware nodes and all switches (SSH helper will handle VM vs hardware automatically)
	hwNodes := map[string]bool{}
	for _, node := range c.hardwareNodes() {
		hwNodes[node.Name] = true
		targets[node.Name] = VMTypeGateway
	}
	for _, sw := range switches.Items {
		if _, exists := targets[sw.Name]; !exists {
			targets[sw.Name] = VMTypeSwitch
		}
	}

	var wg sync.WaitGroup
	// Buffer for 2 errors per target: show-tech failure + console fallback failure
	errChan := make(chan error, len(targets)*2)

	done := make(chan struct{})
	defer close(done)

	go func() {
		select {
		case <-ctx.Done():
			slog.Warn("Context cancelled, but continuing to collect available diagnostics")
		case <-done:
			return
		}
	}()

	var switchConsoleScriptPath string
	var serverConsoleScriptPath string
	var controlConsoleScriptPath string
	var gatewayConsoleScriptPath string
	if _, err := exec.LookPath(VLABCmdExpect); err == nil {
		if cleanup, path, err := c.prepareShowTechConsoleScript(); err == nil {
			defer cleanup()
			switchConsoleScriptPath = path
		} else {
			slog.Warn("Failed to prepare switch console show-tech script; console fallback disabled", "err", err)
		}
		if cleanup, path, err := c.prepareShowTechServerConsoleScript(); err == nil {
			defer cleanup()
			serverConsoleScriptPath = path
		} else {
			slog.Warn("Failed to prepare server console show-tech script; console fallback disabled", "err", err)
		}
		if cleanup, path, err := c.prepareShowTechVMConsoleScript("control", controlConsoleScript); err == nil {
			defer cleanup()
			controlConsoleScriptPath = path
		} else {
			slog.Warn("Failed to prepare control console show-tech script; console fallback disabled", "err", err)
		}
		if cleanup, path, err := c.prepareShowTechVMConsoleScript("gateway", gatewayConsoleScript); err == nil {
			defer cleanup()
			gatewayConsoleScriptPath = path
		} else {
			slog.Warn("Failed to prepare gateway console show-tech script; console fallback disabled", "err", err)
		}
	} else {
		slog.Warn("Expect not available; console fallback disabled", "err", err)
	}
	switchConsoleMissingCreds := switchConsoleScriptPath != "" && (os.Getenv(VLABEnvSwitchUsername) == "" || os.Getenv(VLABEnvSwitchPassword) == "")
	if switchConsoleMissingCreds {
		switchConsoleScriptPath = ""
	}
	hasServerCredentials := os.Getenv(VLABEnvServerUsername) != "" && os.Getenv(VLABEnvServerPassword) != ""

	// switches reach the control node on its VIP, which depends on the management subnet
	controlPlaneIP := ""
	if vip, err := c.Fab.Spec.Config.Control.VIP.Parse(); err == nil {
		controlPlaneIP = vip.Addr().String()
	} else {
		slog.Warn("Skipping control VIP ping in switch console show-tech", "err", err)
	}

	var successCount atomic.Int32

	// Collect show-tech from all targets
	for name, vmType := range targets {
		wg.Go(func() {
			// SSH helper automatically handles VM vs hardware switches
			ssh, err := c.SSH(ctx, vlab, name)
			allowFallback := vmType == VMTypeSwitch || vmType == VMTypeServer || vmType == VMTypeControl || vmType == VMTypeGateway
			if err != nil && !allowFallback {
				errChan <- fmt.Errorf("getting ssh config for %s: %w", name, err)

				return
			}
			if err != nil && allowFallback {
				slog.Debug("Failed to get ssh config; will try fallback", "name", name, "err", err)
			}

			// Use longer timeout for switches since they can take 5+ minutes
			timeout := 5 * time.Minute
			if vmType == VMTypeSwitch {
				timeout = 10 * time.Minute
			}
			collectionCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			script, ok := scriptConfig.Scripts[vmType]
			var showTechErr error
			if !ok {
				slog.Debug("No show-tech script available for", "name", name, "type", vmType)
			} else {
				if ssh == nil {
					showTechErr = fmt.Errorf("getting ssh config for %s: %w", name, err)
				} else {
					scriptToRun := script
					if vmType == VMTypeServer || vmType == VMTypeExternal {
						var peerIPs []string
						for host, ip := range serverHostIPs {
							if _, ok := targets[host]; ok && host != name {
								peerIPs = append(peerIPs, ip)
							}
						}
						slices.Sort(peerIPs)
						peerIPs = slices.Compact(peerIPs)
						if len(peerIPs) > 0 {
							injection := []byte("PEER_SERVER_IPS='" + strings.Join(peerIPs, " ") + "'\n")
							if nl := bytes.IndexByte(script, '\n'); nl >= 0 {
								scriptToRun = slices.Concat(script[:nl+1], injection, script[nl+1:])
							}
						}
					}
					showTechErr = c.collectShowTech(collectionCtx, name, ssh, scriptToRun, outDir)
				}
			}

			if showTechErr != nil {
				errChan <- fmt.Errorf("collecting show-tech for %s: %w", name, showTechErr)
			} else if ok {
				successCount.Add(1)
			}

			if vmType == VMTypeSwitch && showTechErr != nil {
				if switchConsoleMissingCreds {
					slog.Info("Switch SSH failed; console fallback skipped (credentials not set)",
						"name", name, "env", VLABEnvSwitchUsername+"/"+VLABEnvSwitchPassword)
				} else if switchConsoleScriptPath != "" {
					if err := c.collectSwitchConsoleDiagnostics(ctx, name, showTechErr, outDir, switchConsoleScriptPath, controlPlaneIP); err != nil {
						errChan <- fmt.Errorf("console diagnostics for %s: %w", name, err)
					}
				}
			}
			if vmType == VMTypeServer && serverConsoleScriptPath != "" && showTechErr != nil {
				if err := c.collectServerConsoleDiagnostics(ctx, name, showTechErr, outDir, serverConsoleScriptPath); err != nil {
					errChan <- fmt.Errorf("console fallback for %s: %w", name, err)
				}
			}
			if vmType == VMTypeControl && controlConsoleScriptPath != "" && showTechErr != nil {
				if !hasServerCredentials {
					slog.Info("Control SSH failed; console fallback will only capture visible output (server credentials not set)",
						"name", name, "env", VLABEnvServerUsername+"/"+VLABEnvServerPassword)
				}
				if err := c.collectVMConsoleDiagnostics(ctx, "control", name, showTechErr, outDir, controlConsoleScriptPath); err != nil {
					errChan <- fmt.Errorf("console fallback for %s: %w", name, err)
				}
			}
			if vmType == VMTypeGateway && gatewayConsoleScriptPath != "" && showTechErr != nil && !hwNodes[name] {
				if !hasServerCredentials {
					slog.Info("Gateway SSH failed; console fallback will only capture visible output (server credentials not set)",
						"name", name, "env", VLABEnvServerUsername+"/"+VLABEnvServerPassword)
				}
				if err := c.collectVMConsoleDiagnostics(ctx, "gateway", name, showTechErr, outDir, gatewayConsoleScriptPath); err != nil {
					errChan <- fmt.Errorf("console fallback for %s: %w", name, err)
				}
			}
		})
	}

	wg.Wait()
	close(errChan)

	errs := lo.ChannelToSlice(errChan)

	if successCount.Load() == 0 {
		return fmt.Errorf("failed to collect any diagnostics: %v", errs) //nolint:err113
	}

	if len(errs) > 0 {
		slog.Warn("Some diagnostics collection failed",
			"success_count", successCount.Load(),
			"total_count", len(targets),
			"errors", errs)
	}

	// Collect show-tech from a hardware external SONiC switch.
	// All three env vars must be set; management IP is kept out of wiring YAML
	// to avoid exposing internal addresses in public repos.
	extUser := os.Getenv(VLABEnvExternalUsername)
	extPass := os.Getenv(VLABEnvExternalPassword)
	extIP := os.Getenv(VLABEnvExternalMgmtIP)
	if extUser == "" || extPass == "" || extIP == "" {
		slog.Info("External switch env vars not set, skipping external show-tech",
			"env", VLABEnvExternalUsername+"/"+VLABEnvExternalPassword+"/"+VLABEnvExternalMgmtIP)
	} else {
		extSSH := &sshutil.Config{
			Remote:   sshutil.Remote{User: extUser, Host: extIP, Port: 22},
			Password: extPass,
		}
		collCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		if err := c.collectShowTech(collCtx, "external", extSSH, externalSwitchScript, outDir); err != nil {
			slog.Warn("Failed to collect external switch show-tech", "err", err)
		}
		cancel()
	}

	slog.Info("Show tech files saved in", "folder", outDir)

	return nil
}

func (c *Config) VLABSwitchPower(ctx context.Context, opts SwitchPowerOpts) error {
	slog.Info("Power managing switches", "action", opts.Action, "switches", opts.Switches)

	if opts.PDUUsername == "" || opts.PDUPassword == "" {
		return errors.New("PDU credentials required") //nolint:err113
	}

	switches := wiringapi.SwitchList{}
	if err := c.Client.List(ctx, &switches); err != nil {
		return fmt.Errorf("failed to list switches: %w", err)
	}

	if len(opts.Switches) > 0 {
		// unused ones only by name
		switches.Items = append(switches.Items, c.UnusedHW.Switches...)

		sws := map[string]bool{}
		for _, sw := range switches.Items {
			sws[sw.Name] = true
		}

		for _, sw := range opts.Switches {
			if !sws[sw] {
				return fmt.Errorf("switch not found: %s", sw) //nolint:err113
			}
		}
	}

	for _, sw := range switches.Items {
		if len(opts.Switches) > 0 && !slices.Contains(opts.Switches, sw.Name) {
			continue
		}

		if err := powerSwitch(ctx, &sw, opts.Action, opts.PDUUsername, opts.PDUPassword); err != nil {
			return err
		}
	}

	return nil
}

func powerSwitch(ctx context.Context, sw *wiringapi.Switch, action pdu.Action, username, password string) error {
	powerInfo := hhfctl.GetPowerInfo(sw)
	if len(powerInfo) == 0 {
		return fmt.Errorf("no power info found for switch: %s", sw.Name) //nolint:err113
	}

	cycle := []pdu.PDUOutlet{}
	for psuName, url := range powerInfo {
		outletID, err := pdu.ExtractOutletID(url)
		if err != nil {
			return fmt.Errorf("extracting outlet ID from URL %s: %w", url, err)
		}
		pduIP, err := pdu.GetPDUIPFromURL(url)
		if err != nil {
			return fmt.Errorf("extracting PDU IP from URL %s: %w", url, err)
		}

		slog.Info("Calling PDU API", "switch", sw.Name, "psu", psuName, "pduIP", pduIP, "outletID", outletID, "action", action)
		if action == pdu.ActionCycle {
			cycle = append(cycle, pdu.PDUOutlet{PDU: pduIP, ID: outletID})

			continue
		}
		if err := pdu.ControlOutlet(ctx, pduIP, username, password, outletID, action); err != nil {
			return fmt.Errorf("failed to power %s switch %s %s: %w", action, sw.Name, psuName, err)
		}
		if err := pdu.WaitOutlet(ctx, pduIP, username, password, outletID, action); err != nil {
			return fmt.Errorf("checking switch %s %s is powered %s: %w", sw.Name, psuName, action, err)
		}
	}

	if len(cycle) > 0 {
		if err := pdu.CycleOutlets(ctx, username, password, cycle); err != nil {
			return fmt.Errorf("failed to power %s switch %s: %w", action, sw.Name, err)
		}
	}

	return nil
}

func (c *Config) collectShowTech(ctx context.Context, entryName string, ssh *sshutil.Config, script []byte, outputDir string) error {
	// Determine the script for the VM type
	remoteScriptPath := "/tmp/show-tech.sh"
	remoteOutputPath := "/tmp/show-tech.log"

	tmpfile, err := os.CreateTemp("", "script-*")
	if err != nil {
		return fmt.Errorf("creating temporary script file: %w", err)
	}
	defer os.Remove(tmpfile.Name())
	defer tmpfile.Close()

	if _, err := tmpfile.Write(script); err != nil {
		return fmt.Errorf("writing script to temporary file: %w", err)
	}

	if err := tmpfile.Sync(); err != nil {
		return fmt.Errorf("syncing temporary script file: %w", err)
	}

	err = ssh.UploadPath(tmpfile.Name(), remoteScriptPath)
	if err != nil {
		return fmt.Errorf("uploading script to %s: %w", entryName, err)
	}

	// Dedicated clock sample, taken after the upload so an unreachable node fails there as before.
	// The runner's own time right before and after the remote reading brackets the whole SSH call,
	// connection setup included, so the offset is not mixed up with how long collection waited.
	// The deadline bounds the remote command, not the SSH connect (that is SSHTimeout).
	sampleCtx, sampleCancel := context.WithTimeout(ctx, 10*time.Second)
	sampleStart := time.Now()
	sampleOut, _, sampleErr := ssh.Run(sampleCtx, "date -u +%s.%N")
	sampleEnd := time.Now()
	sampleCancel()
	if sampleErr != nil {
		slog.Warn("Clock sample failed", "entry", entryName, "err", sampleErr)
	} else {
		slog.Info("Clock sample", "entry", entryName, "runnerBefore", sampleStart.UTC().Format(time.RFC3339Nano),
			"remoteEpoch", strings.TrimSpace(sampleOut), "runnerAfter", sampleEnd.UTC().Format(time.RFC3339Nano))
	}

	chmodCmd := fmt.Sprintf("chmod +x %s && %s", remoteScriptPath, remoteScriptPath)
	_, stderr, err := ssh.Run(ctx, chmodCmd)
	if err != nil {
		return fmt.Errorf("executing show-tech on %s: %w", entryName, err)
	}

	if stderr != "" {
		slog.Debug("show-tech execution produced stderr", "entry", entryName, "stderr", stderr)
	}

	localFilePath := filepath.Join(outputDir, entryName+"-show-tech.log")
	err = ssh.DownloadPath(remoteOutputPath, localFilePath)
	if err != nil {
		return fmt.Errorf("downloading show-tech output from %s: %w", entryName, err)
	}

	slog.Debug("Show tech collected successfully", "entry", entryName, "output", localFilePath)

	return nil
}

func (c *Config) collectRunnerShowTech(ctx context.Context, outputDir string) error {
	tmpfile, err := os.CreateTemp("", "runner-show-tech-*")
	if err != nil {
		return fmt.Errorf("creating temporary script file: %w", err)
	}
	defer os.Remove(tmpfile.Name())
	defer tmpfile.Close()

	if _, err := tmpfile.Write(runnerScript); err != nil {
		return fmt.Errorf("writing script to temporary file: %w", err)
	}

	if err := tmpfile.Sync(); err != nil {
		return fmt.Errorf("syncing temporary script file: %w", err)
	}

	if err := tmpfile.Close(); err != nil {
		return fmt.Errorf("closing temporary script file: %w", err)
	}

	if err := os.Chmod(tmpfile.Name(), 0o755); err != nil { //nolint:gosec // executable script
		return fmt.Errorf("making script executable: %w", err)
	}

	execCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	bashPath, lookErr := exec.LookPath("bash")

	var output []byte
	if lookErr != nil {
		slog.Warn("Runner show-tech: bash not found in PATH", "err", lookErr)
		output = fmt.Appendf(nil, "runner-show-tech unavailable: bash not found in PATH: %v\n", lookErr)
	} else {
		cmd := exec.CommandContext(execCtx, bashPath, tmpfile.Name())
		var err error
		output, err = cmd.CombinedOutput()
		if err != nil {
			slog.Warn("Runner show-tech script execution failed", "err", err, "output", string(output))
		}
	}

	localFilePath := filepath.Join(outputDir, "runner-show-tech.log")
	if err := os.WriteFile(localFilePath, output, 0o600); err != nil {
		return fmt.Errorf("writing runner show-tech output: %w", err)
	}

	slog.Debug("Runner show-tech collected successfully", "output", localFilePath)

	return nil
}

// collectSwitchConsoleDiagnostics captures a minimal console snapshot for switches using an expect helper.
func (c *Config) collectSwitchConsoleDiagnostics(ctx context.Context, name string, showTechErr error, outputDir, scriptPath, controlPlaneIP string) error {
	outputPath := filepath.Join(outputDir, name+"-console.log")

	reason := unknownErrorReason
	if showTechErr != nil {
		reason = showTechErr.Error()
	}
	header := fmt.Sprintf("Show-tech error for %s: %s\nCollecting console diagnostics.\n\n", name, reason)
	if err := os.WriteFile(outputPath, []byte(header), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing console diagnostics header for %s: %w", name, err)
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("determining executable path: %w", err)
	}

	cmd := exec.CommandContext(ctx, VLABCmdExpect, scriptPath, name, outputPath)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.Env = append(os.Environ(),
		"HHFAB_BIN="+self,
		"SWITCH_DIAG_REASON="+reason,
	)
	// always set, so an empty value overrides one inherited from the environment and skips the ping
	cmd.Env = append(cmd.Env, "CONTROL_PLANE_IP="+controlPlaneIP)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running console diagnostics expect script for %s: %w", name, err)
	}

	slog.Debug("Show tech collected successfully (console fallback)", "entry", name, "output", outputPath)

	return nil
}

func (c *Config) collectServerConsoleDiagnostics(ctx context.Context, name string, showTechErr error, outputDir, scriptPath string) error {
	outputPath := filepath.Join(outputDir, name+"-console.log")

	reason := unknownErrorReason
	if showTechErr != nil {
		reason = showTechErr.Error()
	}
	header := fmt.Sprintf("Show-tech error for %s: %s\nCollecting console diagnostics.\n\n", name, reason)
	if err := os.WriteFile(outputPath, []byte(header), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing console diagnostics header for %s: %w", name, err)
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("determining executable path: %w", err)
	}

	cmd := exec.CommandContext(ctx, VLABCmdExpect, scriptPath, name, outputPath)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.Env = append(os.Environ(),
		"HHFAB_BIN="+self,
		"CONSOLE_DIAG_REASON="+reason,
	)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running server console diagnostics expect script for %s: %w", name, err)
	}

	slog.Debug("Show tech collected successfully (console fallback)", "entry", name, "output", outputPath)

	return nil
}

func (c *Config) collectVMConsoleDiagnostics(ctx context.Context, vmType, name string, showTechErr error, outputDir, scriptPath string) error {
	outputPath := filepath.Join(outputDir, name+"-console.log")

	reason := unknownErrorReason
	if showTechErr != nil {
		reason = showTechErr.Error()
	}
	header := fmt.Sprintf("Show-tech error for %s: %s\nCollecting console diagnostics.\n\n", name, reason)
	if err := os.WriteFile(outputPath, []byte(header), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing console diagnostics header for %s: %w", name, err)
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("determining executable path: %w", err)
	}

	cmd := exec.CommandContext(ctx, VLABCmdExpect, scriptPath, name, outputPath)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.Env = append(os.Environ(),
		"HHFAB_BIN="+self,
		"CONSOLE_DIAG_REASON="+reason,
	)
	if serverUser := os.Getenv(VLABEnvServerUsername); serverUser != "" {
		cmd.Env = append(cmd.Env, VLABEnvServerUsername+"="+serverUser)
	}
	if serverPass := os.Getenv(VLABEnvServerPassword); serverPass != "" {
		cmd.Env = append(cmd.Env, VLABEnvServerPassword+"="+serverPass)
	}

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %s console diagnostics expect script for %s: %w", vmType, name, err)
	}

	slog.Debug("Show tech collected successfully (console fallback)", "entry", name, "output", outputPath)

	return nil
}

func (c *Config) getSwitchIP(ctx context.Context, entryName string) (string, error) {
	kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)
	kube, err := kubeutil.NewClient(ctx, kubeconfig, wiringapi.AddToScheme)
	if err != nil {
		return "", fmt.Errorf("creating kube client: %w", err)
	}

	sw := &wiringapi.Switch{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: entryName, Namespace: kmetav1.NamespaceDefault}, sw); err != nil {
		return "", fmt.Errorf("getting switch object: %w", err)
	}

	if sw.Spec.IP == "" {
		return "", fmt.Errorf("switch IP not found: %s", entryName) //nolint:err113
	}

	swIP, err := netip.ParsePrefix(sw.Spec.IP)
	if err != nil {
		return "", fmt.Errorf("parsing switch IP: %w", err)
	}

	return swIP.Addr().String(), nil
}

func (c *Config) getNodeIP(ctx context.Context, name string) (string, error) {
	kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)
	kube, err := kubeutil.NewClient(ctx, kubeconfig, fabapi.AddToScheme)
	if err != nil {
		return "", fmt.Errorf("creating kube client: %w", err)
	}

	node := &fabapi.FabNode{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: name, Namespace: comp.FabNamespace}, node); err != nil {
		return "", fmt.Errorf("getting node object: %w", err)
	}

	if node.Spec.Management.IP == "" {
		return "", fmt.Errorf("node mgmt IP not found: %s", name) //nolint:err113
	}

	nodeIP, err := node.Spec.Management.IP.Parse()
	if err != nil {
		return "", fmt.Errorf("parsing node mgmt IP: %w", err)
	}

	return nodeIP.Addr().String(), nil
}

func (c *Config) CollectVLABDebug(ctx context.Context, vlab *VLAB, opts VLABRunOpts, forceShowTech bool) {
	kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)

	if _, err := os.Stat(kubeconfig); errors.Is(err, fs.ErrNotExist) {
		for _, vm := range vlab.VMs {
			if vm.Type == VMTypeControl {
				ssh, err := c.SSHVM(ctx, vlab, vm)
				if err != nil {
					slog.Warn("Failed to setup ssh to copy kubeconfig", "vm", vm.Name)

					break
				}

				if err := ssh.DownloadPath(k3s.KubeConfigPath, kubeconfig); err != nil {
					slog.Warn("Failed to download kubeconfig", "vm", vm.Name)
				}

				break
			}
		}
	}

	if dump, err := support.Collect(ctx, "vlab", kubeconfig, false); err != nil {
		slog.Warn("Failed to collect support dump", "err", err)
	} else if err := support.WriteFile(filepath.Join(c.WorkDir, "vlab.hhs"), dump, 0o644); err != nil {
		slog.Warn("Failed to write support dump", "err", err)
	}

	if (opts.CollectShowTech && forceShowTech) || opts.ForceCollectShowTech {
		if err := c.VLABShowTech(ctx, vlab, ShowTechOpts{}); err != nil {
			slog.Warn("Failed to collect show-tech diagnostics", "err", err)
		}
	}
}
