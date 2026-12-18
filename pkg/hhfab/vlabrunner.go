// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"github.com/samber/lo"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	"go.githedgehog.com/fabric/pkg/util/kubeutil"
	"go.githedgehog.com/fabric/pkg/util/logutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/api/meta"
	"go.githedgehog.com/fabricator/pkg/artificer"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/fab/comp/f8r"
	"go.githedgehog.com/fabricator/pkg/fab/comp/flatcar"
	"go.githedgehog.com/fabricator/pkg/fab/comp/k3s"
	vlabcomp "go.githedgehog.com/fabricator/pkg/fab/comp/vlab"
	"go.githedgehog.com/fabricator/pkg/fab/recipe"
	"go.githedgehog.com/fabricator/pkg/util/butaneutil"
	"go.githedgehog.com/fabricator/pkg/util/sshutil"
	"go.githedgehog.com/fabricator/pkg/util/tmplutil"
	"golang.org/x/sync/errgroup"
	coreapi "k8s.io/api/core/v1"
)

//go:embed vlab_server_butane.tmpl.yaml
var serverButaneTmpl string

//go:embed vlab_external_butane.tmpl.yaml
var externalButaneTmpl string

//go:embed hhnet.sh
var hhnet []byte

const (
	VLABOSImageFile  = "os.img"
	VLABEFICodeFile  = "efi_code.fd"
	VLABEFIVarsFile  = "efi_vars.fd"
	VLABUSBImageFile = "usb.img"
	VLABISOImageFile = "usb.iso"

	VLABSerialLog  = "serial.log"
	VLABSerialSock = "serial.sock"
	VLABMonSock    = "mon.sock"
	VLABQMPSock    = "qmp.sock"

	VLABCmdSudo       = "sudo"
	VLABCmdQemuImg    = "qemu-img"
	VLABCmdQemuSystem = "qemu-system-x86_64"
	VLABCmdSocat      = "socat"
	VLABCmdSSH        = "ssh"
	VLABCmdSCP        = "scp"
	VLABCmdLess       = "less"
	VLABCmdExpect     = "expect"

	VLABButane   = "butane.yaml"
	VLABIgnition = "ignition.json"

	VLABKubeConfig = "kubeconfig"

	VLABEnvPDUUsername    = "HHFAB_VLAB_PDU_USERNAME"
	VLABEnvPDUPassword    = "HHFAB_VLAB_PDU_PASSWORD" //nolint:gosec
	VLABEnvBMCUsername    = "HHFAB_VLAB_BMC_USERNAME"
	VLABEnvBMCPassword    = "HHFAB_VLAB_BMC_PASSWORD" //nolint:gosec
	VLABEnvHW             = "HHFAB_VLAB_HW"
	VLABEnvHWSwitches     = "HHFAB_VLAB_HW_SWITCHES"
	VLABEnvHWNodes        = "HHFAB_VLAB_HW_NODES"
	VLABEnvHWPowerOff     = "HHFAB_VLAB_HW_POWER_OFF_UNUSED"
	VLABEnvSwitchUsername = "HHFAB_SWITCH_USERNAME"
	VLABEnvSwitchPassword = "HHFAB_SWITCH_PASSWORD" //nolint:gosec
	VLABEnvServerUsername = "HHFAB_SERVER_USERNAME"
	VLABEnvServerPassword = "HHFAB_SERVER_PASSWORD" //nolint:gosec

	VLABEnvExternalUsername = "HHFAB_EXTERNAL_USERNAME"
	VLABEnvExternalPassword = "HHFAB_EXTERNAL_PASSWORD" //nolint:gosec
	VLABEnvExternalMgmtIP   = "HHFAB_EXTERNAL_MGMT_IP"
)

var VLABCmds = []string{
	VLABCmdSudo,
	VLABCmdQemuImg,
	VLABCmdQemuSystem,
	VLABCmdSocat,
	VLABCmdSSH,
	VLABCmdLess,
}

type VLABRunOpts struct {
	KillStale                bool
	CumulusVXImage           string
	ControlsRestricted       bool
	ServersRestricted        bool
	BuildMode                recipe.BuildMode
	AutoUpgrade              bool
	UpgradeOverrides         recipe.OverridesMode
	FailFast                 bool
	OnReady                  []OnReady
	OOBMgmtIface             string
	CollectShowTech          bool
	ForceCollectShowTech     bool
	VPCMode                  vpcapi.VPCMode
	PauseOnFailure           bool
	ReleaseTestRegexes       []string
	ReleaseTestRegexesInvert bool
	ReleaseTestOnReadyOnly   bool
	InterfaceMTU             uint16
	InspectPodsStrict        bool
	HWSwitches               HWMode
	HWNodes                  HWMode
	HWPowerOffUnused         bool
	PDUUsername              string
	PDUPassword              string
	BMC                      BMCOpts
}

type BMCOpts struct {
	Username string
	Password string
}

type OnReady string

const (
	OnReadyExit             OnReady = "exit"
	OnReadySetupVPCs        OnReady = "setup-vpcs"
	OnReadySetupPeerings    OnReady = "setup-peerings"
	OnReadyTestConnectivity OnReady = "test-connectivity"
	OnReadyWait             OnReady = "wait"
	OnReadyInspect          OnReady = "inspect"
	OnReadyInspectPods      OnReady = "inspect-pods"
	OnReadyReleaseTest      OnReady = "release-test"
)

var AllOnReady = []OnReady{
	OnReadyExit,
	OnReadySetupVPCs,
	OnReadySetupPeerings,
	OnReadyTestConnectivity,
	OnReadyWait,
	OnReadyInspect,
	OnReadyInspectPods,
	OnReadyReleaseTest,
}

var fromShortOnReadyMap = map[string]OnReady{
	"vpcs":    OnReadySetupVPCs,
	"peers":   OnReadySetupPeerings,
	"conns":   OnReadyTestConnectivity,
	"wait":    OnReadyWait,
	"inspect": OnReadyInspect,
	"pods":    OnReadyInspectPods,
	"rt":      OnReadyReleaseTest,
}

func FromShortOnReady(short string) OnReady {
	if onReady, ok := fromShortOnReadyMap[short]; ok {
		return onReady
	}

	return OnReady(short)
}

// ValidateOnReady checks the on-ready commands before vlab up does any work
func ValidateOnReady(onReady []OnReady) error {
	for _, cmd := range onReady {
		// removed, but still in use by older scripts
		if cmd == "switch-reinstall" || cmd == "reinstall" {
			return fmt.Errorf("on-ready %s is removed: vlab up installs the hardware itself by default, see --hw, --hw-switches and --hw-nodes (--hw=%s to reinstall all of it)", cmd, HWModeReinstall) //nolint:err113
		}
		if !slices.Contains(AllOnReady, cmd) {
			return fmt.Errorf("unsupported on-ready command %q, expected one of %v", cmd, AllOnReady) //nolint:err113
		}
	}

	return nil
}

var ErrExit = fmt.Errorf("exit")

func (c *Config) checkForBins() error {
	for _, cmd := range VLABCmds {
		_, err := exec.LookPath(cmd)
		if err != nil {
			return fmt.Errorf("required command %q is not available", cmd) //nolint:err113
		}
	}

	return nil
}

var (
	_ comp.ListOCIArtifacts = PrecacheVLABORAS
	_ comp.ListOCIArtifacts = PrecacheVLABOCI
)

// PrecacheVLABORAS returns a list of ORAS artifacts that are required for building the VLAB
func PrecacheVLABORAS(cfg fabapi.Fabricator) (comp.OCIArtifacts, error) {
	arts := comp.OCIArtifacts{
		vlabcomp.FlatcarRef:       vlabcomp.FlatcarVersion(cfg),
		vlabcomp.ONIERef:          vlabcomp.ONIEVersion(cfg),
		flatcar.ToolboxArchiveRef: flatcar.ToolboxVersion(cfg),
		flatcar.HostBGPArchiveRef: flatcar.HostBGPContainerVersion(cfg),
	}

	if cfg.Spec.Config.Fabric.IncludeCumulus {
		arts[vlabcomp.CumulusVXImgRef] = vlabcomp.CumulusVXImgVersion(cfg)
	}

	return arts, nil
}

// PrecacheVLABOCI returns a list of OCI artifacts that are required for building the VLAB
func PrecacheVLABOCI(cfg fabapi.Fabricator) (comp.OCIArtifacts, error) {
	return comp.OCIArtifacts{}, nil
}

func (c *Config) VLABRun(ctx context.Context, vlab *VLAB, opts VLABRunOpts) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-signalChan

		slog.Info("Received signal, exiting...")
		c.Shutdown.Store(int32(ShutdownTypeGraceful))
		cancel()
	}()

	start := time.Now()

	if len(opts.OnReady) > 0 && !opts.FailFast {
		slog.Warn("On-ready commands enables fail-fast")
		opts.FailFast = true
	}

	if err := c.checkForBins(); err != nil {
		return err
	}

	if opts.CumulusVXImage != "" {
		if stat, err := os.Stat(opts.CumulusVXImage); err != nil {
			return fmt.Errorf("checking Cumulus VX image: %w", err)
		} else if !stat.Mode().IsRegular() {
			return fmt.Errorf("cumulus VX image is not a regular file: %s", opts.CumulusVXImage) //nolint:err113
		}
	}

	stale, err := CheckStaleVMs(ctx, false)
	if err != nil {
		return fmt.Errorf("checking for stale VMs: %w", err)
	}
	if len(stale) > 0 {
		if !opts.KillStale {
			return fmt.Errorf("%d stale or detached VM(s) found: rerun with --kill-stale for autocleanup", len(stale)) //nolint:err113
		}

		if err := execHelper(ctx, c.WorkDir, []string{"kill-stale-vms"}); err != nil {
			return fmt.Errorf("running helper to cleanup stale VMs: %w", err)
		}

		// CheckStaleVMs now handles waiting for process termination and lock release
		stale, err := CheckStaleVMs(ctx, false)
		if err != nil {
			return fmt.Errorf("checking for stale VMs after cleanup: %w", err)
		}

		if len(stale) > 0 {
			return fmt.Errorf("%d stale or detached VM(s) found after cleanup", len(stale)) //nolint:err113
		}
	}

	{
		args := []string{"setup-vlab-net"}
		for _, n := range vlab.Nets {
			if n.Kind == VLABNetKindMgmt && opts.OOBMgmtIface != "" {
				n.Ifaces = append(n.Ifaces, opts.OOBMgmtIface)
			}
			args = append(args, n.String())
		}
		if err := execHelper(ctx, c.WorkDir, args); err != nil {
			return fmt.Errorf("running helper to set up networks: %w", err)
		}
	}

	toBind := []string{}
	for _, dev := range vlab.Passthroughs {
		if !isDeviceBoundToVFIO(dev) {
			toBind = append(toBind, dev)
		}
	}
	if len(toBind) > 0 {
		if err := execHelper(ctx, c.WorkDir, append([]string{"vfio-pci-bind"}, toBind...)); err != nil {
			return fmt.Errorf("running helper to bind devices: %w", err)
		}
	}

	cpu := uint(0)
	ram := uint(0)
	disk := uint(0)
	for _, vm := range vlab.VMs {
		cpu += vm.Size.CPU
		ram += vm.Size.RAM
		disk += vm.Size.Disk
	}

	d, err := artificer.NewDownloaderWithDockerCreds(c.CacheDir, c.ExtraCacheDirs, c.Repo, c.Prefix)
	if err != nil {
		return fmt.Errorf("creating downloader: %w", err)
	}

	for _, vm := range vlab.VMs {
		vmDir := filepath.Join(c.WorkDir, VLABDir, VLABVMsDir, vm.Name)

		expectedFiles := []string{VLABOSImageFile}
		if vm.SwitchMode != VMSwitchModeImage {
			expectedFiles = append(expectedFiles, VLABEFICodeFile, VLABEFIVarsFile)
		}
		if isPresent(vmDir, expectedFiles...) {
			slog.Info("Using existing", "vm", vm.Name, "type", vm.Type)
		} else {
			slog.Info("Preparing new", "vm", vm.Name, "type", vm.Type)

			if err := os.MkdirAll(vmDir, 0o700); err != nil {
				return fmt.Errorf("creating VM dir %q: %w", vmDir, err)
			}

			resize := false
			if (vm.Type == VMTypeControl || vm.Type == VMTypeGateway) && opts.BuildMode == recipe.BuildModeManual || vm.Type == VMTypeServer || vm.Type == VMTypeExternal { //nolint:gocritic
				resize = true

				if err := d.FromORAS(ctx, vmDir, vlabcomp.FlatcarRef, vlabcomp.FlatcarVersion(c.Fab), []artificer.ORASFile{
					{
						Name:   "flatcar.img",
						Target: VLABOSImageFile,
					},
					{
						Name:   "flatcar_efi_code.fd",
						Target: VLABEFICodeFile,
					},
					{
						Name:   "flatcar_efi_vars.fd",
						Target: VLABEFIVarsFile,
					},
				}); err != nil {
					return fmt.Errorf("copying flatcar files: %w", err)
				}
			} else if (vm.Type == VMTypeControl || vm.Type == VMTypeGateway) && (opts.BuildMode == recipe.BuildModeUSB || opts.BuildMode == recipe.BuildModeISO) {
				if err := d.FromORAS(ctx, vmDir, vlabcomp.FlatcarRef, vlabcomp.FlatcarVersion(c.Fab), []artificer.ORASFile{
					{
						Name:   "flatcar_efi_code.fd",
						Target: VLABEFICodeFile,
					},
					{
						Name:   "flatcar_efi_vars.fd",
						Target: VLABEFIVarsFile,
					},
				}); err != nil {
					return fmt.Errorf("copying flatcar files: %w", err)
				}

				if err := execCmd(ctx, false, vmDir,
					VLABCmdQemuImg, []string{"create", "-f", "qcow2", VLABOSImageFile, fmt.Sprintf("%dG", vm.Size.Disk)},
					"vm", vm.Name); err != nil {
					return fmt.Errorf("creating empty os image: %w", err)
				}

				recipeType := string(recipe.TypeControl)
				if vm.Type == VMTypeGateway {
					recipeType = string(recipe.TypeNode)
				}
				fullName := recipeType + recipe.Separator + vm.Name

				source, target := "", ""
				if opts.BuildMode == recipe.BuildModeUSB {
					source, target = fullName+recipe.Separator+recipe.InstallUSBImageSuffix, VLABUSBImageFile
				} else if opts.BuildMode == recipe.BuildModeISO {
					source, target = fullName+recipe.Separator+recipe.InstallISOImageSuffix, VLABISOImageFile
				}
				if err := artificer.CopyFile(
					filepath.Join(c.WorkDir, ResultDir, source),
					filepath.Join(vmDir, target),
				); err != nil {
					return fmt.Errorf("copying image: %w", err)
				}
			} else if vm.Type == VMTypeSwitch {
				resize = true

				switch {
				case vm.SwitchMode == VMSwitchModeImage && opts.CumulusVXImage != "":
					// the next run would reuse a partially copied image, so it's only put in place once complete
					target := filepath.Join(vmDir, VLABOSImageFile)
					if err := artificer.CopyFile(opts.CumulusVXImage, target+".tmp"); err != nil {
						return fmt.Errorf("copying Cumulus VX image: %w", err)
					}
					if err := os.Rename(target+".tmp", target); err != nil {
						return fmt.Errorf("moving Cumulus VX image: %w", err)
					}
				case vm.SwitchMode == VMSwitchModeImage:
					if err := d.FromORAS(ctx, vmDir, vlabcomp.CumulusVXImgRef, vlabcomp.CumulusVXImgVersion(c.Fab), []artificer.ORASFile{
						{
							// TODO replace with more generic handling
							Name:   "cumulus-linux-vx-amd64.qcow2",
							Target: VLABOSImageFile,
						},
					}); err != nil {
						return fmt.Errorf("copying vm image: %w", err)
					}
				default:
					if err := d.FromORAS(ctx, vmDir, vlabcomp.ONIERef, vlabcomp.ONIEVersion(c.Fab), []artificer.ORASFile{
						{
							Name:   "onie-kvm_x86_64.qcow2",
							Target: VLABOSImageFile,
						},
						{
							Name:   "onie_efi_code.fd",
							Target: VLABEFICodeFile,
						},
						{
							Name:   "onie_efi_vars.fd",
							Target: VLABEFIVarsFile,
						},
					}); err != nil {
						return fmt.Errorf("copying onie files: %w", err)
					}
				}
			} else {
				return fmt.Errorf("unsupported VM type %q", vm.Type) //nolint:err113
			}

			if resize {
				if err := execCmd(ctx, false, vmDir,
					VLABCmdQemuImg, []string{"resize", VLABOSImageFile, fmt.Sprintf("%dG", vm.Size.Disk)},
					"vm", vm.Name); err != nil {
					return fmt.Errorf("resizing os image: %w", err)
				}
			}

			if vm.Type == VMTypeServer {
				but, ign, err := serverIgnition(c.Fab, vm)
				if err != nil {
					return fmt.Errorf("generating server ignition: %w", err)
				}

				if but != "" {
					if err := os.WriteFile(filepath.Join(vmDir, VLABButane), ign, 0o600); err != nil {
						return fmt.Errorf("writing server butane: %w", err)
					}
				}

				if err := os.WriteFile(filepath.Join(vmDir, VLABIgnition), ign, 0o600); err != nil {
					return fmt.Errorf("writing server ignition: %w", err)
				}
			} else if vm.Type == VMTypeExternal {
				but, ign, err := externalIgnition(c.Fab, vm, vlab.Externals)
				if err != nil {
					return fmt.Errorf("generating external ignition: %w", err)
				}

				if but != "" {
					if err := os.WriteFile(filepath.Join(vmDir, VLABButane), ign, 0o600); err != nil {
						return fmt.Errorf("writing external butane: %w", err)
					}
				}

				if err := os.WriteFile(filepath.Join(vmDir, VLABIgnition), ign, 0o600); err != nil {
					return fmt.Errorf("writing external ignition: %w", err)
				}
			}
		}
	}

	plan := vlab.hw
	if plan == nil {
		return fmt.Errorf("no hardware plan") //nolint:err113
	}

	bmcNodes, err := c.bmcNodes()
	if err != nil {
		return err
	}

	// up for the whole run, so BMC nodes can be reinstalled any time
	var mediaCtx context.Context
	stopMedia := func() {}
	if len(bmcNodes) > 0 {
		mediaCtx, stopMedia, err = c.serveNodeISOs(ctx, slices.Collect(maps.Keys(bmcNodes)))
		if err != nil {
			return err
		}
		defer stopMedia()
	}

	group, ctx := errgroup.WithContext(ctx)
	// a failed or exited run may end with os.Exit, which skips the defers, so the root helper would keep port 80
	context.AfterFunc(ctx, stopMedia)
	postProcesses := &sync.WaitGroup{}
	postProcessDone := make(chan struct{})

	for _, vm := range vlab.VMs {
		vmDir := filepath.Join(c.WorkDir, VLABDir, VLABVMsDir, vm.Name)

		group.Go(func() error {
			args := []string{
				"-name", vm.Name,
				"-uuid", fmt.Sprintf(VLABUUIDTmpl, vm.ID),
				"-m", fmt.Sprintf("%dM", vm.Size.RAM),
				"-machine", "q35,accel=kvm,smm=on",
				"-cpu", "host",
				"-smp", fmt.Sprintf("%d", vm.Size.CPU),
				"-object", "rng-random,filename=/dev/urandom,id=rng0",
				"-device", "virtio-rng-pci,rng=rng0",
				"-drive", "if=none,file=os.img,id=disk1",
				"-device", "virtio-blk-pci,drive=disk1,bootindex=1",
				"-nographic",
				"-chardev", fmt.Sprintf("socket,id=serial,path=%s,server=on,wait=off,signal=off,logfile=%s", VLABSerialSock, VLABSerialLog),
				"-serial", "chardev:serial",
				"-monitor", fmt.Sprintf("unix:%s,server,nowait", VLABMonSock),
				"-qmp", fmt.Sprintf("unix:%s,server,nowait", VLABQMPSock),
				"-global", "ICH9-LPC.disable_s3=1",
				"-global", "ICH9-LPC.acpi-pci-hotplug-with-bridge-support=off",
			}

			// vfio-pci needs an IOMMU, interrupt remapping needs the split irqchip and caching mode is for passthrough NICs,
			// it goes right after the machine so it's ahead of all PCI devices
			if vm.Type == VMTypeGateway {
				idx := slices.Index(args, "-machine") + 1
				args[idx] += ",kernel-irqchip=split"
				args = slices.Insert(args, idx+1, "-device", "intel-iommu,intremap=on,caching-mode=on")
			}

			// Mark Flatcar VMs as VLAB in SMBIOS, where VLAB-only host config can match on it
			// (see flatcar.VLABVirtioNamesLink). The chassis asset tag is set by nothing else and
			// read by nothing else, unlike the vendor and product fields switch images may use.
			if vm.Type == VMTypeControl || vm.Type == VMTypeGateway || vm.Type == VMTypeServer {
				args = append(args, "-smbios", "type=3,asset="+flatcar.VLABAssetTag)
			}

			// TODO fix by copying system OVMF?
			// e.g. on ubuntu there is ovmf package (seems like installed together with the qemu one)
			// /usr/share/OVMF/OVMF_CODE_4M.fd
			// /usr/share/OVMF/OVMF_VARS_4M.fd
			if vm.SwitchMode != VMSwitchModeImage {
				efiFormat, err := getImageFormat(filepath.Join(vmDir, VLABEFICodeFile))
				if err != nil {
					return fmt.Errorf("getting EFI image type for VM %s: %w", vm.Name, err)
				}

				args = append(args,
					"-drive", "if=pflash,file="+VLABEFICodeFile+",format="+efiFormat+",readonly=on",
					"-drive", "if=pflash,file="+VLABEFIVarsFile+",format="+efiFormat,
				)
			}

			// for detached:
			// -daemonize
			// -pidfile

			if (vm.Type == VMTypeControl || vm.Type == VMTypeGateway) && opts.BuildMode == recipe.BuildModeManual || vm.Type == VMTypeServer || vm.Type == VMTypeExternal {
				ign := VLABIgnition
				if vm.Type == VMTypeControl {
					ign = filepath.Join(c.WorkDir, ResultDir, string(recipe.TypeControl)+recipe.Separator+vm.Name+recipe.Separator+recipe.InstallIgnitionSuffix)
				} else if vm.Type == VMTypeGateway {
					ign = filepath.Join(c.WorkDir, ResultDir, string(recipe.TypeNode)+recipe.Separator+vm.Name+recipe.Separator+recipe.InstallIgnitionSuffix)
				}
				args = append(args,
					"-fw_cfg", "name=opt/org.flatcar-linux/config,file="+ign,
				)
			}

			if (vm.Type == VMTypeControl || vm.Type == VMTypeGateway) && opts.BuildMode == recipe.BuildModeUSB {
				args = append(args,
					"-drive", fmt.Sprintf("if=none,format=raw,file=%s,id=disk2", VLABUSBImageFile),
					"-device", "virtio-blk-pci,drive=disk2,bootindex=2",
				)
			}

			if (vm.Type == VMTypeControl || vm.Type == VMTypeGateway) && opts.BuildMode == recipe.BuildModeISO {
				args = append(args,
					"-device", "virtio-scsi-pci,id=scsi0",
					"-device", "scsi-cd,bus=scsi0.0,drive=cdrom0,bootindex=2",
					"-drive", fmt.Sprintf("id=cdrom0,if=none,readonly=on,file=%s", VLABISOImageFile),
				)
			}

			for idx := range VLABPCIBridges {
				args = append(args,
					"-device", fmt.Sprintf("i82801b11-bridge,id=dmi_pci_bridge%d", idx),
					"-device", fmt.Sprintf("pci-bridge,id=%s%d,bus=dmi_pci_bridge%d,chassis_nr=0x1,addr=0x%d,shpc=off", VLABPCIBridgePrefix, idx, idx, idx),
				)
			}

			for _, nic := range vm.NICs {
				args = append(args, strings.Split(nic, " ")...)
			}

			slog.Debug("Starting", "vm", vm.Name, "type", vm.Type, "cmd", VLABCmdQemuSystem+" "+strings.Join(args, " "))

			if err := execCmd(ctx, true, vmDir, VLABCmdQemuSystem, args, "vm", vm.Name); err != nil {
				if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
					return nil
				}

				slog.Warn("Failed running VM", "vm", vm.Name, "type", vm.Type, "err", err)

				c.CollectVLABDebug(ctx, vlab, opts, true)

				if opts.FailFast {
					return fmt.Errorf("running vm: %w", err)
				}
			}

			return nil
		})

		if vm.Type == VMTypeServer || vm.Type == VMTypeControl || vm.Type == VMTypeGateway || vm.Type == VMTypeExternal {
			postProcesses.Add(1)
			group.Go(func() error {
				if err := c.vmPostProcess(ctx, vlab, d, vm, opts); err != nil {
					if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
						return nil
					}

					slog.Warn("Failed to post-process VM", "vm", vm.Name, "type", vm.Type, "err", err)

					c.CollectVLABDebug(ctx, vlab, opts, true)

					if opts.FailFast {
						return fmt.Errorf("post-processing vm %s: %w", vm.Name, err)
					}
				}

				// no defer here, as we want to wait for all installers completion without errors
				postProcesses.Done()

				return nil
			})
		}
	}

	// hardware runs along with the VMs and counts as their post-processing
	hwRun := func(action, name string, run func() error) {
		postProcesses.Add(1)
		group.Go(func() error {
			if err := run(); err != nil {
				if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
					return nil
				}

				slog.Warn("Failed to "+action+" hardware", "hardware", name, "err", err)

				c.CollectVLABDebug(ctx, vlab, opts, true)

				if opts.FailFast {
					return fmt.Errorf("%s hardware %s: %w", action, name, err)
				}
			}

			// no defer here, as we want to wait for all installers completion without errors
			postProcesses.Done()

			return nil
		})
	}

	// in parallel with the VMs, so the control node isn't delayed by the PDU and BMC waits
	hwRun("power off", "unused", func() error {
		return c.powerOffUnusedHW(ctx, opts)
	})
	hwRun("power on", "used", func() error {
		return c.powerOnUsedHW(ctx, plan, opts)
	})
	if len(plan.reinstallSwitches) > 0 {
		hwRun("install", strings.Join(plan.reinstallSwitches, ","), func() error {
			return c.hwSwitchesInstall(ctx, plan.reinstallSwitches, opts)
		})
	}
	for name, endpoint := range plan.reinstallNodes {
		hwRun("install", name, func() error {
			return c.hwNodeInstall(ctx, mediaCtx, vlab, d, name, endpoint, opts)
		})
	}
	for _, name := range plan.upgradeNodes {
		hwRun("upgrade", name, func() error {
			if err := c.vmPostProcess(ctx, vlab, d, VM{Name: name, Type: VMTypeGateway}, opts); err != nil {
				return err
			}

			return c.setHWInstalled(name)
		})
	}

	slog.Info("Starting VMs", "count", len(vlab.VMs), "cpu", fmt.Sprintf("%d vCPUs", cpu), "ram", fmt.Sprintf("%d MB", ram), "disk", fmt.Sprintf("%d GB", disk))

	hwNodes := map[string]bool{}
	for _, node := range c.hardwareNodes() {
		hwNodes[node.Name] = true
		if plan.manualNodes[node.Name] {
			_, withBMC := bmcNodes[node.Name]
			warnHardwareNodeInstall(node.Name, withBMC, opts.AutoUpgrade)
		}
	}

	group.Go(func() error {
		go func() {
			postProcesses.Wait()
			close(postProcessDone)
		}()

		select {
		case <-ctx.Done():
			return fmt.Errorf("cancelled: %w", ctx.Err())
		case <-postProcessDone:
		}

		slog.Info("All VMs are ready")

		expected := map[string]bool{}
		for _, vm := range vlab.VMs {
			if vm.Type == VMTypeControl || vm.Type == VMTypeGateway {
				expected[vm.Name] = true
			}
		}
		for name := range hwNodes {
			expected[name] = true
		}

		slog.Info("Waiting for all nodes to show up in K8s", "expected", lo.Keys(expected))

		// hardware nodes installed manually may take a while, so keep reminding about them
		const hwReminderInterval = 5 * time.Minute
		waitStart := time.Now()
		var lastHWReminder time.Time // zero to remind right away on the first wait

		kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)
		ready := false
		var readyErr error
		for !ready {
			if readyErr != nil {
				select {
				case <-ctx.Done():
					slog.Error("Failed to wait for k8s api", "err", readyErr)

					return fmt.Errorf("cancelled while waiting for k8s nodes: %w", ctx.Err())
				case <-time.After(15 * time.Second):
				}
			}

			kube, err := kubeutil.NewClientWithCore(ctx, kubeconfig)
			if err != nil {
				readyErr = err
				slog.Debug("Failed to create kube client", "err", err)

				continue
			}

			nodes := &coreapi.NodeList{}
			if err := kube.List(ctx, nodes); err != nil {
				readyErr = err
				slog.Debug("Failed to list K8s nodes")

				continue
			}

			found := map[string]bool{}
			for _, node := range nodes.Items {
				ready := false
				for _, cond := range node.Status.Conditions {
					// default kubelet heartbeat interval is 5 minutes
					if cond.Type == coreapi.NodeReady && cond.Status == coreapi.ConditionTrue && time.Since(cond.LastHeartbeatTime.Time) < 6*time.Minute {
						ready = true
					}
				}

				found[node.Name] = ready
			}

			if !maps.Equal(expected, found) {
				missing := []string{}
				notReady := []string{}
				ready := []string{}

				for name := range expected {
					foundReady, ok := found[name]
					if !ok { //nolint:gocritic
						missing = append(missing, name)
					} else if !foundReady {
						notReady = append(notReady, name)
					} else {
						ready = append(ready, name)
					}
				}

				readyErr = fmt.Errorf("some k8s nodes are not ready") //nolint:err113
				slog.Debug("Some K8s nodes are not ready", "ready", ready, "missing", missing, "notReady", notReady)

				if time.Since(lastHWReminder) >= hwReminderInterval {
					pending := lo.Filter(append(missing, notReady...), func(name string, _ int) bool { return plan.manualNodes[name] })
					if len(pending) > 0 {
						lastHWReminder = time.Now()
						slices.Sort(pending)
						slog.Warn("Waiting for hardware nodes to be installed and ready in K8s", "nodes", pending, "waiting", time.Since(waitStart).Round(time.Second))
						for _, name := range pending {
							_, withBMC := bmcNodes[name]
							warnHardwareNodeInstall(name, withBMC, opts.AutoUpgrade)
						}
					}
				}

				continue
			}

			readyErr = nil
			ready = true

			slog.Info("All K8s nodes are ready")
		}

		slog.Info("VLAB is ready", "took", time.Since(start))

		if err := func() error {
			onReadyStart := time.Now()
			if len(opts.OnReady) > 0 {
				slog.Info("Running on-ready commands", "commands", opts.OnReady)
			}

			for _, cmd := range opts.OnReady {
				slog.Info("Running on-ready command", "command", cmd)
				switch cmd {
				case OnReadySetupVPCs:
					setupVPCsOpts := SetupVPCsOpts{
						WaitSwitchesReady: true,
						VLANNamespace:     "default",
						IPv4Namespace:     "default",
						ServersPerSubnet:  1,
						SubnetsPerVPC:     2, // it makes it possible for some servers to have connectivity
						DNSServers:        []string{"1.1.1.1", "1.0.0.1"},
						TimeServers:       []string{"219.239.35.0"},
						HashPolicy:        HashPolicyL2And3,
						VPCMode:           opts.VPCMode,
						InterfaceMTU:      opts.InterfaceMTU,
					}
					slog.Debug("Running setup-vpcs", "opts", setupVPCsOpts)
					if _, _, err := c.SetupVPCs(ctx, vlab, setupVPCsOpts); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("setting up VPCs: %w", err))
					}
				case OnReadySetupPeerings:
					// TODO make it configurable
					peerings := []string{"1+2"}
					if c.Fab.Spec.Config.Gateway.Enable {
						peerings = append(peerings, "2+3:gw:vpc1=subnet-01:vpc2=subnet-01")
					}

					setupPeeringsOpts := SetupPeeringsOpts{
						WaitSwitchesReady: true,
						Requests:          peerings,
					}
					slog.Debug("Running setup-peerings", "opts", setupPeeringsOpts)
					if err := c.SetupPeerings(ctx, vlab, setupPeeringsOpts); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("setting up peerings: %w", err))
					}
				case OnReadyTestConnectivity:
					// TODO make it configurable
					testConnOpts := TestConnectivityOpts{
						WaitSwitchesReady: true,
						PingsCount:        5,
						IPerfsSeconds:     5,
						IPerfsMinSpeed:    8200, // Match the CLI default
						CurlsCount:        3,
					}
					slog.Debug("Running test-connectivity", "opts", testConnOpts)
					if err := c.TestConnectivity(ctx, vlab, testConnOpts); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("testing connectivity: %w", err))
					}
				case OnReadyExit:
					if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
						return nil
					}

					c.CollectVLABDebug(ctx, vlab, opts, false)

					// TODO seems like some graceful shutdown logic isn't working in CI and we're getting stuck w/o this
					if os.Getenv("GITHUB_ACTIONS") == "true" {
						slog.Warn("Immediately exiting b/c running in GHA")
						stopMedia()
						os.Exit(0)
					}

					return ErrExit
				case OnReadyWait:
					if err := c.Wait(ctx, vlab); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("waiting: %w", err))
					}
				case OnReadyInspect:
					inspectOpts := InspectOpts{
						WaitAppliedFor: 30 * time.Second,
						Strict:         !opts.AutoUpgrade,
						Attempts:       3,
					}
					slog.Debug("Running inspect", "opts", inspectOpts)
					if err := c.Inspect(ctx, vlab, inspectOpts); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("inspecting: %w", err))
					}
				case OnReadyInspectPods:
					inspectPodsOpts := InspectPodsOpts{
						Strict: opts.InspectPodsStrict,
					}
					slog.Debug("Running inspect-pods", "opts", inspectPodsOpts)
					if err := c.InspectPods(ctx, inspectPodsOpts); err != nil {
						return c.handleShutdownWithPause(ctx, vlab, opts, fmt.Errorf("inspecting pods: %w", err))
					}
				case OnReadyReleaseTest:
					releaseTestOpts := ReleaseTestOpts{
						ResultsFile:    "release-test.xml",
						HashPolicy:     HashPolicyL2And3,
						VPCMode:        opts.VPCMode,
						PauseOnFailure: opts.PauseOnFailure,
						Regexes:        opts.ReleaseTestRegexes,
						InvertRegex:    opts.ReleaseTestRegexesInvert,
						ShowTechDump:   true,
						IPerfsMinSpeed: 8200,
						OnReadyTest:    opts.ReleaseTestOnReadyOnly,
					}
					slog.Debug("Running release-test", "opts", releaseTestOpts)
					stopLogFollowers := func() {}
					if releaseTestOpts.ShowTechDump {
						var followersErr error
						stopLogFollowers, followersErr = c.startContainerLogFollowers(ctx, vlab, filepath.Join(c.WorkDir, ShowTechOutputDir))
						if followersErr != nil {
							slog.Warn("Failed to start container log followers", "err", followersErr)
						}
					}
					if err := ReleaseTest(ctx, c, vlab, releaseTestOpts); err != nil {
						stopLogFollowers()

						if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
							return nil
						}

						slog.Warn("Failed to run release test", "err", err)

						c.CollectVLABDebug(ctx, vlab, opts, true)

						return fmt.Errorf("release test: %w", err)
					}
					stopLogFollowers()
				}
			}

			if len(opts.OnReady) > 0 {
				slog.Info("All on-ready commands finished", "took", time.Since(onReadyStart))
			}

			return nil
		}(); err != nil {
			if errors.Is(err, ErrExit) {
				return err
			}

			slog.Warn("Error running on-ready commands", "err", err.Error())

			if opts.FailFast {
				return fmt.Errorf("running on-ready commands: %w", err)
			}
		}

		return nil
	})

	go func() {
		<-ctx.Done()
		time.Sleep(15 * time.Second)
		slog.Debug("Force exit with code 2", "err", ctx.Err())
		os.Exit(2)
	}()

	if err := group.Wait(); err != nil && !errors.Is(err, ErrExit) {
		return fmt.Errorf("running task: %w", err)
	}

	slog.Info("VLAB finished successfully")

	return nil
}

func (c *Config) handleShutdownWithPause(ctx context.Context, vlab *VLAB, opts VLABRunOpts, err error) error {
	if c.Shutdown.Load() == int32(ShutdownTypeGraceful) {
		return nil
	}

	slog.Warn("Failed", "err", err.Error())

	c.CollectVLABDebug(ctx, vlab, opts, true)
	if opts.PauseOnFailure {
		if err := pauseOnFailure(ctx); err != nil {
			slog.Warn("Pause on failure failed, ignoring", "err", err.Error())
		}
	}

	return err
}

func isPresent(dir string, files ...string) bool {
	for _, file := range files {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			return false
		}
	}

	return true
}

func execCmd(ctx context.Context, sudo bool, baseDir, name string, args []string, logArgs ...any) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	aName := name
	if sudo {
		aName = VLABCmdSudo
		args = append([]string{name}, args...)
	}

	cmd := exec.CommandContext(ctx, aName, args...)
	cmd.Dir = baseDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = logutil.NewSink(ctx, slog.Debug, name+": ", logArgs...)
	cmd.Stderr = logutil.NewSink(ctx, slog.Error, name+": ", logArgs...)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %q: %w", name, err)
	}

	return nil
}

func execHelper(ctx context.Context, baseDir string, args []string) error {
	return runHelper(ctx, baseDir, args, os.Stdout, os.Stderr)
}

// execLongHelper pipes the output, as sudo's use_pty (default since 1.9.14) puts the terminal into raw mode, breaking
// the other output
func execLongHelper(ctx context.Context, baseDir string, args []string) error {
	// exec copies through a pipe for anything but *os.File
	return runHelper(ctx, baseDir, args, struct{ io.Writer }{os.Stdout}, struct{ io.Writer }{os.Stderr})
}

func runHelper(ctx context.Context, baseDir string, args []string, stdout, stderr io.Writer) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("getting executable path: %w", err)
	}

	args = append([]string{self, "_helpers"}, args...)

	cmd := exec.CommandContext(ctx, VLABCmdSudo, args...)
	cmd.Dir = baseDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// sudo relays SIGTERM to the helper, SIGKILL leaves it running
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running helper %v: %w", args[1:], err)
	}

	return nil
}

func externalIgnition(fab fabapi.Fabricator, vm VM, ext ExternalsCfg) (string, []byte, error) {
	but, err := tmplutil.FromTemplate("butane-external", externalButaneTmpl, map[string]any{
		"Hostname":       vm.Name,
		"PasswordHash":   fab.Spec.Config.Control.DefaultUser.PasswordHash,
		"AuthorizedKeys": fab.Spec.Config.Control.DefaultUser.AuthorizedKeys,
		"ExternalVRFs":   ext.VRFs,
		"ExternalNICs":   ext.NICs,
		// virtual externals don't get the toolbox loaded, so it's pulled from upstream
		"ToolboxImage": flatcar.ToolboxImage + ":" + string(flatcar.ToolboxVersion(fab)),
	})
	if err != nil {
		return but, nil, fmt.Errorf("butane: %w", err)
	}

	ign, err := butaneutil.Translate(but)
	if err != nil {
		return but, nil, fmt.Errorf("translating butane: %w", err)
	}

	return but, ign, nil
}

func serverIgnition(fab fabapi.Fabricator, vm VM) (string, []byte, error) {
	but, err := tmplutil.FromTemplate("butane-server", serverButaneTmpl, map[string]any{
		"Hostname":       vm.Name,
		"PasswordHash":   fab.Spec.Config.Control.DefaultUser.PasswordHash,
		"AuthorizedKeys": fab.Spec.Config.Control.DefaultUser.AuthorizedKeys,
		"ToolboxEnvPath": flatcar.ToolboxEnvPath,

		"VLABVirtioNamesLinkPath": flatcar.VLABVirtioNamesLinkPath,
		"VLABVirtioNamesLink":     flatcar.VLABVirtioNamesLink,
	})
	if err != nil {
		return but, nil, fmt.Errorf("butane: %w", err)
	}

	ign, err := butaneutil.Translate(but)
	if err != nil {
		return but, nil, fmt.Errorf("translating butane: %w", err)
	}

	return but, ign, nil
}

func orasUploadAndInstall(ctx context.Context, d *artificer.Downloader, ssh *sshutil.Config, ftp *sftp.Client, name string, version meta.Version, path, archiveRef, archiveBin string) error {
	if err := d.WithORAS(ctx, archiveRef, version, func(cachePath string) error {
		if err := sshutil.UploadPathWith(ftp, filepath.Join(cachePath, archiveBin), path); err != nil {
			return fmt.Errorf("uploading: %w", err)
		}

		return nil
	}); err != nil {
		return fmt.Errorf("uploading %s image: %w", name, err)
	}

	if _, _, err := ssh.Run(ctx, fmt.Sprintf("bash -c 'sudo docker load -i %s'", path)); err != nil {
		return fmt.Errorf("loading %s into docker: %w", name, err)
	}

	if err := ftp.Remove(path); err != nil {
		return fmt.Errorf("removing %s image: %w", name, err)
	}

	return nil
}

func warnHardwareNodeInstall(name string, withBMC, upgrade bool) {
	if upgrade {
		slog.Warn("Hardware node has to be upgraded manually using the installer from the result dir", "node", name, "dir", ResultDir)

		return
	}

	if withBMC {
		slog.Warn("Hardware node has to be installed, it can be done over BMC from another terminal", "node", name,
			"cmd", "hhfab vlab node reinstall -n "+name)

		return
	}

	slog.Warn("Hardware node has to be installed manually using the installer from the result dir", "node", name, "dir", ResultDir)
}

func (c *Config) vmPostProcess(ctx context.Context, vlab *VLAB, d *artificer.Downloader, vm VM, opts VLABRunOpts) error {
	if vm.Type != VMTypeServer && vm.Type != VMTypeControl && vm.Type != VMTypeGateway && vm.Type != VMTypeExternal {
		return nil
	}

	slog.Debug("Waiting for VM to be ready", "vm", vm.Name, "type", vm.Type)

	timeout := 10 * time.Minute
	if vm.Type == VMTypeControl || vm.Type == VMTypeGateway {
		timeout = 40 * time.Minute
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	slog.Debug("Waiting for ssh", "vm", vm.Name, "type", vm.Type)

	ssh, err := c.SSHVM(ctx, vlab, vm)
	if err != nil {
		return fmt.Errorf("creating ssh client: %w", err)
	}

	if err := ssh.Wait(ctx); err != nil {
		return fmt.Errorf("waiting for ssh: %w", err)
	}

	out, _, err := ssh.Run(ctx, "hostname")
	if err != nil {
		return fmt.Errorf("checking hostname: %w", err)
	}

	hostname := strings.TrimSpace(out)
	if hostname != vm.Name {
		return fmt.Errorf("hostname mismatch: got %q, want %q", hostname, vm.Name) //nolint:err113
	}

	ftp, cleanup, err := ssh.NewSftp()
	// closes the current client as it's re-created on reconnects; ssh goes first as closing sftp waits for its reader
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
		if ftp != nil {
			_ = ftp.Close()
		}
	}()
	if err != nil {
		return fmt.Errorf("creating sftp: %w", err)
	}

	slog.Debug("SSH is ready", "vm", vm.Name, "type", vm.Type)

	if vm.Type == VMTypeServer {
		slog.Debug("Installing helpers", "vm", vm.Name, "type", vm.Type)

		f, err := ftp.Create("/tmp/hhnet")
		if err != nil {
			return fmt.Errorf("creating hhnet: %w", err)
		}
		defer f.Close()

		if _, err := f.Write(hhnet); err != nil {
			return fmt.Errorf("writing hhnet: %w", err)
		}

		if _, _, err := ssh.Run(ctx, "bash -c 'sudo mv /tmp/hhnet /opt/bin/hhnet && chmod +x /opt/bin/hhnet'"); err != nil {
			return fmt.Errorf("installing hhnet: %w", err)
		}

		toolboxPath := filepath.Join(flatcar.Home, "toolbox")
		if err := orasUploadAndInstall(ctx, d, ssh, ftp, "toolbox", flatcar.ToolboxVersion(c.Fab), toolboxPath, flatcar.ToolboxArchiveRef, flatcar.ToolboxArchiveBin); err != nil {
			return fmt.Errorf("installing toolbox: %w", err)
		}
		toolboxImage, err := flatcar.ToolboxImageURL(c.Fab)
		if err != nil {
			return fmt.Errorf("getting toolbox image URL: %w", err)
		}
		for path, content := range map[string][]byte{
			"/tmp/hhtoolbox":       flatcar.HHToolbox,
			"/tmp/toolbox.env":     []byte(flatcar.ToolboxEnv(toolboxImage)),
			"/tmp/toolbox-handoff": []byte(flatcar.ToolboxHandoff),
		} {
			f, err := ftp.Create(path)
			if err != nil {
				return fmt.Errorf("creating %s: %w", path, err)
			}
			_, err = f.Write(content)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("writing %s: %w", path, err)
			}
		}
		// servers can't reach the control node registry, so the toolbox only uses the image loaded here; latest is
		// kept for the iperf3 unit of servers provisioned by older releases
		if out, stderr, err := ssh.Run(ctx, fmt.Sprintf("sudo docker tag %[1]s %[2]s && "+
			"sudo install -D -m 0755 /tmp/hhtoolbox %[3]s && sudo install -D -m 0644 /tmp/toolbox.env %[4]s && "+
			"sudo install -D -m 0644 /tmp/toolbox-handoff %[5]s && rm -f /tmp/hhtoolbox /tmp/toolbox.env /tmp/toolbox-handoff",
			flatcar.ToolboxImage+":"+flatcar.ToolboxTag, toolboxImage,
			flatcar.HHToolboxPath, flatcar.ToolboxEnvPath, flatcar.ToolboxHandoffPath)); err != nil {
			return fmt.Errorf("installing toolbox script: %w (stdout: %s, stderr: %s)", err, out, stderr)
		}
		// iperf3 runs the image from the toolbox env, which isn't there on the first boot and may have just changed
		if out, stderr, err := ssh.Run(ctx, "sudo systemctl restart iperf3"); err != nil {
			return fmt.Errorf("restarting iperf3: %w (stdout: %s, stderr: %s)", err, out, stderr)
		}
		if sshOut, sshErr, err := ssh.Run(ctx, "bash -c 'toolbox hostname'"); err != nil {
			return fmt.Errorf("trying 'toolbox hostname': %w (stdout: %s, stderr: %s)", err, sshOut, sshErr)
		}

		hostBGPPath := filepath.Join(flatcar.Home, "hostbgp")
		if err := orasUploadAndInstall(ctx, d, ssh, ftp, "hostbgp", flatcar.HostBGPContainerVersion(c.Fab), hostBGPPath, flatcar.HostBGPArchiveRef, flatcar.HostBGPArchiveBin); err != nil {
			return fmt.Errorf("installing hostbgp: %w", err)
		}
		// TODO: Test
	} else if vm.Type == VMTypeControl || vm.Type == VMTypeGateway {
		if opts.BuildMode == recipe.BuildModeManual || opts.AutoUpgrade {
			marker, err := sshReadMarker(ftp)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("checking for install marker: %w", err)
			}
			if err == nil && marker != recipe.InstallMarkerComplete {
				slog.Error("Node install was already attempted but not completed", "vm", vm.Name, "type", vm.Type, "marker", marker)

				return fmt.Errorf("not complete install marker: %q", marker) //nolint:err113
			}
			if err == nil && !opts.AutoUpgrade && marker == recipe.InstallMarkerComplete {
				slog.Info("Node install was already completed", "vm", vm.Name, "type", vm.Type)
			} else {
				if vm.Type == VMTypeControl && opts.AutoUpgrade {
					if err := c.checkConfigExportImport(ctx, ssh, vm.Name); err != nil {
						return fmt.Errorf("checking config export and import before upgrade: %w", err)
					}
				}

				slog.Info("Uploading installer", "vm", vm.Name, "type", vm.Type)

				recipeType := string(recipe.TypeControl)
				if vm.Type == VMTypeGateway {
					recipeType = string(recipe.TypeNode)
				}
				fullName := recipeType + recipe.Separator + vm.Name

				if out, _, err := ssh.Run(ctx, fmt.Sprintf("bash -c 'rm -rf %s*'", fullName+recipe.Separator)); err != nil {
					return fmt.Errorf("removing previous installer: %w: %s", err, out)
				}

				installArchive := fullName + recipe.Separator + recipe.InstallArchiveSuffix
				local := filepath.Join(c.WorkDir, ResultDir, installArchive)
				remote := filepath.Join(flatcar.Home, installArchive)
				if err := sshutil.UploadPathWith(ftp, local, remote); err != nil {
					return fmt.Errorf("uploading installer: %w", err)
				}

				if out, _, err := ssh.Run(ctx, fmt.Sprintf("bash -c 'tar xzf %s'", remote)); err != nil {
					return fmt.Errorf("extracting installer: %w: %s", err, out)
				}

				mode := "install"
				if opts.AutoUpgrade {
					mode = "upgrade"
				}

				slog.Info("Running node "+mode, "vm", vm.Name, "type", vm.Type)
				installName := fullName + recipe.Separator + recipe.InstallSuffix
				installCmd := fmt.Sprintf("cd %s && sudo ./%s "+mode, installName, recipe.RecipeBin)
				if opts.AutoUpgrade && opts.UpgradeOverrides != "" {
					installCmd += " --overrides=" + string(opts.UpgradeOverrides)
				}
				if slog.Default().Enabled(ctx, slog.LevelDebug) {
					installCmd += " -v"
				}
				bootID, err := sshBootID(ctx, ssh)
				if err != nil {
					return err
				}

				if vm.Type == VMTypeControl && opts.AutoUpgrade {
					startLinkMonitor(ctx, ssh, vm.Name)
				}

				err = ssh.StreamLog(ctx, installCmd, mode+"("+vm.Name+")", slog.Info)
				if err != nil && opts.AutoUpgrade {
					rebooted, rerr := waitNodeReboot(ctx, ssh, bootID)
					if rerr != nil {
						return fmt.Errorf("running node %s: %w: waiting for reboot: %w", mode, err, rerr)
					}
					if rebooted {
						slog.Info("Node rebooted to apply kernel args, re-running "+mode, "vm", vm.Name, "type", vm.Type)

						_ = cleanup()
						_ = ftp.Close()

						ftp, cleanup, err = ssh.NewSftp()
						if err != nil {
							return fmt.Errorf("re-creating sftp: %w", err)
						}

						err = ssh.StreamLog(ctx, installCmd, mode+"("+vm.Name+")", slog.Info)
					}
				}
				if err != nil {
					return fmt.Errorf("running node %s: %w", mode, err)
				}
				slog.Info("Node "+mode+" completed", "vm", vm.Name, "type", vm.Type)
			}
		} else {
			slog.Debug("Waiting for node to be auto installed (via image)", "vm", vm.Name, "type", vm.Type)

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()

			if slog.Default().Enabled(ctx, slog.LevelInfo) {
				go func() {
					if err := ssh.StreamLog(ctx, "journalctl -n 100 -fu hhfab-install.service", "install("+vm.Name+")", slog.Info); err != nil {
						if !errors.Is(err, context.Canceled) {
							slog.Debug("Journalctl for installer exited (not an error)", "vm", vm.Name, "type", vm.Type, "reason", err)
						}
					}
				}()
			}

			installed := false
			reconnects := 0
			polls := 0
			failedChecks := 0
			for !installed {
				select {
				case <-ctx.Done():
					return fmt.Errorf("cancelled: %w", ctx.Err())
				case <-time.After(5 * time.Second):
					marker, err := sshReadMarker(ftp)
					// gateways are reached through the control node, it may drop the session while setting up k3s networking;
					// a write on a dropped session fails with a raw transport error, not always sftp's connection lost
					if err != nil && !errors.Is(err, os.ErrNotExist) && reconnects < 3 {
						reconnects++
						slog.Debug("Reconnecting sftp to check install marker", "vm", vm.Name, "type", vm.Type, "attempt", reconnects, "err", err)

						newFtp, newCleanup, err := ssh.NewSftp()
						if err != nil {
							if newCleanup != nil {
								_ = newCleanup()
							}
							slog.Debug("Failed to reconnect sftp", "vm", vm.Name, "type", vm.Type, "err", err)

							continue
						}

						_ = cleanup()
						_ = ftp.Close()
						ftp, cleanup = newFtp, newCleanup

						continue
					}
					if err != nil {
						if errors.Is(err, os.ErrNotExist) {
							// stop if the installer failed: it's restarted on failure, so two failed checks in a row;
							// every 6th poll (30s) to limit SSH sessions through the control node
							polls++
							if polls%6 != 0 {
								continue
							}
							if _, _, err := ssh.Run(ctx, "systemctl is-failed --quiet hhfab-install.service"); err == nil {
								failedChecks++
							} else {
								failedChecks = 0
							}
							if failedChecks >= 2 {
								return fmt.Errorf("node installer service failed") //nolint:err113
							}

							continue
						}

						return err
					}

					if marker != recipe.InstallMarkerComplete {
						return fmt.Errorf("not complete install marker: %q", marker) //nolint:err113
					} else {
						installed = true
					}
				}
			}
		}

		slog.Debug("Node install marker is complete", "vm", vm.Name, "type", vm.Type)

		if vm.Type == VMTypeControl {
			kubeconfig := filepath.Join(c.WorkDir, VLABDir, VLABKubeConfig)
			if err := sshutil.DownloadPathWith(ftp, k3s.KubeConfigPath, kubeconfig); err != nil {
				return fmt.Errorf("downloading kubeconfig: %w", err)
			}
			slog.Debug("Control node kubeconfig is downloaded", "path", kubeconfig, "vm", vm.Name, "type", vm.Type)

			slog.Info("Waiting for K8s API to be ready", "vm", vm.Name, "type", vm.Type)
			api := false
			var apiErr error
			for !api {
				if apiErr != nil {
					select {
					case <-ctx.Done():
						slog.Error("Failed to wait for k8s api", "vm", vm.Name, "type", vm.Type, "err", apiErr)

						return fmt.Errorf("cancelled while waiting for k8s api: %w", ctx.Err())
					case <-time.After(5 * time.Second):
					}
				}

				kube, err := kubeutil.NewClient(ctx, kubeconfig, fabapi.AddToScheme)
				if err != nil {
					apiErr = err
					slog.Debug("Failed to create kube client", "err", err)

					continue
				}

				fabs := &fabapi.FabricatorList{}
				if err := kube.List(ctx, fabs); err != nil {
					apiErr = err
					slog.Debug("Failed to list fabricator configs", "vm", vm.Name, "type", vm.Type, "err", err)

					continue
				}

				if len(fabs.Items) == 0 {
					apiErr = fmt.Errorf("no fabricator configs found") //nolint:err113
					slog.Debug("No fabricator configs found", "vm", vm.Name, "type", vm.Type)

					continue
				}

				if len(fabs.Items) > 1 {
					return fmt.Errorf("multiple fabricator configs found") //nolint:err113
				}

				if fabs.Items[0].Name != comp.FabName || fabs.Items[0].Namespace != comp.FabNamespace {
					return fmt.Errorf("fabricator config mismatch: got %s/%s, want %s/%s", fabs.Items[0].Namespace, fabs.Items[0].Name, comp.FabNamespace, comp.FabName) //nolint:err113
				}

				apiErr = nil
				api = true

				slog.Debug("K8s API on control node is ready", "vm", vm.Name, "type", vm.Type)
			}

			cmd := "PATH=/opt/bin kubectl hhfab support dump -y"
			if err := ssh.StreamLog(ctx, cmd, "sdump", slog.Debug); err != nil {
				slog.Warn("Failed to support dump", "vm", vm.Name, "type", vm.Type, "err", err)

				return fmt.Errorf("dumping support info: %w", err)
			}
		}
	}

	slog.Debug("VM is ready", "vm", vm.Name, "type", vm.Type)

	return nil
}

func sshBootID(ctx context.Context, ssh *sshutil.Config) (string, error) {
	out, _, err := ssh.Run(ctx, "cat /proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("reading boot id: %w", err)
	}

	return strings.TrimSpace(out), nil
}

// checkConfigExportImport runs the documented upgrade path's first step: exports the config with the hhfabctl of
// the release being upgraded from and imports it the way `hhfab init -c` does
func (c *Config) checkConfigExportImport(ctx context.Context, ssh *sshutil.Config, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	cmd := filepath.Join(f8r.BinDir, f8r.CtlDestBinName) + " config export"
	for {
		out, stderr, err := ssh.Run(ctx, cmd)
		if err == nil {
			path := filepath.Join(c.WorkDir, VLABDir, "fab-export-"+name+".yaml")
			if err := os.WriteFile(path, []byte(out), 0o600); err != nil {
				return fmt.Errorf("writing exported config: %w", err)
			}

			if _, _, err := importConfig(ctx, path, map[string]any{}); err != nil {
				return fmt.Errorf("importing exported config: %w", err)
			}

			slog.Info("Exported config imports cleanly", "vm", name, "file", path)

			return nil
		}

		slog.Debug("Exporting config failed, retrying", "vm", name, "err", err, "stderr", stderr)

		select {
		case <-ctx.Done():
			return fmt.Errorf("exporting config: %w: %s", err, stderr)
		case <-time.After(15 * time.Second):
		}
	}
}

// linkMonitorLog is where startLinkMonitor records link events, show-tech/control.sh reads the same path; each start
// begins a fresh trace
const linkMonitorLog = "/var/log/hh-linkmon.log"

// startLinkMonitor records timestamped link, address and route events on the node until it reboots, so a show-tech can
// order them against what k3s and the upgrade did; the trace is best effort and never fails the upgrade
func startLinkMonitor(ctx context.Context, ssh *sshutil.Config, name string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	cmd := fmt.Sprintf("sudo systemctl stop hh-linkmon 2>/dev/null; sudo systemctl reset-failed hh-linkmon 2>/dev/null; sudo rm -f %s; "+
		"sudo systemd-run --quiet --unit=hh-linkmon sh -c 'exec ip -timestamp monitor link address route >> %s 2>&1' && "+
		"sleep 1 && systemctl is-active --quiet hh-linkmon",
		linkMonitorLog, linkMonitorLog)
	if out, stderr, err := ssh.Run(ctx, cmd); err != nil {
		slog.Warn("Failed to start link event monitor", "vm", name, "err", err, "out", out, "stderr", stderr)
	}
}

// waitNodeReboot checks if the installer rebooted the node during the run that started with the boot id, it's the
// first field of the reboot marker, and waits for the node to come back
func waitNodeReboot(ctx context.Context, ssh *sshutil.Config, bootID string) (bool, error) {
	out, _, err := ssh.Run(ctx, "cat "+recipe.RebootMarkerFile)
	if _, exited := sshutil.ExitStatus(err); exited {
		return false, nil
	}
	if markerBootID, _, _ := strings.Cut(out, " "); err == nil && markerBootID != bootID {
		return false, nil
	}

	// marker from this run or the node is already going down
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	for {
		if err := ssh.Wait(ctx); err != nil {
			return false, fmt.Errorf("waiting for ssh: %w", err)
		}

		current, err := sshBootID(ctx, ssh)
		if err == nil && current != bootID {
			return true, nil
		}

		select {
		case <-ctx.Done():
			return false, fmt.Errorf("waiting for reboot: %w", ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

func sshReadMarker(client *sftp.Client) (string, error) {
	f, err := client.Open(recipe.InstallMarkerFile)
	if err != nil {
		return "", fmt.Errorf("checking for install marker: %w", err)
	}

	rawMarker, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("reading install marker: %w", err)
	}

	return strings.TrimSpace(string(rawMarker)), nil
}

func getImageFormat(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("opening file: %w", err)
	}
	defer f.Close()

	header := make([]byte, 4)
	_, err = f.Read(header)
	if err != nil {
		return "", fmt.Errorf("reading file: %w", err)
	}

	// qcow2 magic string: https://github.com/qemu/qemu/blob/master/docs/interop/qcow2.txt
	if string(header) == "QFI\xfb" {
		return "qcow2", nil
	}

	return "raw", nil
}
