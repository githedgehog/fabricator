// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/DeRuina/timberjack"
	"github.com/go-logr/logr"
	"github.com/lmittmann/tint"
	"github.com/mattn/go-isatty"
	"github.com/samber/lo"
	slogmulti "github.com/samber/slog-multi"
	"github.com/urfave/cli/v2"
	"go.githedgehog.com/fabric/api/meta"
	vpcapi "go.githedgehog.com/fabric/api/vpc/v1beta1"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	vlabcomp "go.githedgehog.com/fabricator/pkg/fab/comp/vlab"
	"go.githedgehog.com/fabricator/pkg/fab/recipe"
	"go.githedgehog.com/fabricator/pkg/hhfab"
	"go.githedgehog.com/fabricator/pkg/hhfab/bench"
	"go.githedgehog.com/fabricator/pkg/hhfab/diagram"
	"go.githedgehog.com/fabricator/pkg/hhfab/pdu"
	"go.githedgehog.com/fabricator/pkg/support"
	"go.githedgehog.com/fabricator/pkg/version"
	"golang.org/x/term"
	"k8s.io/klog/v2"
	kctrl "sigs.k8s.io/controller-runtime"
)

const (
	FlagCatGlobal                 = "Global options:"
	FlagCatVMSizes                = "VLAB VM size overrides:"
	FlagNameRegistryRepo          = "registry-repo"
	FlagNameRegistryPrefix        = "registry-prefix"
	FlagNameConfig                = "config"
	FlagNameForce                 = "force"
	FlagNameWiring                = "wiring"
	FlagNameValues                = "values"
	FlagNameSet                   = "set"
	FlagNameOverrides             = "overrides"
	FlagNameImportHostUpstream    = "import-host-upstream"
	FlagCatGenConfig              = "Generate initial config (ignored with -c, template that config instead):"
	FlagNameDefaultPasswordHash   = "default-password-hash"
	FlagNameDefaultAuthorizedKeys = "default-authorized-keys"
	FlagNameTLSSAN                = "tls-san"
	FlagNameDev                   = "dev"
	FlagExcludeNOSInstallers      = "exclude-nos-installers"
	FlagUserProvidedNOS           = "user-provided-nos"
	FlagIncludeBCM                = "include-bcm"
	FlagIncludeONIE               = "include-onie"
	FlagIncludeCLSP               = "include-clsp"
	FlagIncludeCumulus            = "include-cumulus"
	FlagCtrlNoPassAuth            = "ctrl-no-pass-auth" //nolint:gosec // G101 false positive: this is a CLI flag name, not a credential
	FlagNodeMgmtLinks             = "node-mgmt-links"
	FlagOOBMgmtIface              = "mgmt-link"
	FlagGateway                   = "gateway"
	FlagGateways                  = "gateways"
	FlagO11yDefaults              = "o11y-defaults"
	FlagO11yLabels                = "o11y-labels"
	FlagNameFabricMode            = "fabric-mode"
	FlagNameKillStale             = "kill-stale"
	FlagNameCumulusVXImage        = "cumulus-vx-image"
	FlagNameControlsRestricted    = "controls-restricted"
	FlagNameServersRestricted     = "servers-restricted"
	FlagNameReCreate              = "recreate"
	FlagNameBuildMode             = "build-mode"
	FlagNameBuildModeOverride     = "mode-override"
	FlagNameBuildControls         = "build-controls"
	FlagNameBuildGateways         = "build-gateways"
	FlagNameObservabilityTargets  = "o11y-targets"
	FlagNameAutoUpgrade           = "auto-upgrade"
	FlagNameUpgradeOverrides      = "upgrade-overrides"
	FlagNameHW                    = "hw"
	FlagNameHWSwitches            = "hw-switches"
	FlagNameHWNodes               = "hw-nodes"
	FlagNameHWPowerOffUnused      = "hw-power-off-unused"
	FlagNameFailFast              = "fail-fast"
	FlagNameReady                 = "ready"
	FlagNameCollectShowTech       = "collect-show-tech"
	FlagNameForceCollectShowTech  = "force-collect-show-tech"
	FlagNameVPCMode               = "vpc-mode"
	FlagRegEx                     = "regex"
	FlagInvertRegex               = "invert-regex"
	FlagResultsFile               = "results-file"
	FlagExtended                  = "extended"
	FlagPauseOnFailure            = "pause-on-failure"
	FlagHashPolicy                = "hash-policy"
	FlagListTests                 = "list-tests"
	FlagReleaseTestRegexes        = "release-test-regexes"
	FlagReleaseTestRegexesInvert  = "release-test-regexes-invert"
	FlagGatewayLogLevel           = "gateway-log-level"
	FlagGatewayTag                = "gateway-tag"
	FlagShowTech                  = "show-tech"
	FlagIPerfsSpeed               = "iperfs-speed"
	FlagReleaseTestOnReadyOnly    = "release-test-on-ready-only"
	FlagOnReadyOnly               = "on-ready-only"
	FlagBenchFabric               = "fabric"
	FlagBenchWorkers              = "workers"
	FlagBenchQPS                  = "qps"
	FlagBenchBurst                = "burst"
	FlagBenchPhase                = "phase"
	FlagBenchDryRun               = "dry-run"
	FlagBenchOut                  = "out"
	FlagBenchOnly                 = "only"
	FlagBenchSkipValidate         = "skip-validate"
	FlagBenchDuration             = "duration"
	FlagBenchInterval             = "interval"
	FlagBenchAPIVia               = "api-via"
	FlagBenchApplyDelay           = "apply-delay"
	FlagBenchSyncHeartbeats       = "sync-heartbeats"
	FlagBenchPadSize              = "pad-size"
	FlagBenchUpdateWorkers        = "update-workers"
	FlagBenchUpdateSleep          = "update-sleep"
	FlagBenchInspectWorkers       = "inspect-workers"
	FlagBenchInspectSleep         = "inspect-sleep"
	FlagBenchKinds                = "kinds"
	FlagBenchInspects             = "inspects"
	FlagBenchOpTimeout            = "op-timeout"
	FlagBenchInspectOneSwitch     = "inspect-one-switch"
	FlagBenchStats                = "stats"
	FlagBenchRounds               = "rounds"
	FlagBenchLogLines             = "log-lines"
	FlagBenchInstallTime          = "install-time"
	FlagBenchRetryDelay           = "retry-delay"
	FlagBenchMaxFailures          = "max-failures"
	FlagBenchVPCs                 = "vpcs"
	FlagBenchSubnets              = "subnets"
	FlagBenchServers              = "servers"
	FlagBenchMaxSubnetServers     = "max-subnet-servers"
	FlagBenchRepeats              = "repeats"
	FlagBenchRepeatInterval       = "repeat-interval"
	FlagBenchSpread               = "spread"
	FlagBenchRoundTimeout         = "round-timeout"
	FlagBenchPXE                  = "pxe"
	FlagBenchRelay                = "relay"
	FlagBenchSudo                 = "sudo"
)

// benchFabrics collects repeated --fabric values verbatim. A StringSliceFlag
// cannot be used: it splits every value on commas, which is exactly the
// separator the key=value syntax uses, and the separator is an app-wide
// setting that other flags rely on.
//
// The flag must not have aliases. After parsing, urfave/cli normalizeFlags
// copies a flag's value to each of its aliases by calling Set again, which
// would append a duplicate here. Its own slice flags avoid that through the
// Serializer interface; a plain Generic has no such escape.
type benchFabrics struct {
	values []string
}

var _ cli.Generic = (*benchFabrics)(nil)

func (b *benchFabrics) Set(value string) error {
	b.values = append(b.values, value)

	return nil
}

func (b *benchFabrics) String() string {
	return strings.Join(b.values, " ")
}

func main() {
	if err := Run(context.Background()); err != nil {
		// TODO what if slog isn't initialized yet?
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func Run(ctx context.Context) error {
	preview := os.Getenv("HHFAB_PREVIEW") == "true"

	var verbose, brief, yes bool
	verboseFlag := &cli.BoolFlag{
		Name:        "verbose",
		Aliases:     []string{"v"},
		Usage:       "verbose output (includes debug)",
		EnvVars:     []string{"HHFAB_VERBOSE"},
		Destination: &verbose,
		Category:    FlagCatGlobal,
	}
	briefFlag := &cli.BoolFlag{
		Name:        "brief",
		Aliases:     []string{"b"},
		Usage:       "brief output (only warn and error)",
		EnvVars:     []string{"HHFAB_BRIEF"},
		Destination: &brief,
		Category:    FlagCatGlobal,
	}
	yesFlag := &cli.BoolFlag{
		Name:        "yes",
		Aliases:     []string{"y"},
		Usage:       "assume yes",
		Destination: &yes,
	}
	yesCheck := func(_ *cli.Context) error {
		if !yes {
			return cli.Exit("\033[31mWARNING:\033[0m Potentially dangerous operation. Please confirm with --yes if you're sure.", 1)
		}

		return nil
	}

	defaultWorkDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getting current dir: %w", err)
	}

	var workDir string
	workDirFlag := &cli.StringFlag{
		Name:        "workdir",
		Usage:       "run as if hhfab was started in `PATH` instead of the current working directory",
		EnvVars:     []string{"HHFAB_WORK_DIR"},
		Value:       defaultWorkDir,
		Destination: &workDir,
		Category:    FlagCatGlobal,
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("getting user home dir: %w", err)
	}

	defaultCacheDir := filepath.Join(home, ".hhfab-cache")
	var cacheDir string
	cacheDirFlag := &cli.StringFlag{
		Name:        "cache-dir",
		Usage:       "use cache dir `DIR` for caching downloaded files",
		EnvVars:     []string{"HHFAB_CACHE_DIR"},
		Value:       defaultCacheDir,
		Destination: &cacheDir,
		Category:    FlagCatGlobal,
	}

	extraCacheDirs := cli.StringSlice{}
	extraCacheDirsFlag := &cli.StringSliceFlag{
		Name:        "extra-cache-dir",
		Usage:       "additional read-only cache `DIR`s (same layout as --cache-dir) to look up already downloaded files in, comma-separated or repeated",
		EnvVars:     []string{"HHFAB_EXTRA_CACHE_DIRS"},
		Destination: &extraCacheDirs,
		Category:    FlagCatGlobal,
	}

	fabricModes := []string{}
	for _, m := range meta.FabricModes {
		fabricModes = append(fabricModes, string(m))
	}

	hydrateModes := []string{}
	for _, m := range hhfab.HydrateModes {
		hydrateModes = append(hydrateModes, string(m))
	}

	var hydrateMode string
	hModeFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "hydrate-mode",
			Aliases:     []string{"hm"},
			Usage:       "set hydrate mode: one of " + strings.Join(hydrateModes, ", "),
			Value:       string(hhfab.HydrateModeIfNotPresent),
			Destination: &hydrateMode,
		},
	}

	var wgSpinesCount, wgFabricLinksCount, wgMeshLinksCount, wgOrphanLeafsCount uint
	var wgESLAGLeafGroups string
	var wgESLAGServers, wgUnbundledServers, wgBundledServers, wgMultiHomedServers uint
	var wgNoSwitches, wgNumberedLinks bool
	var wgExtraDomain bool
	var wgSharedLeafsCount uint
	var wgExtraFabric, wgInterconnectFabrics bool
	var wgGatewayUplinks uint
	var wgGatewayDriver string
	var wgGatewayWorkers uint
	var wgBGPExternals, wgStaticExternals, wgStaticExternalsProxy, wgExtESLAGConns, wgExtOrphanConns uint
	var wgDefaultSwitchProfile string
	wgSwitchProfileOverrides := cli.NewStringSlice()
	var wgServerPortBase string
	vlabWiringGenFlags := []cli.Flag{
		&cli.UintFlag{
			Name:        "spines-count",
			Usage:       "number of spines if fabric mode is spine-leaf",
			Destination: &wgSpinesCount,
		},
		&cli.UintFlag{
			Name:        "fabric-links-count",
			Usage:       "number of fabric links if fabric mode is spine-leaf",
			Destination: &wgFabricLinksCount,
		},
		&cli.UintFlag{
			Name:        "mesh-links-count",
			Usage:       "number of mesh links",
			Destination: &wgMeshLinksCount,
		},
		&cli.BoolFlag{
			Name:        "numbered-links",
			Usage:       "hydrate fabric and mesh links with /31s instead of leaving them for BGP unnumbered",
			Destination: &wgNumberedLinks,
		},
		&cli.StringFlag{
			Name:        "eslag-leaf-groups",
			Usage:       "eslag leaf groups (comma separated list of number of ESLAG switches in each group, should be 2-4 per group, e.g. 2,4,2 for 3 groups with 2, 4 and 2 switches)",
			Destination: &wgESLAGLeafGroups,
		},
		&cli.UintFlag{
			Name:        "orphan-leafs-count",
			Usage:       "number of orphan leafs",
			Destination: &wgOrphanLeafsCount,
		},
		&cli.BoolFlag{
			Name:        "extra-domain",
			Usage:       "add a second domain of as many spines; orphan leafs move to it (2 by default)",
			Destination: &wgExtraDomain,
		},
		&cli.UintFlag{
			Name:        "shared-leafs-count",
			Usage:       "number of orphan leafs in both domains, the last ones (default 1 with --extra-domain)",
			Destination: &wgSharedLeafsCount,
		},
		&cli.BoolFlag{
			Name:        "extra-fabric",
			Usage:       "generate a second fabric of two mesh leafs with a server each, with no gateway or virtual external",
			Destination: &wgExtraFabric,
		},
		&cli.BoolFlag{
			Name:        "interconnect-fabrics",
			Usage:       "connect a leaf of each fabric with an External on both sides, so the extra fabric can reach the internet through the main one",
			Destination: &wgInterconnectFabrics,
		},
		&cli.UintFlag{
			Name:        "eslag-servers",
			Usage:       "number of ESLAG servers to generate for ESLAG switches",
			Destination: &wgESLAGServers,
			Value:       2,
		},
		&cli.UintFlag{
			Name:        "unbundled-servers",
			Usage:       "number of unbundled servers to generate for switches (only for one of the first switch in the redundancy group or orphan switch)",
			Destination: &wgUnbundledServers,
			Value:       1,
		},
		&cli.UintFlag{
			Name:        "bundled-servers",
			Usage:       "number of bundled servers to generate for switches (only for one of the second switch in the redundancy group or orphan switch)",
			Destination: &wgBundledServers,
			Value:       1,
		},
		&cli.UintFlag{
			Name:        "multihomed-servers",
			Usage:       "number of multihomed servers (2 connections to 2 different leaves, preferably orphans)",
			Destination: &wgMultiHomedServers,
		},
		&cli.BoolFlag{
			Name:        "no-switches",
			Usage:       "do not generate any switches",
			Destination: &wgNoSwitches,
		},
		&cli.UintFlag{
			Name:        "gateway-uplinks",
			Usage:       "number of uplinks for gateway, if 0 defaults to the number of spines or mesh nodes (up to 2)",
			Destination: &wgGatewayUplinks,
		},
		&cli.StringFlag{
			Name:        "gateway-driver",
			Usage:       "gateway driver to use (one of: " + strings.Join(hhfab.GatewayDrivers, ", ") + ")",
			Destination: &wgGatewayDriver,
			Value:       hhfab.GatewayDriverKernel,
		},
		&cli.UintFlag{
			Name:        "gateway-workers",
			Usage:       "number of workers for gateway",
			Destination: &wgGatewayWorkers,
			Value:       hhfab.DefaultGatewayWorkers,
		},
		&cli.StringFlag{
			Name:  FlagGatewayLogLevel,
			Usage: "default log level for gateway",
			Value: "info",
		},
		&cli.StringSliceFlag{
			Name:  FlagGatewayTag,
			Usage: "tracing tag for gateway in format TAG=LOGLEVEL (can be repeated)",
		},
		&cli.UintFlag{
			Name:        "externals-bgp",
			Usage:       "number of BGP externals to generate",
			Destination: &wgBGPExternals,
		},
		&cli.UintFlag{
			Name:        "externals-static",
			Aliases:     []string{"externals-static-no-proxy"},
			Usage:       "number of static externals without proxy to generate",
			Destination: &wgStaticExternals,
		},
		&cli.UintFlag{
			Name:        "externals-static-proxy",
			Usage:       "number of static externals with proxy to generate",
			Destination: &wgStaticExternalsProxy,
		},
		&cli.UintFlag{
			Name:        "external-eslag-connections",
			Usage:       "number of external connections from ESLAG switches. NOTE: only 1 external connection in total is supported if using virtual switches",
			Destination: &wgExtESLAGConns,
		},
		&cli.UintFlag{
			Name:        "external-orphan-connections",
			Usage:       "number of external connections from orphan switches. NOTE: only 1 external connection in total is supported if using virtual switches",
			Destination: &wgExtOrphanConns,
		},
		&cli.StringFlag{
			Name:        "default-switch-profile",
			Aliases:     []string{"sp"},
			Usage:       "default switch profile to use for switches",
			Destination: &wgDefaultSwitchProfile,
			Value:       meta.SwitchProfileVS,
		},
		&cli.StringSliceFlag{
			Name:        "switch-profile-overrides",
			Aliases:     []string{"spo"},
			Usage:       "switch profile overrides to use for switches (name=profile)",
			Destination: wgSwitchProfileOverrides,
		},
		&cli.StringFlag{
			Name:        "server-port-base",
			Aliases:     []string{"port"},
			Usage:       "base for server port interfaces (e.g. enp2s for ports like enp2s1, enp2s2, etc.)",
			Destination: &wgServerPortBase,
			Value:       "enp2s",
		},
	}

	benchFabricList := &benchFabrics{}

	var accessName string
	accessNameFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "name",
			Aliases:     []string{"n"},
			Usage:       "name of the VM or HW to access",
			Destination: &accessName,
		},
	}

	var logFile *timberjack.Logger

	before := func(quiet bool) cli.BeforeFunc {
		return func(_ *cli.Context) error {
			if verbose && brief {
				return cli.Exit("verbose and brief are mutually exclusive", 1)
			}

			logLevel := slog.LevelInfo
			if verbose {
				logLevel = slog.LevelDebug
			} else if brief {
				logLevel = slog.LevelWarn
			}

			logW := os.Stderr

			logFile = &timberjack.Logger{
				Filename:    "/var/log/hhfab.log",
				MaxSize:     5, // MB
				MaxBackups:  4,
				MaxAge:      30, // days
				Compression: "gzip",
				FileMode:    0o644,
			}

			fileHandler := slog.NewTextHandler(logFile, &slog.HandlerOptions{
				Level: slog.LevelDebug,
			})

			slog.SetDefault(slog.New(slogmulti.Fanout(
				tint.NewTextHandler(logW, &tint.Options{
					Level:      logLevel,
					TimeFormat: time.TimeOnly,
					NoColor:    !isatty.IsTerminal(logW.Fd()),
				}),
				fileHandler,
			)))

			kubeHandler := slogmulti.Fanout(
				tint.NewTextHandler(logW, &tint.Options{
					Level:      slog.LevelInfo,
					TimeFormat: time.TimeOnly,
					NoColor:    !isatty.IsTerminal(logW.Fd()),
				}),
				fileHandler,
			)
			kctrl.SetLogger(logr.FromSlogHandler(kubeHandler))
			klog.SetSlogLogger(slog.New(kubeHandler))

			if quiet {
				return nil
			}

			args := []any{
				"version", version.Version,
			}

			if workDir != defaultWorkDir {
				args = append(args, "workdir", workDir)
			}

			if cacheDir != defaultCacheDir {
				args = append(args, "cache", cacheDir)
			}

			if len(extraCacheDirs.Value()) > 0 {
				args = append(args, "extraCaches", extraCacheDirs.Value())
			}

			slog.Info("Hedgehog Fabricator", args...)

			return nil
		}
	}

	defaultFlags := []cli.Flag{
		workDirFlag,
		cacheDirFlag,
		extraCacheDirsFlag,
		verboseFlag,
		briefFlag,
	}

	onReadyCommands := []string{}
	for _, cmd := range hhfab.AllOnReady {
		onReadyCommands = append(onReadyCommands, string(cmd))
	}

	buildModes := []string{}
	for _, m := range recipe.BuildModes {
		buildModes = append(buildModes, string(m))
	}

	reinstallModes := []string{}
	for _, m := range hhfab.ReinstallModes {
		reinstallModes = append(reinstallModes, string(m))
	}

	powerActions := []string{}
	for _, m := range pdu.Actions {
		powerActions = append(powerActions, string(m))
	}

	pduFlags := []cli.Flag{
		&cli.StringFlag{
			Name:    "pdu-username",
			Usage:   "PDU username to attempt a reboot (" + string(hhfab.ReinstallModeHardReset) + " mode only)",
			EnvVars: []string{hhfab.VLABEnvPDUUsername},
		},
		&cli.StringFlag{
			Name:    "pdu-password",
			Usage:   "PDU password to attempt a reboot (" + string(hhfab.ReinstallModeHardReset) + " mode only)",
			EnvVars: []string{hhfab.VLABEnvPDUPassword},
		},
	}

	hwModesUsage := fmt.Sprintf("%s reinstalls the ones not installed into this VLAB before, %s all of them, %s leaves them as is (if not set: %s)",
		hhfab.HWModeAuto, hhfab.HWModeReinstall, hhfab.HWModeDisabled, hhfab.HWModeAuto)

	bmcFlags := []cli.Flag{
		&cli.StringFlag{
			Name:    "bmc-username",
			Usage:   "BMC username to install hardware nodes",
			EnvVars: []string{hhfab.VLABEnvBMCUsername},
		},
		&cli.StringFlag{
			Name:    "bmc-password",
			Usage:   "BMC password to install hardware nodes",
			EnvVars: []string{hhfab.VLABEnvBMCPassword},
		},
	}
	showTechConsoleFlags := []cli.Flag{
		&cli.StringFlag{
			Name:    "switch-username",
			Usage:   "switch username for console show-tech",
			EnvVars: []string{hhfab.VLABEnvSwitchUsername},
		},
		&cli.StringFlag{
			Name:    "switch-password",
			Usage:   "switch password for console show-tech",
			EnvVars: []string{hhfab.VLABEnvSwitchPassword},
		},
	}

	builFlags := []cli.Flag{
		&cli.StringFlag{
			Name:    FlagNameBuildMode,
			Aliases: []string{"mode", "m"},
			Usage:   "build mode: one of " + strings.Join(buildModes, ", "),
			EnvVars: []string{"HHFAB_BUILD_MODE"},
			Value:   string(recipe.BuildModeISO),
		},
		&cli.StringFlag{
			Name:    FlagNameObservabilityTargets,
			Usage:   "inject extra observability targets",
			EnvVars: []string{"HHFAB_O11Y_TARGETS"},
		},
	}

	var joinToken string
	joinTokenFlags := []cli.Flag{
		&cli.StringFlag{
			Name:        "join-token",
			Aliases:     []string{"j", "join"},
			Usage:       "join token for the cluster",
			Category:    FlagCatGenConfig,
			Destination: &joinToken,
			EnvVars:     []string{hhfab.JoinTokenEnv},
		},
	}

	var saveJoinToken bool
	saveJoinTokenFlags := []cli.Flag{
		&cli.BoolFlag{
			Name:        "save-join-token",
			Usage:       "save join token passed using flag or env var to the config",
			Category:    FlagCatGenConfig,
			Destination: &saveJoinToken,
			EnvVars:     []string{"HHFAB_SAVE_JOIN_TOKEN"},
		},
	}

	cli.VersionFlag.(*cli.BoolFlag).Aliases = []string{"V"}
	app := &cli.App{
		Name:  "hhfab",
		Usage: "hedgehog fabricator - build, install and run hedgehog",
		Description: `Create Hedgehog configs, wiring diagram, build an installer and optionally run the virtual lab (VLAB):
	1.  Initialize working dir by running 'hhfab init', to use default creds use '--dev' (unsafe)
	2a. If building for physical environment, use 'hhfab sample' to generate sample wiring diagram
	2b. If building for VLAB, use 'hhfab vlab gen' to generate VLAB wiring diagram
	3.  Validate configs and wiring with 'hhfab validate' at any time (optional)
	4.  Build Hedgehog installer with 'hhfab build'
	5.  Use 'hhfab vlab up' to run VLAB (will run build automatically if needed)
		`,
		Version:                version.Version,
		Suggest:                true,
		UseShortOptionHandling: true,
		EnableBashCompletion:   true,
		Commands: []*cli.Command{
			{
				Name:  "init",
				Usage: "initializes working dir (current dir by default) with a new fab.yaml and other files",
				UsageText: strings.TrimSpace(strings.ReplaceAll(`
					Initialize a working dir: writes fab.yaml and .registry.yaml, and (re)creates include/ and result/.
					An existing fab.yaml is only replaced with -f/--force, and include/ and result/ are wiped on every run.

					The config is either generated from the flags in "Generate initial config" below, or taken from an
					existing file with -c/--config. Wiring files passed with -w/--wiring are validated and copied into
					include/, where 'hhfab validate', 'hhfab build' and 'hhfab vlab up' pick them up later.

					Templates:

					The -c config and every -w file are rendered as a Go text/template with sprig functions before they
					are validated, whatever their names, so a file with no template actions is imported unchanged. The
					config is always written as fab.yaml. Name a wiring template '<name>.tmpl.yaml' or '<name>.yaml.tmpl'
					and it is imported as 'include/<name>.yaml' -- keeping the .tmpl would make later commands re-read it
					as plain YAML. Rendering happens only here, at import time, so fab.yaml and include/ always end up
					holding plain YAML. Literal '{{' and '}}' have to be escaped, e.g. '{{ "{{" }}'.

					Pass values with --values (YAML files, repeatable, merged left to right) and --set (KEY=VALUE,
					applied last, repeatable); they are shared by the config and the wiring and need -c or -w to be
					passed. Keys may be dotted to nest, so '--set fabric.leafs.count=4' sets .Values.fabric.leafs.count.
					Values are parsed as YAML scalars: 4 is an int, 1.5 a float, and both true and yes are bools --
					quote to force a string, keeping the quotes from the shell, e.g. --set 'version="4"'. A list has to
					come from a values file, --set cannot express one.

					Template context:

					.Values             values from --values and --set
					.Version            hhfab version, e.g. v0.49.3 ("(devel)" in dev builds)
					.Release            user-facing release of the whole project, e.g. 26.04.0
					.Fab                the Fabricator, with defaults merged in and versions calculated
					.Controls .Nodes    control and fab nodes from the same config, keyed by name

					The config can't depend on itself, so when rendering it .Fab only holds the defaults: the default
					config and the component versions of this release (with no ONIE versions), before any spec.config
					or spec.overrides.versions from the config being rendered; .Controls and .Nodes are empty. The
					wiring is rendered after the config is evaluated, so there .Fab, .Controls and .Nodes are the actual
					ones, including the overrides. .Values, .Version and .Release are the same for both.

					.Values is a map, so referencing a key that was never set renders empty and the Helm idioms work:
					'{{ .Values.count | default 4 }}' and '{{ if .Values.gw }}'. Everything else is a Go struct, so a
					misspelled field is an error naming the offending type rather than something rendering empty. Look
					a node up with 'index .Controls "control-1"' and iterate with 'range $name, $c := .Controls' --
					map iteration is in key order, so the output is stable.

					Good practices:

					- Make the values you can't do without mandatory with 'required' (as in Helm). A missing or misspelled
					  value renders empty, and an empty field in the config silently falls back to the default, so
					  '--set vpi=...' would install with the default VIP. 'required' fails the init instead:
					    controlVIP: {{ required "set vip, e.g. --set vip=172.30.0.1/32" .Values.vip }}
					- Give optional values a default in the template, so a values file only has to hold what differs:
					    {{ .Values.spines | default 2 }}
					- Only the last key may be missing: '.Values.leafs.count' is an error when leafs was never set at
					  all. Use 'dig' for optional nested values:
					    {{ dig "leafs" "count" 2 .Values }}
					- Quote strings, so YAML doesn't re-type them (yes, on, 1.10, 0755) or trip on ':' and '#':
					    description: {{ .Values.description | quote }}
					  It can't undo how --set parsed a value though: '--set description=yes' is already the bool true
					  and renders as "true", pass --set 'description="yes"' for the string.
					- Separate objects generated in a loop with '---' and trim the whitespace before actions with '{{-'
					  to keep the output tidy (documents left empty or with only comments are skipped):
					    {{- range $i := until (int (dig "leafs" "count" 2 .Values)) }}
					    ---
					    apiVersion: wiring.githedgehog.com/v1beta1
					    kind: Switch
					    metadata:
					      name: leaf-{{ $i }}
					    ...
					    {{- end }}
					- In the wiring, derive from the evaluated config rather than repeating it in values, e.g.
					  '{{ .Fab.Spec.Config.Fabric.Mode }}' or '{{ len .Nodes }}' -- the config itself only sees defaults.
					- Keep per-environment values in files ('--values prod.yaml') and use --set for one-off overrides.
					- Review what was rendered: fab.yaml and include/ hold the result, and 'hhfab validate' checks it.

					Example command:

					$ hhfab init -c fab.tmpl.yaml -w topo.tmpl.yaml --values prod.yaml --set leafs.count=4

					Example template expressions:

					{{ .Fab.Spec.Config.Fabric.Mode }}              spine-leaf
					{{ .Fab.Spec.Config.Control.VIP }}              172.30.0.1/32
					{{ .Fab.Status.Versions.Fabric.API }}           v0.133.0
					{{ (index .Controls "control-1").Name }}        control-1
					{{ range $i := until (int .Values.leafs.count) }}...{{ end }}
					`, "					", "")),
				Flags: flatten(defaultFlags, joinTokenFlags, saveJoinTokenFlags, []cli.Flag{
					&cli.StringFlag{
						Name:    FlagNameRegistryRepo,
						Usage:   "download artifacts from `REPO`",
						EnvVars: []string{"HHFAB_REG_REPO"},
						Value:   hhfab.DefaultRepo,
					},
					&cli.StringFlag{
						Name:    FlagNameRegistryPrefix,
						Usage:   "prepend artifact names with `PREFIX`",
						EnvVars: []string{"HHFAB_REG_PREFIX"},
						Value:   hhfab.DefaultPrefix,
					},
					&cli.StringFlag{
						Name:    FlagNameConfig,
						Aliases: []string{"c"},
						Usage:   "use existing config file `PATH`; rendered as a Go template with sprig funcs, values available as .Values",
						EnvVars: []string{"HHFAB_CONFIG"},
					},
					&cli.BoolFlag{
						Name:    FlagNameForce,
						Aliases: []string{"f"},
						Usage:   "overwrite existing files",
						EnvVars: []string{"HHFAB_FORCE"},
					},
					&cli.StringSliceFlag{
						Name:    FlagNameWiring,
						Aliases: []string{"w"},
						Usage:   "include wiring diagram `FILE` with ext .yaml, .tmpl.yaml or .yaml.tmpl (any Fabric API objects); rendered as a Go template with sprig funcs, values available as .Values",
					},
					&cli.StringSliceFlag{
						Name:    FlagNameValues,
						Usage:   "read config and wiring template values from YAML `FILE`, repeatable and merged left-to-right",
						EnvVars: []string{"HHFAB_VALUES"},
					},
					&cli.StringSliceFlag{
						Name:    FlagNameSet,
						Usage:   "set config and wiring template value `KEY=VALUE` (e.g. leafs.count=4), applied on top of --values; values are parsed as YAML scalars (quote to force a string), use --values for lists",
						EnvVars: []string{"HHFAB_SET"},
					},
					&cli.StringFlag{
						Name:    FlagNameOverrides,
						Usage:   fmt.Sprintf("what to do if the imported config (-c) has spec.overrides, one of %v", hhfab.InitOverridesModes),
						EnvVars: []string{"HHFAB_OVERRIDES"},
						Value:   string(recipe.OverridesReject),
					},
					&cli.StringFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameFabricMode,
						Aliases:  []string{"mode", "m"},
						Usage:    "set fabric mode: one of " + strings.Join(fabricModes, ", "),
						Value:    string(meta.FabricModeSpineLeaf),
						EnvVars:  []string{"HHFAB_FABRIC_MODE"},
						Action: func(_ *cli.Context, mode string) error {
							if !slices.Contains(fabricModes, mode) {
								return fmt.Errorf("invalid fabric mode %q", mode) //nolint:err113
							}

							return nil
						},
					},
					&cli.StringSliceFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameTLSSAN,
						Aliases:  []string{"tls"},
						Usage:    "IPs and DNS names that will be used to access API",
						EnvVars:  []string{"HHFAB_TLS_SAN"},
					},
					&cli.StringSliceFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameDefaultAuthorizedKeys,
						Aliases:  []string{"keys"},
						Usage:    "default authorized `KEYS` for control and switch users",
						EnvVars:  []string{"HHFAB_AUTH_KEYS"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagCtrlNoPassAuth,
						Usage:    "disable SSH password authentication on control/fab nodes (requires authorized keys); ignored in --dev mode",
						Value:    true,
						EnvVars:  []string{"HHFAB_CTRL_NO_PASS_AUTH"},
					},
					&cli.StringFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameDefaultPasswordHash,
						Aliases:  []string{"passwd"},
						Usage:    "default password `HASH` for control and switch users",
						EnvVars:  []string{"HHFAB_PASSWD_HASH"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameDev,
						Usage:    "use default dev credentials (unsafe)",
						EnvVars:  []string{"HHFAB_DEV"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagExcludeNOSInstallers,
						Hidden:   !preview,
						Usage:    "[PREVIEW] exclude NOS installers for supported switch platforms by default",
						EnvVars:  []string{"HHFAB_EXCLUDE_NOS_INSTALLERS"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagUserProvidedNOS,
						Usage:    "don't include NOS images into the installer, upload them on the control node with kubectl hhfab nos upload instead",
						EnvVars:  []string{"HHFAB_USER_PROVIDED_NOS"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagIncludeONIE,
						Hidden:   !preview,
						Usage:    "[PREVIEW] include tested ONIE updaters for supported switches in the build",
						EnvVars:  []string{"HHFAB_INCLUDE_ONIE"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagIncludeBCM,
						Usage:    "include Broadcom SONiC support (default if no other platform support is included)",
						EnvVars:  []string{"HHFAB_INCLUDE_BCM"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagIncludeCLSP,
						Hidden:   !preview,
						Usage:    "[PREVIEW] include Celestica SONiC+ support",
						EnvVars:  []string{"HHFAB_INCLUDE_CLSP"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagIncludeCumulus,
						Usage:    "include NVIDIA Cumulus support",
						EnvVars:  []string{"HHFAB_INCLUDE_CUMULUS"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNameImportHostUpstream,
						Hidden:   !preview,
						Usage:    "[PREVIEW] import host repo/prefix and creds from docker config as an upstream registry mode and config (creds will be stored plain text)",
						EnvVars:  []string{"HHFAB_IMPORT_HOST_UPSTREAM"},
					},
					&cli.StringSliceFlag{
						Category: FlagCatGenConfig,
						Name:     FlagNodeMgmtLinks,
						Hidden:   !preview,
						Usage:    "[PREVIEW] management links (<node-name>=<pci-address> for pci passthrough for VLAB-only)",
						EnvVars:  []string{"HHFAB_NODE_MGMT_LINKS"},
					},
					&cli.BoolFlag{
						Category: FlagCatGenConfig,
						Name:     FlagGateway,
						Aliases:  []string{"gw"},
						Usage:    "enable gateway support and add at least one gateway node",
						EnvVars:  []string{"HHFAB_GATEWAY"},
					},
					&cli.IntFlag{
						Category: FlagCatGenConfig,
						Name:     FlagGateways,
						Aliases:  []string{"gws"},
						Usage:    "add specified number of gateway nodes",
						EnvVars:  []string{"HHFAB_GATEWAYS"},
					},
					&cli.StringFlag{
						Category: FlagCatGenConfig,
						Name:     FlagO11yDefaults,
						Usage:    "default values for observability configuration",
						EnvVars:  []string{"HHFAB_O11Y_DEFAULTS"},
					},
					&cli.StringSliceFlag{
						Category: FlagCatGenConfig,
						Name:     FlagO11yLabels,
						Usage:    "default labels for observability targets",
						EnvVars:  []string{"HHFAB_O11Y_LABELS"},
					},
				}),
				Before: before(false),
				Action: func(c *cli.Context) error {
					mgmtLinks := map[string]string{}
					for _, entry := range c.StringSlice(FlagNodeMgmtLinks) {
						parts := strings.Split(entry, "=")
						if len(parts) != 2 {
							return fmt.Errorf("invalid node management link format: %s", entry) //nolint:err113
						}

						if _, ok := mgmtLinks[parts[0]]; ok {
							return fmt.Errorf("duplicate node management link key: %s", parts[0]) //nolint:err113
						}
						mgmtLinks[parts[0]] = parts[1]
					}

					o11yLabels := map[string]string{}
					for _, entry := range c.StringSlice(FlagO11yLabels) {
						parts := strings.SplitN(entry, "=", 2)
						if len(parts) != 2 {
							return fmt.Errorf("invalid o11y label format: %s", entry) //nolint:err113
						}

						if _, ok := o11yLabels[parts[0]]; ok {
							return fmt.Errorf("duplicate o11y label key: %s", parts[0]) //nolint:err113
						}
						o11yLabels[parts[0]] = parts[1]
					}

					if err := hhfab.Init(ctx, hhfab.InitConfig{
						WorkDir:               workDir,
						CacheDir:              cacheDir,
						Repo:                  c.String(FlagNameRegistryRepo),
						Prefix:                c.String(FlagNameRegistryPrefix),
						ImportConfig:          c.String(FlagNameConfig),
						Force:                 c.Bool(FlagNameForce),
						Wiring:                c.StringSlice(FlagNameWiring),
						Values:                c.StringSlice(FlagNameValues),
						Set:                   c.StringSlice(FlagNameSet),
						Overrides:             recipe.OverridesMode(c.String(FlagNameOverrides)),
						ImportHostUpstream:    c.Bool(FlagNameImportHostUpstream),
						FabricMode:            meta.FabricMode(c.String(FlagNameFabricMode)),
						TLSSAN:                c.StringSlice(FlagNameTLSSAN),
						DefaultPasswordHash:   c.String(FlagNameDefaultPasswordHash),
						DefaultAuthorizedKeys: c.StringSlice(FlagNameDefaultAuthorizedKeys),
						Dev:                   c.Bool(FlagNameDev),
						ExcludeNOSInstallers:  c.Bool(FlagExcludeNOSInstallers),
						UserProvidedNOS:       c.Bool(FlagUserProvidedNOS),
						IncludeONIE:           c.Bool(FlagIncludeONIE),
						IncludeBCM:            c.Bool(FlagIncludeBCM),
						IncludeCLSP:           c.Bool(FlagIncludeCLSP),
						IncludeCumulus:        c.Bool(FlagIncludeCumulus),
						NoPassAuth:            c.Bool(FlagCtrlNoPassAuth),
						NodeManagementLinks:   mgmtLinks,
						Gateway:               c.Bool(FlagGateway),
						Gateways:              c.Int(FlagGateways),
						JoinToken:             joinToken,
						SaveJoinToken:         saveJoinToken,
						O11yDefaults:          fabapi.ObservabilityDefaults(c.String(FlagO11yDefaults)),
						O11yLabels:            o11yLabels,
					}); err != nil {
						return fmt.Errorf("initializing: %w", err)
					}

					return nil
				},
			},
			{
				Name:   "validate",
				Usage:  "validate config and wiring files",
				Flags:  flatten(defaultFlags, hModeFlags),
				Before: before(false),
				Action: func(_ *cli.Context) error {
					if err := hhfab.Validate(ctx, workDir, cacheDir, hhfab.HydrateMode(hydrateMode)); err != nil {
						return fmt.Errorf("validating: %w", err)
					}

					return nil
				},
			},
			{
				Name:  "diagram",
				Usage: "generate a diagram to visualze topology",
				UsageText: strings.TrimSpace(`
			Generate network topology diagrams in different formats from your wiring diagram.

			FORMATS:
			   drawio (default) - Creates a diagram.io file that can be opened with https://app.diagrams.net
			                      You can edit the diagram and export to various formats including PNG, SVG, PDF.

			   dot             - Creates a Graphviz DOT file that can be rendered using Graphviz tools:
			                      - Install Graphviz: https://graphviz.org/download
			                      - Convert to PNG: 'dot -Tpng vlab-diagram.dot -o vlab-diagram.png'
			                      - Convert to SVG: 'dot -Tsvg vlab-diagram.dot -o vlab-diagram.svg'
			                      - Convert to PDF: 'dot -Tpdf vlab-diagram.dot -o vlab-diagram.pdf'

			   mermaid         - Creates a Mermaid diagram compatible with mermaid.live or Markdown viewers:
			                      - View online: https://mermaid.live
			                      - Or use a Markdown editor with Mermaid support

			EXAMPLES:
			   # Generate default draw.io diagram
			   hhfab diagram

			   # Generate dot diagram for graphviz
			   hhfab diagram --format dot

			   # Generate draw.io diagram with custom style
			   hhfab diagram --format drawio --style hedgehog`),
				Flags: flatten(defaultFlags, []cli.Flag{
					&cli.StringFlag{
						Name:    "format",
						Aliases: []string{"f"},
						Usage: "diagram format: " + strings.Join(lo.Map(diagram.Formats,
							func(item diagram.Format, _ int) string { return string(item) }), ", "),
						Value: string(diagram.FormatDrawio),
					},
					&cli.StringFlag{
						Name:    "style",
						Aliases: []string{"s"},
						Usage: "diagram style (only applies to drawio format): " + strings.Join(lo.Map(diagram.StyleTypes,
							func(item diagram.StyleType, _ int) string { return string(item) }), ", "),
						Value: string(diagram.StyleTypeDefault),
					},
					&cli.StringFlag{
						Name:    "output",
						Aliases: []string{"o"},
						Usage:   "output file path for the generated diagram (default: result/diagram.{format})",
					},
					&cli.BoolFlag{
						Name:  "live",
						Usage: "load resources from actually running API instead of the config file (fab.yaml and include/*)",
					},
				}),
				Before: before(false),
				Action: func(c *cli.Context) error {
					format := diagram.Format(strings.ToLower(c.String("format")))
					styleType := diagram.StyleType(c.String("style"))
					if err := hhfab.Diagram(ctx, workDir, cacheDir, c.Bool("live"), format, styleType, c.String("output")); err != nil {
						return fmt.Errorf("failed to generate %s diagram: %w", format, err)
					}

					return nil
				},
			},
			{
				Name:   "versions",
				Usage:  "print versions of all components",
				Flags:  flatten(defaultFlags, hModeFlags),
				Before: before(false),
				Action: func(_ *cli.Context) error {
					if err := hhfab.Versions(ctx, workDir, cacheDir, hhfab.HydrateMode(hydrateMode)); err != nil {
						return fmt.Errorf("printing versions: %w", err)
					}

					return nil
				},
			},
			{
				Name:  "build",
				Usage: "build installers",
				Flags: flatten(defaultFlags, hModeFlags, builFlags, joinTokenFlags, []cli.Flag{
					&cli.BoolFlag{
						Name:    FlagNameBuildControls,
						Aliases: []string{"controls"},
						Usage:   "build control node(s)",
						Value:   true,
					},
					&cli.BoolFlag{
						Name:    FlagNameBuildGateways,
						Aliases: []string{"gateways"},
						Usage:   "build gateway node(s)",
						Value:   true,
					},
					&cli.StringSliceFlag{
						Name:    FlagNameBuildModeOverride,
						Usage:   "build mode for a control or node as <name>=<mode> (hardware ones are built as " + string(recipe.BuildModeISO) + " by default)",
						EnvVars: []string{"HHFAB_BUILD_MODE_OVERRIDE"},
					},
				}),
				Before: before(false),
				Action: func(c *cli.Context) error {
					modeOverrides, err := hhfab.ParseModeOverrides(c.StringSlice(FlagNameBuildModeOverride))
					if err != nil {
						return err //nolint:wrapcheck
					}

					if err := hhfab.Build(ctx, workDir, cacheDir, extraCacheDirs.Value(), hhfab.BuildOpts{
						HydrateMode:          hhfab.HydrateMode(hydrateMode),
						BuildMode:            recipe.BuildMode(c.String(FlagNameBuildMode)),
						ModeOverrides:        modeOverrides,
						BuildControls:        c.Bool(FlagNameBuildControls),
						BuildGateways:        c.Bool(FlagNameBuildGateways),
						SetJoinToken:         joinToken,
						ObservabilityTargets: c.String(FlagNameObservabilityTargets),
					}); err != nil {
						return fmt.Errorf("building: %w", err)
					}

					return nil
				},
			},
			{
				Name:  "precache",
				Usage: "precache artifacts (only ones needed for build command by default)",
				Flags: flatten(defaultFlags, []cli.Flag{
					&cli.BoolFlag{
						Name:  "all",
						Usage: "include all artifacts",
					},
					&cli.BoolFlag{
						Name:  "vlab",
						Usage: "include VLAB artifacts",
					},
				}),
				Before: before(false),
				Action: func(c *cli.Context) error {
					if err := hhfab.Precache(ctx, workDir, cacheDir, extraCacheDirs.Value(), hhfab.PrecacheOpts{
						All:  c.Bool("all"),
						VLAB: c.Bool("vlab"),
					}); err != nil {
						return fmt.Errorf("precaching: %w", err)
					}

					return nil
				},
			},
			{
				Name:  "support",
				Usage: "support dump helpers",
				Subcommands: []*cli.Command{
					{
						Name:      "extract",
						Usage:     "extract a support dump into a tree of files: metadata, objects, pod logs and gateway insights",
						ArgsUsage: "<dump" + support.FileExt + ">",
						Flags: []cli.Flag{
							verboseFlag,
							briefFlag,
							&cli.StringFlag{
								Name:    "output",
								Aliases: []string{"o"},
								Usage:   "directory to extract into, must not exist (default: the dump path without " + support.FileExt + ")",
							},
							&cli.BoolFlag{
								Name:  "strip-colors",
								Usage: "strip the ANSI color codes from the pod logs and gateway insights",
								Value: true,
							},
							&cli.BoolFlag{
								Name:  "ascii",
								Usage: "replace the box drawing and other decorations in the pod logs and gateway insights with ASCII",
							},
						},
						Before: before(true),
						Action: func(c *cli.Context) error {
							if c.NArg() != 1 {
								return cli.Exit("exactly one support dump file expected", 1)
							}

							if err := support.Extract(c.Args().First(), support.ExtractOpts{
								OutDir:      c.String("output"),
								StripColors: c.Bool("strip-colors"),
								ASCII:       c.Bool("ascii"),
							}); err != nil {
								return fmt.Errorf("extracting support dump: %w", err)
							}

							return nil
						},
					},
				},
			},
			{
				Name:  "vlab",
				Usage: "operate Virtual Lab",
				Subcommands: []*cli.Command{
					{
						Name:    "generate",
						Aliases: []string{"gen"},
						Usage:   "generate VLAB wiring diagram",
						Flags:   flatten(defaultFlags, vlabWiringGenFlags, []cli.Flag{yesFlag}),
						Before:  before(false),
						Action: func(c *cli.Context) error {
							overrides := map[string]string{}
							if wgSwitchProfileOverrides != nil {
								for _, override := range wgSwitchProfileOverrides.Value() {
									parts := strings.SplitN(override, "=", 2)
									if len(parts) != 2 {
										return fmt.Errorf("invalid switch profile override: %s", override) //nolint:err113
									}
									overrides[parts[0]] = parts[1]
								}
							}
							gwTags := map[string]string{}
							for _, entry := range c.StringSlice(FlagGatewayTag) {
								parts := strings.SplitN(entry, "=", 2)
								if len(parts) != 2 {
									return fmt.Errorf("invalid gateway tag format: %s", entry) //nolint:err113
								}
								key := strings.TrimSpace(parts[0])
								value := strings.TrimSpace(parts[1])
								if key == "" || value == "" {
									return fmt.Errorf("invalid gateway tag format (empty key or value): %s", entry) //nolint:err113
								}
								if _, ok := gwTags[key]; ok {
									return fmt.Errorf("duplicate gateway tag key: %s", key) //nolint:err113
								}
								gwTags[key] = value
							}

							builder := &hhfab.VLABBuilderDefault{
								SpinesCount:            uint8(wgSpinesCount),      //nolint:gosec
								FabricLinksCount:       uint8(wgFabricLinksCount), //nolint:gosec
								MeshLinksCount:         uint8(wgMeshLinksCount),   //nolint:gosec
								ESLAGLeafGroups:        wgESLAGLeafGroups,
								OrphanLeafsCount:       uint8(wgOrphanLeafsCount),  //nolint:gosec
								ESLAGServers:           uint8(wgESLAGServers),      //nolint:gosec
								UnbundledServers:       uint8(wgUnbundledServers),  //nolint:gosec
								BundledServers:         uint8(wgBundledServers),    //nolint:gosec
								MultiHomedServers:      uint8(wgMultiHomedServers), //nolint:gosec
								NoSwitches:             wgNoSwitches,
								GatewayUplinks:         uint8(wgGatewayUplinks), //nolint:gosec
								GatewayDriver:          wgGatewayDriver,
								GatewayWorkers:         uint8(wgGatewayWorkers), //nolint:gosec
								GatewayLogLevel:        c.String(FlagGatewayLogLevel),
								GatewayTags:            gwTags,
								ExtBGPCount:            uint8(wgBGPExternals),         //nolint:gosec
								ExtStaticCount:         uint8(wgStaticExternals),      //nolint:gosec
								ExtStaticProxyCount:    uint8(wgStaticExternalsProxy), //nolint:gosec
								ExtESLAGConnCount:      uint8(wgExtESLAGConns),        //nolint:gosec
								ExtOrphanConnCount:     uint8(wgExtOrphanConns),       //nolint:gosec
								ExtraDomain:            wgExtraDomain,
								SharedLeafsCount:       uint8(wgSharedLeafsCount), //nolint:gosec
								ExtraFabric:            wgExtraFabric,
								InterconnectFabrics:    wgInterconnectFabrics,
								YesFlag:                yes,
								DefaultSwitchProfile:   wgDefaultSwitchProfile,
								SwitchProfileOverrides: overrides,
								ServerPortBase:         wgServerPortBase,
								NumberedLinks:          wgNumberedLinks,
							}

							if err := hhfab.VLABGenerate(ctx, workDir, cacheDir, builder, hhfab.DefaultVLABGeneratedFile); err != nil {
								return fmt.Errorf("generating VLAB wiring diagram: %w", err)
							}

							return nil
						},
					},
					{
						Hidden:  !preview,
						Name:    "generate-gpu-rail",
						Aliases: []string{"gen-gpu-rail"},
						Usage:   "[PREVIEW] generate VLAB wiring diagram for GPU rail-optimized fabric with 8 rails, 4 leafs per scalable unit and VPCs/attachements",
						Flags: flatten(defaultFlags, []cli.Flag{
							&cli.UintFlag{
								Name:    "scalable-units",
								Aliases: []string{"units"},
								Usage:   "number of scalable units",
								Value:   1,
							},
							&cli.UintFlag{
								Name:  "vpcs",
								Usage: "number of VPCs",
								Value: 2,
							},
							&cli.UintFlag{
								Name:    "servers-per-vpc-per-scalable-unit",
								Aliases: []string{"servers"},
								Usage:   "number of servers per VPC per scalable unit",
								Value:   2,
							},
							// TODO dedup
							&cli.StringFlag{
								Name:        "default-switch-profile",
								Aliases:     []string{"sp"},
								Usage:       "default switch profile to use for switches",
								Destination: &wgDefaultSwitchProfile,
								Value:       meta.SwitchProfileVS,
							},
							// TODO dedup
							&cli.StringSliceFlag{
								Name:        "switch-profile-overrides",
								Aliases:     []string{"spo"},
								Usage:       "switch profile overrides to use for switches (name=profile)",
								Destination: wgSwitchProfileOverrides,
							},
							// TODO dedup
							&cli.StringFlag{
								Name:        "server-port-base",
								Aliases:     []string{"port"},
								Usage:       "base for server port interfaces (e.g. enp2s for ports like enp2s1, enp2s2, etc.)",
								Destination: &wgServerPortBase,
								Value:       "enp2s",
							},
							&cli.BoolFlag{
								Name:  "p2p",
								Usage: "create point-to-point annotations for vpc attachements",
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							// TODO dedup
							overrides := map[string]string{}
							if wgSwitchProfileOverrides != nil {
								for _, override := range wgSwitchProfileOverrides.Value() {
									parts := strings.SplitN(override, "=", 2)
									if len(parts) != 2 {
										return fmt.Errorf("invalid switch profile override: %s", override) //nolint:err113
									}
									overrides[parts[0]] = parts[1]
								}
							}

							builder := &hhfab.VLABBuilderGPURail{
								ScalableUnits:          c.Uint("scalable-units"),
								VPCs:                   c.Uint("vpcs"),
								ServersPerVPCPerUnit:   c.Uint("servers-per-vpc-per-scalable-unit"),
								P2P:                    c.Bool("p2p"),
								DefaultSwitchProfile:   wgDefaultSwitchProfile,
								SwitchProfileOverrides: overrides,
								ServerPortBase:         wgServerPortBase,
							}

							if err := hhfab.VLABGenerate(ctx, workDir, cacheDir, builder, hhfab.DefaultVLABGeneratedFile); err != nil {
								return fmt.Errorf("generating VLAB wiring diagram: %w", err)
							}

							return nil
						},
					},
					{
						Name:  "up",
						Usage: "run VLAB",
						Flags: flatten(defaultFlags, hModeFlags, builFlags, joinTokenFlags, pduFlags, bmcFlags, []cli.Flag{
							&cli.BoolFlag{
								Name:    FlagNameReCreate,
								Aliases: []string{"f"},
								Usage:   "recreate VLAB (destroy and create new config and VMs)",
							},
							&cli.BoolFlag{
								Name:    FlagNameKillStale,
								Usage:   "kill stale VMs automatically based on VM UUIDs used",
								EnvVars: []string{"HHFAB_KILL_STALE"},
								Value:   true,
							},
							&cli.StringFlag{
								Name:    FlagNameCumulusVXImage,
								Usage:   "local Cumulus VX qcow2 image to use for the Cumulus VX switches instead of downloading it",
								EnvVars: []string{"HHFAB_CUMULUS_VX_IMAGE"},
							},
							&cli.BoolFlag{
								Name:    FlagNameControlsRestricted,
								Usage:   "restrict control nodes from having access to the host (effectively access to internet)",
								EnvVars: []string{"HHFAB_CONTROLS_RESTRICTED"},
								Value:   true,
							},
							&cli.BoolFlag{
								Name:    FlagNameServersRestricted,
								Usage:   "restrict server nodes from having access to the host (effectively access to internet)",
								EnvVars: []string{"HHFAB_SERVERS_RESTRICTED"},
								Value:   true,
							},
							&cli.BoolFlag{
								Name:    FlagNameAutoUpgrade,
								Aliases: []string{"upgrade"},
								Usage:   "automatically upgrade all node(s), expected to be used after initial successful installation",
								EnvVars: []string{"HHFAB_AUTO_UPGRADE"},
								Value:   false,
							},
							&cli.StringFlag{
								Name:    FlagNameUpgradeOverrides,
								Usage:   fmt.Sprintf("what the upgrade does if fabricator spec.overrides don't match the installer ones, one of %v (empty is the upgrader default)", recipe.OverridesModes),
								EnvVars: []string{"HHFAB_UPGRADE_OVERRIDES"},
							},
							&cli.StringFlag{
								Name:    FlagNameHWSwitches,
								Usage:   "hardware switches over PDU: " + hwModesUsage,
								EnvVars: []string{hhfab.VLABEnvHWSwitches},
							},
							&cli.StringFlag{
								Name:    FlagNameHWNodes,
								Usage:   "hardware nodes over BMC: " + hwModesUsage,
								EnvVars: []string{hhfab.VLABEnvHWNodes},
							},
							&cli.StringFlag{
								Name:    FlagNameHW,
								Usage:   fmt.Sprintf("sets both --%s and --%s", FlagNameHWSwitches, FlagNameHWNodes),
								EnvVars: []string{hhfab.VLABEnvHW},
							},
							&cli.BoolFlag{
								Name:    FlagNameHWPowerOffUnused,
								Usage:   "power off the hardware switches and nodes with " + vlabcomp.UnusedAnnotation + "=true annotation",
								EnvVars: []string{hhfab.VLABEnvHWPowerOff},
								Value:   true,
							},
							&cli.BoolFlag{
								Name:  FlagNameFailFast,
								Usage: "exit on first error",
								Value: true,
							},
							&cli.BoolFlag{
								Name:    "inspect-pods-strict",
								Usage:   "fail the run (instead of warn) on container restarts in the fab namespace when using --ready=inspect-pods",
								EnvVars: []string{"HHFAB_INSPECT_PODS_STRICT"},
								Value:   false,
							},
							&cli.BoolFlag{
								Name:    FlagPauseOnFailure,
								Aliases: []string{"p"},
								Usage:   "pause running on-ready commands or release tests on failure (for troubleshooting)",
							},
							&cli.StringSliceFlag{
								Name:    FlagNameReady,
								Aliases: []string{"r"},
								Usage:   "run commands on all VMs ready (one of: " + strings.Join(onReadyCommands, ", ") + ")",
							},
							&cli.StringFlag{
								Name:    FlagOOBMgmtIface,
								Aliases: []string{"oob"},
								Usage:   "management (OOB network) interface name to be used to attach hardware devices (hlab)",
								EnvVars: []string{"HHFAB_OOB_MGMT_IFACE"},
							},
							&cli.BoolFlag{
								Name:    FlagNameCollectShowTech,
								Aliases: []string{"collect"},
								Usage:   "enable show-tech collection on failure paths",
								EnvVars: []string{"HHFAB_VLAB_COLLECT"},
							},
							&cli.BoolFlag{
								Name:    FlagNameForceCollectShowTech,
								Usage:   "force show-tech collection on all exits including success",
								EnvVars: []string{"HHFAB_VLAB_COLLECT_FORCE"},
							},
							&cli.StringFlag{
								Name:  FlagNameVPCMode,
								Usage: "VPC mode to be used for on-ready commands: empty is default (l2vni), l3vni, etc.",
							},
							&cli.UintFlag{
								Name:    "interface-mtu",
								Aliases: []string{"mtu"},
								Usage:   "interface MTU for server interfaces and VPCs advertised by DHCP when using on-ready commands (0 = auto: 9036 for non-VS, disabled for SONiC VS)",
								EnvVars: []string{"HHFAB_INTERFACE_MTU"},
							},
							&cli.StringSliceFlag{
								Name:    FlagReleaseTestRegexes,
								Aliases: []string{"rt-regex"},
								Usage:   "regex pattern to filter release tests (used when --ready=release-test)",
							},
							&cli.BoolFlag{
								Name:    FlagReleaseTestRegexesInvert,
								Aliases: []string{"rt-invert"},
								Usage:   "invert regex selection for release tests (used when --ready=release-test)",
							},
							&cli.BoolFlag{
								Name:    FlagReleaseTestOnReadyOnly,
								Aliases: []string{"rt-or"},
								Usage:   "run only the special on-ready suite (used when --ready=release-test)",
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "control-cpus",
								Usage:    fmt.Sprintf("override control node VM number of CPUs (if not set: %d)", hhfab.DefaultSizes.Control.CPU),
								EnvVars:  []string{"HHFAB_VLAB_CTRL_CPUS"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "control-ram",
								Usage:    fmt.Sprintf("override control node VM RAM (in MB) (if not set: %d)", hhfab.DefaultSizes.Control.RAM),
								EnvVars:  []string{"HHFAB_VLAB_CTRL_RAM"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "control-disk",
								Usage:    fmt.Sprintf("override control node VM disk size (in GB) (if not set: %d)", hhfab.DefaultSizes.Control.Disk),
								EnvVars:  []string{"HHFAB_VLAB_CTRL_DISK"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "gateway-cpus",
								Usage:    fmt.Sprintf("override gateway node VM number of CPUs (if not set: %d)", hhfab.DefaultSizes.Gateway.CPU),
								EnvVars:  []string{"HHFAB_VLAB_GW_CPUS"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "gateway-ram",
								Usage:    fmt.Sprintf("override gateway node VM RAM (in MB) (if not set: %d)", hhfab.DefaultSizes.Gateway.RAM),
								EnvVars:  []string{"HHFAB_VLAB_GW_RAM"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "gateway-disk",
								Usage:    fmt.Sprintf("override gateway node VM disk size (in GB) (if not set: %d)", hhfab.DefaultSizes.Gateway.Disk),
								EnvVars:  []string{"HHFAB_VLAB_GW_DISK"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "server-cpus",
								Usage:    fmt.Sprintf("override server VM number of CPUs (if not set: %d)", hhfab.DefaultSizes.Server.CPU),
								EnvVars:  []string{"HHFAB_VLAB_SRV_CPUS"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "server-ram",
								Usage:    fmt.Sprintf("override server VM RAM (in MB) (if not set: %d)", hhfab.DefaultSizes.Server.RAM),
								EnvVars:  []string{"HHFAB_VLAB_SRV_RAM"},
							},
							&cli.UintFlag{
								Category: FlagCatVMSizes,
								Name:     "server-disk",
								Usage:    fmt.Sprintf("override server VM disk size (in GB) (if not set: %d)", hhfab.DefaultSizes.Server.Disk),
								EnvVars:  []string{"HHFAB_VLAB_SRV_DISK"},
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							// vlab up validates them before any work
							onReady := make([]hhfab.OnReady, 0, len(c.StringSlice(FlagNameReady)))
							for _, readyRaw := range c.StringSlice(FlagNameReady) {
								onReady = append(onReady, hhfab.FromShortOnReady(readyRaw))
							}

							ifMTU, err := parseInterfaceMTU(c)
							if err != nil {
								return err
							}

							if err := hhfab.VLABUp(ctx, workDir, cacheDir, extraCacheDirs.Value(), hhfab.VLABUpOpts{
								HydrateMode:          hhfab.HydrateMode(hydrateMode),
								ReCreate:             c.Bool(FlagNameReCreate),
								BuildMode:            recipe.BuildMode(c.String(FlagNameBuildMode)),
								SetJoinToken:         joinToken,
								ObservabilityTargets: c.String(FlagNameObservabilityTargets),
								VMSizesOverrides: hhfab.VMSizes{
									Control: hhfab.VMSize{
										CPU:  c.Uint("control-cpus"),
										RAM:  c.Uint("control-ram"),
										Disk: c.Uint("control-disk"),
									},
									Gateway: hhfab.VMSize{
										CPU:  c.Uint("gateway-cpus"),
										RAM:  c.Uint("gateway-ram"),
										Disk: c.Uint("gateway-disk"),
									},
									Server: hhfab.VMSize{
										CPU:  c.Uint("server-cpus"),
										RAM:  c.Uint("server-ram"),
										Disk: c.Uint("server-disk"),
									},
								},
								HWModes: hhfab.HWModeFlags{
									All:      hhfab.HWMode(c.String(FlagNameHW)),
									Switches: hhfab.HWMode(c.String(FlagNameHWSwitches)),
									Nodes:    hhfab.HWMode(c.String(FlagNameHWNodes)),
								},
								VLABRunOpts: hhfab.VLABRunOpts{
									KillStale:                c.Bool(FlagNameKillStale),
									CumulusVXImage:           c.String(FlagNameCumulusVXImage),
									ControlsRestricted:       c.Bool(FlagNameControlsRestricted),
									ServersRestricted:        c.Bool(FlagNameServersRestricted),
									BuildMode:                recipe.BuildMode(c.String(FlagNameBuildMode)),
									AutoUpgrade:              c.Bool(FlagNameAutoUpgrade),
									UpgradeOverrides:         recipe.OverridesMode(c.String(FlagNameUpgradeOverrides)),
									FailFast:                 c.Bool(FlagNameFailFast),
									PauseOnFailure:           c.Bool(FlagPauseOnFailure),
									OnReady:                  onReady,
									OOBMgmtIface:             c.String(FlagOOBMgmtIface),
									CollectShowTech:          c.Bool(FlagNameCollectShowTech),
									ForceCollectShowTech:     c.Bool(FlagNameForceCollectShowTech),
									VPCMode:                  vpcapi.VPCMode(handleL2VNI(c.String(FlagNameVPCMode))),
									ReleaseTestRegexes:       c.StringSlice(FlagReleaseTestRegexes),
									ReleaseTestRegexesInvert: c.Bool(FlagReleaseTestRegexesInvert),
									ReleaseTestOnReadyOnly:   c.Bool(FlagReleaseTestOnReadyOnly),
									InterfaceMTU:             ifMTU,
									InspectPodsStrict:        c.Bool("inspect-pods-strict"),
									HWPowerOffUnused:         c.Bool(FlagNameHWPowerOffUnused),
									PDUUsername:              c.String("pdu-username"),
									PDUPassword:              c.String("pdu-password"),
									BMC: hhfab.BMCOpts{
										Username: c.String("bmc-username"),
										Password: c.String("bmc-password"),
									},
								},
							}); err != nil {
								return fmt.Errorf("running VLAB: %w", err)
							}

							return nil
						},
					},
					{
						Hidden: !preview,
						Name:   "air",
						Usage:  "[PREVIEW] generate nvidia air topology and helpers",
						Flags:  flatten(defaultFlags, hModeFlags),
						Before: before(false),
						Action: func(_ *cli.Context) error {
							if err := hhfab.AirGenerate(ctx, workDir, cacheDir, hhfab.HydrateMode(hydrateMode)); err != nil {
								return fmt.Errorf("air: %w", err)
							}

							return nil
						},
					},
					{
						Name:  "ssh",
						Usage: "ssh to a VLAB VM or HW if supported",
						Flags: flatten(defaultFlags, accessNameFlags, []cli.Flag{
							&cli.StringFlag{
								Name:    "username",
								Aliases: []string{"u"},
								Usage:   "target device ssh username",
								Value:   "admin",
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABSSH(ctx, workDir, cacheDir, accessName, c.String("username"), c.Args().Slice()); err != nil {
								return fmt.Errorf("ssh: %w", err)
							}

							return nil
						},
					},
					{
						Name:  "scp",
						Usage: "scp files to/from a VLAB VM or HW if supported (use ':path' for remote paths)",
						Description: `Prefix the remote path with ':' so it is resolved on the target device (-n).

Examples:
  Download a remote file into the current directory:
    hhfab vlab scp -n leaf-01 :/etc/hostname .
  Upload a local file to the device home dir:
    hhfab vlab scp -n leaf-01 ./patch.bin :~/patch.bin
  Recursively copy a remote directory (pass -r through to scp after --):
    hhfab vlab scp -n leaf-01 -- -r :/var/log/frr ./frr-logs`,
						Flags: flatten(defaultFlags, accessNameFlags, []cli.Flag{
							&cli.StringFlag{
								Name:    "username",
								Aliases: []string{"u"},
								Usage:   "target device scp username (default: admin for switches, core for servers)",
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABSCP(ctx, workDir, cacheDir, accessName, c.String("username"), c.Args().Slice()); err != nil {
								return fmt.Errorf("scp: %w", err)
							}

							return nil
						},
					},
					{
						Name:   "serial",
						Usage:  "get serial console of a VLAB VM or HW if supported",
						Flags:  flatten(defaultFlags, accessNameFlags),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABSerial(ctx, workDir, cacheDir, accessName, c.Args().Slice()); err != nil {
								return fmt.Errorf("serial: %w", err)
							}

							return nil
						},
					},
					{
						Name:   "seriallog",
						Usage:  "get serial console log of a VLAB VM or HW if supported",
						Flags:  flatten(defaultFlags, accessNameFlags),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABSerialLog(ctx, workDir, cacheDir, accessName, c.Args().Slice()); err != nil {
								return fmt.Errorf("serial log: %w", err)
							}

							return nil
						},
					},
					{
						Name:   "show-tech",
						Usage:  "collect diagnostic information from all VLAB devices",
						Flags:  flatten(defaultFlags, showTechConsoleFlags),
						Before: before(false),
						Action: func(_ *cli.Context) error {
							if err := hhfab.DoShowTech(ctx, workDir, cacheDir); err != nil {
								return fmt.Errorf("ssh: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "setup-vpcs",
						Aliases: []string{"vpcs"},
						Usage:   "setup VPCs and VPCAttachments for all servers and configure networking on them",
						Flags: flatten(defaultFlags, accessNameFlags, []cli.Flag{
							&cli.BoolFlag{
								Name:    "wait-switches-ready",
								Aliases: []string{"wait"},
								Usage:   "wait for switches to be ready before and after configuring VPCs and VPCAttachments",
								Value:   true,
							},
							&cli.BoolFlag{
								Name:    "force-cleanup",
								Aliases: []string{"f"},
								Usage:   "start with removing all existing VPCs and VPCAttachments",
							},
							&cli.StringFlag{
								Name:  "vlanns",
								Usage: "VLAN namespace for VPCs",
								Value: "default",
							},
							&cli.StringFlag{
								Name:  "ipns",
								Usage: "IPv4 namespace for VPCs",
								Value: "default",
							},
							&cli.IntFlag{
								Name:    "servers-per-subnet",
								Aliases: []string{"servers"},
								Usage:   "number of servers per subnet",
								Value:   1,
							},
							&cli.IntFlag{
								Name:    "subnets-per-vpc",
								Aliases: []string{"subnets"},
								Usage:   "number of subnets per VPC",
								Value:   1,
							},
							&cli.StringSliceFlag{
								Name:    "dns-servers",
								Aliases: []string{"dns"},
								Usage:   "DNS servers for VPCs advertised by DHCP",
							},
							&cli.StringSliceFlag{
								Name:    "time-servers",
								Aliases: []string{"ntp"},
								Usage:   "Time servers for VPCs advertised by DHCP",
							},
							&cli.UintFlag{
								Name:    "interface-mtu",
								Aliases: []string{"mtu"},
								Usage:   "interface MTU for VPCs advertised by DHCP",
							},
							&cli.StringFlag{
								Name:    FlagHashPolicy,
								Aliases: []string{"hash"},
								Usage:   "xmit_hash_policy for bond interfaces on servers [layer2|layer2+3|layer3+4|encap2+3|encap3+4|vlan+srcmac]",
								Value:   hhfab.HashPolicyL2And3,
							},
							&cli.StringFlag{
								Name:    FlagNameVPCMode,
								Aliases: []string{"mode"},
								Usage:   "VPC mode: empty (l2vni) by default or l3vni, etc",
							},
							&cli.BoolFlag{
								Name:    "keep-peerings",
								Aliases: []string{"peerings"},
								Usage:   "Do not delete all VPC, External and Gateway peerings before enforcing VPCs",
							},
							&cli.BoolFlag{
								Name:    "host-bgp",
								Aliases: []string{"hostbgp"},
								Usage:   "Configure the first subnet of each VPC as a host-bgp subnet",
							},
							&cli.BoolFlag{
								Name:   "p2p",
								Hidden: !preview,
								Usage:  "[PREVIEW] use point-to-point VPCAttachments (Cumulus only)",
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							ifMTU, err := parseInterfaceMTU(c)
							if err != nil {
								return err
							}

							if _, _, err := hhfab.DoVLABSetupVPCs(ctx, workDir, cacheDir, hhfab.SetupVPCsOpts{
								WaitSwitchesReady: c.Bool("wait-switches-ready"),
								ForceCleanup:      c.Bool("force-cleanup"),
								VLANNamespace:     c.String("vlanns"),
								IPv4Namespace:     c.String("ipns"),
								ServersPerSubnet:  c.Int("servers-per-subnet"),
								SubnetsPerVPC:     c.Int("subnets-per-vpc"),
								DNSServers:        c.StringSlice("dns-servers"),
								TimeServers:       c.StringSlice("time-servers"),
								InterfaceMTU:      ifMTU,
								HashPolicy:        c.String(FlagHashPolicy),
								VPCMode:           vpcapi.VPCMode(handleL2VNI(c.String(FlagNameVPCMode))),
								KeepPeerings:      c.Bool("keep-peerings"),
								HostBGPSubnet:     c.Bool("host-bgp"),
								P2P:               c.Bool("p2p"),
							}); err != nil {
								return fmt.Errorf("setup-vpcs: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "setup-peerings",
						Aliases: []string{"peers"},
						Usage:   "setup VPC and External Peerings per requests (remove all if empty)",
						UsageText: strings.TrimSpace(strings.ReplaceAll(`
							Setup test scenario with VPC/External Peerings by specifying requests in the format described below.

							Example command:

							$ hhfab vlab setup-peerings 1+2 2+4 1~as5835 2~as5835:subnets=sub1,sub2:prefixes=0.0.0.0/0,22.22.22.0/24

							Which will produce:
							1. VPC peering between vpc-01 and vpc-02
							2. VPC peering between vpc-02 and vpc-04
							3. External peering for vpc-01 with External as5835 with default vpc subnet and any routes from external permitted
							4. External peering for vpc-02 with External as5835 with subnets sub1 and sub2 exposed from vpc-02 and default route
							   from external permitted as well any route that belongs to 22.22.22.0/24

							VPC Peerings:

							1+2 -- VPC peering between vpc-01 and vpc-02
							1+2:gw -- same as above but using gateway peering, only valid if gateway is present
							demo-1+demo-2 -- VPC peering between vpc-demo-1 and vpc-demo-2

							External Peerings:

							1~as5835 -- external peering for vpc-01 with External as5835
							1~as5835:gw -- same as above but using gateway peering, only valid if gateway is present
							1~ -- external peering for vpc-01 with external if only one external is present for ipv4 namespace of vpc-01, allowing
								default subnet and any route from external
							1~:subnets=default@prefixes=0.0.0.0/0 -- external peering for vpc-01 with auth external with default vpc subnet and
								default route from external permitted
							1~as5835:s=default:p=default:gw -- same as above but via the gateway
							1~as5835:s=default,other:p=1.0.0.1/32_le32_ge32,22.22.22.0/24 -- two explicit prefixes allowed from the external,
								provided the external it is advertising them they will be imported and exposed to the VPC

							Gateway NAT options:

							These are available only when :gw is used. Options are per side of the peering; the examples below are for the
							first VPC in a VPC peering. For the second VPC, replace '1' with '2'; for external peerings, use 'ext' and 'vpc'
							instead to target respectively the external or the VPC in the peering (e.g. 'vpc-as' or 'ext-as').
							- vpc1-as / as1: expose NAT "as" prefixes (one or more CIDRs, comma-separated; use !CIDR for Not)
							- vpc1-nat / nat1: static|masquerade|port-forward (if *-as is set and *-nat omitted => static)
							- vpc1-pf / pf1: port-forward rules (required when *-nat=port-forward), comma-separated:
								tcp/80=8080,udp/10000-10010=20000-20010,443=8443

							Example of VPC↔VPC with NAT via gateway:
							1+2:gw:vpc1-as=10.10.0.0/24:vpc1-nat=masquerade:vpc2-as=172.16.0.0/16:vpc2-nat=static
							1+2:gw:as1=10.10.0.0/24:nat1=port-forward:pf1=tcp/80=8080:as2=172.16.0.0/16

							Example of VPC↔External with NAT via gateway:
							1~as5835:gw:vpc-as=10.10.0.1/32:vpc-nat=masquerade:ext-as=192.0.2.0/24:ext-nat=port-forward:ext-pf=udp/53=5353:p=1.0.0.0/8
						`, "							", "")),
						Flags: flatten(defaultFlags, accessNameFlags, []cli.Flag{
							&cli.BoolFlag{
								Name:    "wait-switches-ready",
								Aliases: []string{"wait"},
								Usage:   "wait for switches to be ready before and after configuring peerings",
								Value:   true,
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABSetupPeerings(ctx, workDir, cacheDir, hhfab.SetupPeeringsOpts{
								WaitSwitchesReady: c.Bool("wait-switches-ready"),
								Requests:          c.Args().Slice(),
							}); err != nil {
								return fmt.Errorf("setup-peerings: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "test-connectivity",
						Aliases: []string{"conns"},
						Usage:   "test connectivity between servers",
						Flags: flatten(defaultFlags, accessNameFlags, []cli.Flag{
							&cli.BoolFlag{
								Name:    "wait-switches-ready",
								Aliases: []string{"wait"},
								Usage:   "wait for switches to be ready before testing connectivity",
								Value:   true,
							},
							&cli.IntFlag{
								Name:  "pings",
								Usage: "number of pings to send between each pair of servers (0 to disable)",
								Value: 5,
							},
							&cli.IntFlag{
								Name:  "iperfs",
								Usage: "seconds of iperf3 test to run between each pair of reachable servers (0 to disable)",
								Value: 10,
							},
							&cli.Float64Flag{
								Name:  FlagIPerfsSpeed,
								Usage: "minimum speed in Mbits/s for iperf3 test to consider successful (0 to not check speeds)",
								Value: 8200,
							},
							&cli.IntFlag{
								Name:  "curls",
								Usage: "number of curl tests to run for each server to test external connectivity (0 to disable)",
								Value: 3,
							},
							&cli.StringSliceFlag{
								Name:    "source",
								Aliases: []string{"src"},
								Usage:   "server to use as source for connectivity tests (default: all servers)",
							},
							&cli.StringSliceFlag{
								Name:    "destination",
								Aliases: []string{"dst"},
								Usage:   "server to use as destination for connectivity tests (default: all servers)",
							},
							&cli.UintFlag{
								Name:  "dscp",
								Usage: "DSCP value to use for iperf3 tests (0 to disable DSCP)",
								Value: 0,
							},
							&cli.UintFlag{
								Name:  "tos",
								Usage: "TOS value to use for iperf3 tests (0 to disable TOS)",
								Value: 0,
							},
							&cli.BoolFlag{
								Name:    "all-servers",
								Aliases: []string{"all"},
								Usage:   "requires all servers to be attached to a VPC",
								Value:   false,
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							cliDSCP := c.Uint("dscp")
							if cliDSCP > 63 {
								return fmt.Errorf("dscp value must be between 0 and 63, got %d", cliDSCP) //nolint:err113
							}
							cliTOS := c.Uint("tos")
							if cliTOS > 255 {
								return fmt.Errorf("tos value must be between 0 and 255, got %d", cliTOS) //nolint:err113
							}
							if err := hhfab.DoVLABTestConnectivity(ctx, workDir, cacheDir, hhfab.TestConnectivityOpts{
								WaitSwitchesReady: c.Bool("wait-switches-ready"),
								PingsCount:        c.Int("pings"),
								IPerfsSeconds:     c.Int("iperfs"),
								IPerfsMinSpeed:    c.Float64(FlagIPerfsSpeed),
								CurlsCount:        c.Int("curls"),
								Sources:           c.StringSlice("source"),
								Destinations:      c.StringSlice("destination"),
								IPerfsDSCP:        uint8(cliDSCP),
								IPerfsTOS:         uint8(cliTOS),
								RequireAllServers: c.Bool("all-servers"),
							}); err != nil {
								return fmt.Errorf("test-connectivity: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "wait-switches",
						Aliases: []string{"wait"},
						Usage:   "wait for all switches to be ready",
						Flags:   defaultFlags,
						Before:  before(false),
						Action: func(_ *cli.Context) error {
							if err := hhfab.DoVLABWait(ctx, workDir, cacheDir); err != nil {
								return fmt.Errorf("wait: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "inspect-switches",
						Aliases: []string{"inspect"},
						Usage:   "wait for ready and inspect all switches",
						Flags: flatten(defaultFlags, []cli.Flag{
							&cli.IntFlag{
								Name:    "wait-applied-for",
								Aliases: []string{"wait", "w"},
								Usage:   "wait for switches being applied for this duration in seconds (0 to only wait for ready)",
								Value:   15,
							},
							&cli.BoolFlag{
								Name:  "strict",
								Usage: "fail if any switch is not ready or not inspected",
								Value: true,
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABInspect(ctx, workDir, cacheDir, hhfab.InspectOpts{
								WaitAppliedFor: time.Duration(c.Int64("wait-applied-for")) * time.Second,
								Strict:         c.Bool("strict"),
							}); err != nil {
								return fmt.Errorf("inspect: %w", err)
							}

							return nil
						},
					},
					{
						Name:    "inspect-pods",
						Aliases: []string{"pods"},
						Usage:   "check for unexpected container restarts in the fab namespace",
						Flags: flatten(defaultFlags, []cli.Flag{
							&cli.BoolFlag{
								Name:    "strict",
								Usage:   "fail (error) instead of warn if any container in the fab namespace has restarted",
								EnvVars: []string{"HHFAB_INSPECT_PODS_STRICT"},
								Value:   false,
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							if err := hhfab.DoVLABInspectPods(ctx, workDir, cacheDir, hhfab.InspectPodsOpts{
								Strict: c.Bool("strict"),
							}); err != nil {
								return fmt.Errorf("inspect-pods: %w", err)
							}

							return nil
						},
					},
					{
						Name:  "release-test",
						Usage: "run release tests on current VLAB instance",
						Flags: flatten(defaultFlags, []cli.Flag{
							&cli.StringSliceFlag{
								Name:    FlagRegEx,
								Aliases: []string{"r"},
								Usage:   "run only tests matched by regular expression. can be repeated",
							},
							&cli.BoolFlag{
								Name:    FlagInvertRegex,
								Aliases: []string{"i"},
								Usage:   "invert regex match",
							},
							&cli.StringFlag{
								Name:  FlagResultsFile,
								Usage: "path to a file to export test results to in JUnit XML format",
							},
							&cli.BoolFlag{
								Name:    FlagExtended,
								Aliases: []string{"e"},
								Usage:   "run extended tests",
							},
							&cli.BoolFlag{
								Name:    FlagNameFailFast,
								Aliases: []string{"f"},
								Usage:   "stop testing on first failure",
							},
							&cli.BoolFlag{
								Name:    FlagPauseOnFailure,
								Aliases: []string{"p"},
								Usage:   "pause testing on each scenario failure (for troubleshooting)",
							},
							&cli.StringFlag{
								Name:    FlagHashPolicy,
								Aliases: []string{"hash"},
								Usage:   "xmit_hash_policy for bond interfaces on servers [layer2|layer2+3|layer3+4|encap2+3|encap3+4|vlan+srcmac]",
								Value:   hhfab.HashPolicyL2And3,
							},
							&cli.StringFlag{
								Name:    FlagNameVPCMode,
								Aliases: []string{"mode"},
								Usage:   "VPC mode: empty (l2vni) by default or l3vni, etc",
							},
							&cli.BoolFlag{
								Name:    FlagListTests,
								Aliases: []string{"list", "l"},
								Usage:   "list all available tests and exit",
							},
							&cli.BoolFlag{
								Name:    FlagShowTech,
								Aliases: []string{"s"},
								Usage:   "collect show-tech diagnostics on failure",
								Value:   true,
							},
							&cli.Float64Flag{
								Name:  FlagIPerfsSpeed,
								Usage: "minimum speed in Mbits/s for iperf3 test to consider successful (0 to not check speeds)",
								Value: 8200,
							},
							&cli.BoolFlag{
								Name:    FlagOnReadyOnly,
								Aliases: []string{"on-ready", "o"},
								Usage:   "Run only the special OnReady test suite, replacing old on-ready vlab jobs",
							},
						}),
						Before: before(false),
						Action: func(c *cli.Context) error {
							iperfsSpeed := c.Float64(FlagIPerfsSpeed)
							if iperfsSpeed < 0 {
								return fmt.Errorf("--%s must be >= 0, got %g", FlagIPerfsSpeed, iperfsSpeed) //nolint:err113
							}
							opts := hhfab.ReleaseTestOpts{
								Regexes:        c.StringSlice(FlagRegEx),
								InvertRegex:    c.Bool(FlagInvertRegex),
								ResultsFile:    c.String(FlagResultsFile),
								Extended:       c.Bool(FlagExtended),
								FailFast:       c.Bool(FlagNameFailFast),
								PauseOnFailure: c.Bool(FlagPauseOnFailure),
								HashPolicy:     c.String(FlagHashPolicy),
								VPCMode:        vpcapi.VPCMode(handleL2VNI(c.String(FlagNameVPCMode))),
								ListTests:      c.Bool(FlagListTests),
								ShowTechDump:   c.Bool(FlagShowTech),
								IPerfsMinSpeed: iperfsSpeed,
								OnReadyTest:    c.Bool(FlagOnReadyOnly),
							}
							if err := hhfab.DoVLABReleaseTest(ctx, workDir, cacheDir, opts); err != nil {
								return fmt.Errorf("release-test: %w", err)
							}

							return nil
						},
					},
					{
						Hidden: !preview,
						Name:   "bench",
						Usage:  "[PREVIEW] generate and drive a synthetic fabric to find control plane scalability limits",
						Description: `Generates large synthetic topologies against a switchless VLAB and simulates
switch agent activity, to find where the Fabric control plane gets slow or breaks.

The unit of scale is a "fabric": an isolated spine-leaf fabric sharing nothing with
the others - its own switches, VLANNamespace, IPv4Namespace and VPCs. Repeat --fabric
for each one; the order determines its address block, so keep it stable between runs.

Intended to run against a control-node-only VLAB:
  hhfab init --dev && hhfab vlab gen --no-switches && hhfab vlab up`,
						Subcommands: []*cli.Command{
							{
								Name:  "init",
								Usage: "generate and apply the benchmark topology",
								UsageText: `hhfab vlab bench init --fabric name=dc1 [--fabric name=dc2,...]

Keys (with defaults): name (required, <=7 chars), domains=1, spines=32, leaves=64,
fabric-links=1, fabric-unnum=false, server-ports=32, server-breakout=4x200G,
sysname-override=50, vpcs=1, attach=1, peerings=0, profile=celestica-ds5000

sysname-override is the percentage of servers, spread evenly, that are expected
to advertise an LLDP system name other than their own: <server>-b.

Each fabric is one Fabric object with its own ASNs. With domains=N it has N
spine layers, each a full copy of every other count, and nothing crosses from
one to another.`,
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.GenericFlag{
										Name:     FlagBenchFabric,
										Usage:    "fabric to generate as key=value pairs, repeat for more than one",
										Required: true,
										Value:    benchFabricList,
									},
									&cli.IntFlag{
										Name:  FlagBenchWorkers,
										Usage: "apply concurrency",
										Value: bench.DefaultWorkers,
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "client QPS (client-go defaults to 5, which throttles the loader)",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "client burst",
										Value: bench.DefaultBurst,
									},
									&cli.StringFlag{
										Name:  FlagBenchPhase,
										Usage: "stop after this apply phase: one of " + strings.Join(bench.Phases, ", "),
									},
									&cli.BoolFlag{
										Name:  FlagBenchDryRun,
										Usage: "generate and validate only, without touching the cluster",
									},
									&cli.StringFlag{
										Name:  FlagBenchOut,
										Usage: "write the generated objects to `FILE` instead of stdout (with --dry-run)",
									},
									&cli.BoolFlag{
										Name:  FlagBenchSkipValidate,
										Usage: "skip local validation and rely on the admission webhooks, which is faster on a large run",
									},
									&cli.BoolFlag{
										Name:  FlagNameForce,
										Usage: "proceed even if the cluster has switches the bench did not create",
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchInit(ctx, workDir, cacheDir, hhfab.BenchInitOpts{
										Fabrics:      benchFabricList.values,
										Workers:      c.Int(FlagBenchWorkers),
										QPS:          float32(c.Float64(FlagBenchQPS)),
										Burst:        c.Int(FlagBenchBurst),
										Phase:        c.String(FlagBenchPhase),
										Force:        c.Bool(FlagNameForce),
										DryRun:       c.Bool(FlagBenchDryRun),
										Out:          c.String(FlagBenchOut),
										SkipValidate: c.Bool(FlagBenchSkipValidate),
									}); err != nil {
										return fmt.Errorf("bench init: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "agents",
								Usage: "simulate switch agents heartbeating against the Agent objects",
								Description: `Runs one goroutine per Agent, each with its own client built from that
switch's own ServiceAccount kubeconfig and its own connection, so the apiserver
sees N distinct identities rather than one multiplexed client.

Each agent reports its spec as applied, so the fabric reads as healthy to
inspect and wait-switches rather than as a fabric that never converged.`,
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.DurationFlag{
										Name:  FlagBenchDuration,
										Usage: "how long to run; unset runs until interrupted",
									},
									&cli.DurationFlag{
										Name:  FlagBenchInterval,
										Usage: "heartbeat interval, matching the real agent by default",
										Value: fabapi.DefaultAgentHeartbeatInterval,
									},
									&cli.DurationFlag{
										Name:  FlagBenchApplyDelay,
										Usage: "how long a simulated apply takes between its two status writes, 0 to measure the control plane alone",
										Value: bench.DefaultApplyDelay,
									},
									&cli.StringSliceFlag{
										Name:  FlagBenchOnly,
										Usage: "only simulate agents whose name starts with `PREFIX` (default: all)",
									},
									&cli.StringFlag{
										Name:  FlagBenchAPIVia,
										Usage: "how agents reach the API: " + bench.APIViaBridgeIP + " (the control VIP over the management bridge, like real switches, from the last address of the management subnet, added to the bridge with sudo if missing) or " + bench.APIViaHostfwd + " (the VLAB port forward, through the VM's user-mode networking, which does not hold up under a large fleet)",
										Value: bench.APIViaBridgeIP,
									},
									&cli.BoolFlag{
										Name:  FlagBenchSyncHeartbeats,
										Usage: "drop the per-agent phase offset so every agent writes at once",
									},
									&cli.StringFlag{
										Name:  FlagBenchPadSize,
										Usage: "pad each Agent to at least this total object `SIZE` (e.g. 100KB, 256KiB), spec included, to sweep object size; empty leaves it at its natural size",
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "QPS for the discovery client",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "burst for the discovery client",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchAgents(ctx, workDir, cacheDir, hhfab.BenchAgentsOpts{
										Duration:       c.Duration(FlagBenchDuration),
										Interval:       c.Duration(FlagBenchInterval),
										ApplyDelay:     c.Duration(FlagBenchApplyDelay),
										Agents:         c.StringSlice(FlagBenchOnly),
										APIVia:         c.String(FlagBenchAPIVia),
										SyncHeartbeats: c.Bool(FlagBenchSyncHeartbeats),
										PadSize:        c.String(FlagBenchPadSize),
										QPS:            float32(c.Float64(FlagBenchQPS)),
										Burst:          c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench agents: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "boots",
								Usage: "simulate every switch reinstalling itself from fabric-boot through ONIE, all at once",
								Description: `Runs one goroutine per bench switch, all released at the same instant: the
worst case of a whole datacenter powering up into ONIE together. Each switch
requests its installer the way ONIE does, by serial and MAC, from fabric-boot on
the control VIP over the management bridge, reads all of it, then posts its
install log back line by line as the installer would. fabric-boot admits a few
downloads at a time and turns the rest away; they retry after a delay.

Every switch installs once per round, and each round starts the whole fleet
together once the last switch is through the previous one, so every round is
the worst case again. A line is printed as each round ends with how long it
took, and the run ends after --rounds with a summary of the whole fleet.

Switches need boot serials and MACs, which bench init sets.`,
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.IntFlag{
										Name:  FlagBenchRounds,
										Usage: "how many times every switch installs",
										Value: bench.DefaultBootRounds,
									},
									&cli.StringSliceFlag{
										Name:  FlagBenchOnly,
										Usage: "only boot switches whose name starts with `PREFIX` (default: all)",
									},
									&cli.IntFlag{
										Name:  FlagBenchLogLines,
										Usage: "log lines each install posts to fabric-boot",
										Value: bench.DefaultBootLogLines,
									},
									&cli.DurationFlag{
										Name:  FlagBenchInstallTime,
										Usage: "how long an install takes after the download, with its log lines spread over it",
										Value: bench.DefaultBootInstallTime,
									},
									&cli.DurationFlag{
										Name:  FlagBenchRetryDelay,
										Usage: "how long a switch waits before retrying a download fabric-boot turned away or that failed, with jitter",
										Value: bench.DefaultBootRetryDelay,
									},
									&cli.IntFlag{
										Name:  FlagBenchMaxFailures,
										Usage: "failed downloads, not counting being turned away by the throttle, before a switch gives up on a round",
										Value: bench.DefaultBootMaxFailures,
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "QPS for the discovery client",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "burst for the discovery client",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchBoots(ctx, workDir, cacheDir, hhfab.BenchBootsOpts{
										Rounds:      c.Int(FlagBenchRounds),
										Switches:    c.StringSlice(FlagBenchOnly),
										LogLines:    c.Int(FlagBenchLogLines),
										InstallTime: c.Duration(FlagBenchInstallTime),
										RetryDelay:  c.Duration(FlagBenchRetryDelay),
										MaxFailures: c.Int(FlagBenchMaxFailures),
										QPS:         float32(c.Float64(FlagBenchQPS)),
										Burst:       c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench boots: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "dhcp",
								Usage: "storm fabric-dhcpd with a fleet of servers booting through DHCP at once",
								Description: `Creates its own DHCP VPCs (L3VNI, no attachments) in dedicated bench-dhcp
VLAN and IPv4 namespaces, spreads --servers servers evenly over them, --subnets
subnets per VPC and as many VPCs as --max-subnet-servers needs unless --vpcs says,
and simulates every server booting at once through a DHCP relay. The
relay is a bench leaf's management IP, which dhcpd accepts relayed requests
from, put on the management bridge; nothing else from bench init is used.

Each round starts from an empty dhcpd: the DHCP VPCs are deleted and created
again. Then every server does a full DORA and its first renewal, followed by
--repeats REQUESTs alternating its own IP and an IP another server holds. With
--pxe a PXE firmware DORA comes first, as UEFI firmware does it.

It reports how long every round took, latencies, retransmits and how dhcpd
answered the repeats, and counts plain misbehaviour such as an IP handed to two
servers, 0.0.0.0 replies or leases missing from dhcpd's own record.

The relay binds UDP port 67, which needs root: run it under sudo, or with --sudo
to have it re-run itself under sudo.`,
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.IntFlag{
										Name:  FlagBenchServers,
										Usage: "servers in total, spread evenly over the subnets",
										Value: bench.DefaultDHCPServers,
									},
									&cli.IntFlag{
										Name:  FlagBenchSubnets,
										Usage: "subnets per VPC",
										Value: bench.DefaultDHCPSubnets,
									},
									&cli.IntFlag{
										Name:  FlagBenchVPCs,
										Usage: "DHCP VPCs to create, 0 for as many as --max-subnet-servers needs",
										Value: bench.DefaultDHCPVPCs,
									},
									&cli.IntFlag{
										Name:  FlagBenchMaxSubnetServers,
										Usage: "most servers per subnet when picking the number of VPCs",
										Value: bench.DefaultDHCPMaxSubnetServers,
									},
									&cli.IntFlag{
										Name:  FlagBenchRounds,
										Usage: "rounds, each starting from an empty dhcpd",
										Value: bench.DefaultDHCPRounds,
									},
									&cli.IntFlag{
										Name:  FlagBenchRepeats,
										Usage: "REQUESTs each server sends after it is bound, alternating its own IP and one another server holds",
										Value: bench.DefaultDHCPRepeats,
									},
									&cli.DurationFlag{
										Name:  FlagBenchRepeatInterval,
										Usage: "pause before each repeat, with jitter",
										Value: bench.DefaultDHCPRepeatInterval,
									},
									&cli.DurationFlag{
										Name:  FlagBenchSpread,
										Usage: "spread each round's starts over this long; 0 starts every server at once",
									},
									&cli.DurationFlag{
										Name:  FlagBenchRoundTimeout,
										Usage: "how long a round may take; servers without a lease by then count as unbound",
										Value: bench.DefaultDHCPRoundTimeout,
									},
									&cli.BoolFlag{
										Name:  FlagBenchPXE,
										Usage: "boot every server through a PXE firmware DORA before the OS one, as UEFI firmware does",
									},
									&cli.StringFlag{
										Name:  FlagBenchRelay,
										Usage: "bench leaf `NAME` to relay as (default: the first bench leaf)",
									},
									&cli.BoolFlag{
										Name:  FlagBenchSudo,
										Usage: "re-run under sudo when not root, which binding port 67 needs",
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "QPS for the API client",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "burst for the API client",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchDHCP(ctx, workDir, cacheDir, hhfab.BenchDHCPOpts{
										Servers:          c.Int(FlagBenchServers),
										Subnets:          c.Int(FlagBenchSubnets),
										VPCs:             c.Int(FlagBenchVPCs),
										MaxSubnetServers: c.Int(FlagBenchMaxSubnetServers),
										Rounds:           c.Int(FlagBenchRounds),
										Repeats:          c.Int(FlagBenchRepeats),
										RepeatInterval:   c.Duration(FlagBenchRepeatInterval),
										Spread:           c.Duration(FlagBenchSpread),
										RoundTimeout:     c.Duration(FlagBenchRoundTimeout),
										PXE:              c.Bool(FlagBenchPXE),
										Relay:            c.String(FlagBenchRelay),
										Sudo:             c.Bool(FlagBenchSudo),
										QPS:              float32(c.Float64(FlagBenchQPS)),
										Burst:            c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench dhcp: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "users",
								Usage: "simulate operators changing objects and running inspect against the fabric",
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.DurationFlag{
										Name:  FlagBenchDuration,
										Usage: "how long to run; unset runs until interrupted",
									},
									&cli.IntFlag{
										Name:  FlagBenchUpdateWorkers,
										Usage: "operators changing objects, each with its own uncached client",
										Value: bench.DefaultUpdateWorkers,
									},
									&cli.DurationFlag{
										Name:  FlagBenchUpdateSleep,
										Usage: "think time between changes, per worker",
										Value: bench.DefaultUpdateSleep,
									},
									&cli.IntFlag{
										Name:  FlagBenchInspectWorkers,
										Usage: "operators running inspect, each with its own uncached client",
										Value: bench.DefaultInspectWorkers,
									},
									&cli.DurationFlag{
										Name:  FlagBenchInspectSleep,
										Usage: "think time between inspects, per worker",
										Value: bench.DefaultInspectSleep,
									},
									&cli.StringSliceFlag{
										Name:  FlagBenchKinds,
										Usage: "object `KIND`s to change, comma-separated or repeated",
										Value: cli.NewStringSlice(bench.DefaultUserKinds...),
									},
									&cli.StringSliceFlag{
										Name:  FlagBenchInspects,
										Usage: "inspect `COMMAND`s to run, comma-separated or repeated",
										Value: cli.NewStringSlice(bench.DefaultUserInspects...),
									},
									&cli.StringSliceFlag{
										Name:  FlagBenchOnly,
										Usage: "only touch these fabrics by `NAME`, comma-separated or repeated (default: all)",
									},
									&cli.DurationFlag{
										Name:  FlagBenchOpTimeout,
										Usage: "bound on one operation, so a stuck inspect cannot stall a worker for the run",
										Value: bench.DefaultOpTimeout,
									},
									&cli.BoolFlag{
										Name:  FlagBenchInspectOneSwitch,
										Usage: "scope lldp/bgp/bfd to one random switch; by default they run unscoped, as an operator runs them, which is far more expensive",
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "per-worker client QPS",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "per-worker client burst",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchUsers(ctx, workDir, cacheDir, hhfab.BenchUsersOpts{
										Duration:         c.Duration(FlagBenchDuration),
										UpdateWorkers:    c.Int(FlagBenchUpdateWorkers),
										UpdateSleep:      c.Duration(FlagBenchUpdateSleep),
										InspectWorkers:   c.Int(FlagBenchInspectWorkers),
										InspectSleep:     c.Duration(FlagBenchInspectSleep),
										Kinds:            c.StringSlice(FlagBenchKinds),
										Inspects:         c.StringSlice(FlagBenchInspects),
										Fabrics:          c.StringSlice(FlagBenchOnly),
										OpTimeout:        c.Duration(FlagBenchOpTimeout),
										InspectOneSwitch: c.Bool(FlagBenchInspectOneSwitch),
										QPS:              float32(c.Float64(FlagBenchQPS)),
										Burst:            c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench users: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "sample",
								Usage: "record etcd size, compaction and control node memory over time for bench health to read back",
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.DurationFlag{
										Name:  FlagBenchDuration,
										Usage: "how long to sample for; unset samples until interrupted",
									},
									&cli.DurationFlag{
										Name:  FlagBenchInterval,
										Usage: "time between samples",
										Value: bench.DefaultSampleInterval,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchSample(ctx, workDir, cacheDir, hhfab.BenchSampleOpts{
										Duration: c.Duration(FlagBenchDuration),
										Interval: c.Duration(FlagBenchInterval),
									}); err != nil {
										return fmt.Errorf("bench sample: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "health",
								Usage: "show object counts, agent health, etcd and control node state",
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.BoolFlag{
										Name:  FlagBenchStats,
										Usage: "read object counts, agent sizes and fabric convergence from the API; listing every Agent pulls its full status, so turn this off to read etcd and the node without loading a run in flight",
										Value: true,
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "client QPS",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "client burst",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchHealth(ctx, workDir, cacheDir, hhfab.BenchHealthOpts{
										Stats: c.Bool(FlagBenchStats),
										QPS:   float32(c.Float64(FlagBenchQPS)),
										Burst: c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench health: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "clean",
								Usage: "remove everything the benchmark created",
								Flags: flatten(defaultFlags, []cli.Flag{
									&cli.StringSliceFlag{
										Name:  FlagBenchOnly,
										Usage: "only remove these fabrics by `NAME`, comma-separated or repeated (default: all)",
									},
									&cli.Float64Flag{
										Name:  FlagBenchQPS,
										Usage: "client QPS",
										Value: bench.DefaultQPS,
									},
									&cli.IntFlag{
										Name:  FlagBenchBurst,
										Usage: "client burst",
										Value: bench.DefaultBurst,
									},
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := hhfab.DoVLABBenchClean(ctx, workDir, cacheDir, hhfab.BenchCleanOpts{
										Fabrics: c.StringSlice(FlagBenchOnly),
										QPS:     float32(c.Float64(FlagBenchQPS)),
										Burst:   c.Int(FlagBenchBurst),
									}); err != nil {
										return fmt.Errorf("bench clean: %w", err)
									}

									return nil
								},
							},
						},
					},
					{
						Name:  "node",
						Usage: "manage hardware node reinstall or power",
						Flags: defaultFlags,
						Subcommands: []*cli.Command{
							{
								Name:  "reinstall",
								Usage: "reinstall hardware nodes from the ISO over BMC (if no nodes specified, all hardware nodes with " + hhfab.HHFabCfgBMC + " annotation will be reinstalled)",
								Flags: flatten(bmcFlags, []cli.Flag{
									&cli.StringSliceFlag{
										Name:    "name",
										Aliases: []string{"n"},
										Usage:   "node name to reinstall",
									},
									verboseFlag,
									yesFlag,
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									if err := yesCheck(c); err != nil {
										return err
									}

									if err := hhfab.DoNodeReinstall(ctx, workDir, cacheDir, hhfab.NodeReinstallOpts{
										Nodes: c.StringSlice("name"),
										BMC: hhfab.BMCOpts{
											Username: c.String("bmc-username"),
											Password: c.String("bmc-password"),
										},
									}); err != nil {
										return fmt.Errorf("reinstall failed: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "power",
								Usage: "manage hardware node power state using the BMC (if no nodes specified, all hardware nodes with " + hhfab.HHFabCfgBMC + " annotation will be affected)",
								Flags: flatten(bmcFlags, []cli.Flag{
									&cli.StringSliceFlag{
										Name:    "name",
										Aliases: []string{"n"},
										Usage:   "node name to manage power",
									},
									&cli.StringFlag{
										Name:    "action",
										Aliases: []string{"a"},
										Usage:   "power action: one of " + strings.Join(powerActions, ", "),
										Value:   string(pdu.ActionCycle),
									},
									verboseFlag,
									yesFlag,
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									action := strings.ToLower(c.String("action"))
									if !slices.Contains(powerActions, action) {
										return fmt.Errorf("invalid action: %s", action) //nolint:err113
									}

									if err := yesCheck(c); err != nil {
										return err
									}

									if err := hhfab.DoNodePower(ctx, workDir, cacheDir, hhfab.NodePowerOpts{
										Nodes:  c.StringSlice("name"),
										Action: pdu.Action(action),
										BMC: hhfab.BMCOpts{
											Username: c.String("bmc-username"),
											Password: c.String("bmc-password"),
										},
									}); err != nil {
										return fmt.Errorf("failed to power node: %w", err)
									}

									return nil
								},
							},
						},
					},
					{
						Name:  "switch",
						Usage: "manage switch reinstall or power",
						Flags: flatten(defaultFlags, accessNameFlags),
						Subcommands: []*cli.Command{
							{
								Name:  "reinstall",
								Usage: "reboot/reset and reinstall NOS on switches (if no switches specified, all switches will be reinstalled)",
								Flags: flatten(pduFlags, []cli.Flag{
									&cli.StringSliceFlag{
										Name:    "name",
										Aliases: []string{"n"},
										Usage:   "switch name to reinstall",
									},
									&cli.BoolFlag{
										Name:    "wait-ready",
										Aliases: []string{"w"},
										Usage:   "wait until switch(es) are Fabric-ready",
									},
									&cli.StringFlag{
										Name:    "mode",
										Aliases: []string{"m"},
										Usage:   "restart mode: " + strings.Join(reinstallModes, ", "),
										Value:   string(hhfab.ReinstallModeHardReset),
									},
									&cli.StringFlag{
										Name:    "switch-username",
										Usage:   "switch username to attempt a reboot (" + string(hhfab.ReinstallModeReboot) + " mode only, prompted for if empty)",
										EnvVars: []string{"HHFAB_VLAB_REINSTALL_SWITCH_USERNAME"},
									},
									&cli.StringFlag{
										Name:    "switch-password",
										Usage:   "switch password to attempt a reboot (" + string(hhfab.ReinstallModeReboot) + " mode only, prompted for if empty)",
										EnvVars: []string{"HHFAB_VLAB_REINSTALL_SWITCH_PASSWORD"},
									},
									verboseFlag,
									yesFlag,
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									mode := c.String("mode")
									if !slices.Contains(reinstallModes, mode) {
										return fmt.Errorf("invalid mode: %s", mode) //nolint:err113
									}

									if err := yesCheck(c); err != nil {
										return err
									}

									username := c.String("switch-username")
									password := c.String("switch-password")
									if mode == string(hhfab.ReinstallModeReboot) {
										if username == "" {
											fmt.Fprint(os.Stdout, "Enter username: ")
											if _, err := fmt.Scanln(&username); err != nil {
												return fmt.Errorf("failed to read username: %w", err)
											}
										}

										if password == "" {
											fmt.Fprint(os.Stdout, "Enter password: ")
											bytePassword, err := term.ReadPassword(syscall.Stdin)
											if err != nil {
												return fmt.Errorf("failed to read password: %w", err)
											}
											password = string(bytePassword)
											fmt.Fprintln(os.Stdout)
										}

										if username == "" || password == "" {
											return fmt.Errorf("credentials required for reboot mode") //nolint:err113
										}
									}

									if mode == string(hhfab.ReinstallModeHardReset) && (c.String("pdu-username") == "" || c.String("pdu-password") == "") {
										return fmt.Errorf("PDU credentials required for hard reset mode") //nolint:err113
									}

									opts := hhfab.SwitchReinstallOpts{
										Switches:       c.StringSlice("name"),
										Mode:           hhfab.SwitchReinstallMode(mode),
										SwitchUsername: username,
										SwitchPassword: password,
										PDUUsername:    c.String("pdu-username"),
										PDUPassword:    c.String("pdu-password"),
										WaitReady:      c.Bool("wait-ready"),
									}

									if err := hhfab.DoSwitchReinstall(ctx, workDir, cacheDir, opts); err != nil {
										return fmt.Errorf("reinstall failed: %w", err)
									}

									return nil
								},
							},
							{
								Name:  "power",
								Usage: "manage switch power state using the PDU (if no switches specified, all switches will be affected)",
								Flags: flatten(pduFlags, []cli.Flag{
									&cli.StringSliceFlag{
										Name:    "name",
										Aliases: []string{"n"},
										Usage:   "switch name to manage power",
									},
									&cli.StringFlag{
										Name:    "action",
										Aliases: []string{"a"},
										Usage:   "power action: one of " + strings.Join(powerActions, ", "),
										Value:   string(pdu.ActionCycle),
									},
									verboseFlag,
									yesFlag,
								}),
								Before: before(false),
								Action: func(c *cli.Context) error {
									action := strings.ToLower(c.String("action"))
									if !slices.Contains(powerActions, action) {
										return fmt.Errorf("invalid action: %s", action) //nolint:err113
									}

									if err := yesCheck(c); err != nil {
										return err
									}

									opts := hhfab.SwitchPowerOpts{
										Switches:    c.StringSlice("name"),
										Action:      pdu.Action(action),
										PDUUsername: c.String("pdu-username"),
										PDUPassword: c.String("pdu-password"),
									}

									if err := hhfab.DoSwitchPower(ctx, workDir, cacheDir, opts); err != nil {
										return fmt.Errorf("failed to power switch: %w", err)
									}

									return nil
								},
							},
						},
					},
				},
			},
			{
				Name:   "_helpers",
				Usage:  "shouldn't be used directly, will be called by hhfab automatically",
				Hidden: true,
				Subcommands: []*cli.Command{
					{
						Name:      "setup-vlab-net",
						Usage:     "set up the VLAB host networks given and clean up all the others (none given removes all)",
						ArgsUsage: "name=kind[,key=value]... (e.g. hhmgmt=mgmt,taps=12,iface=enp2s1 or hhlink0=link,p1.queues=8)",
						Flags:     defaultFlags,
						Before:    before(true),
						Action: func(c *cli.Context) error {
							nets := []hhfab.VLABNet{}
							for _, spec := range c.Args().Slice() {
								n, err := hhfab.ParseVLABNet(spec)
								if err != nil {
									return fmt.Errorf("parsing net: %w", err)
								}
								nets = append(nets, n)
							}

							if err := hhfab.SetupVLABNet(ctx, nets); err != nil {
								return fmt.Errorf("setting up vlab net: %w", err)
							}

							return nil
						},
					},
					{
						Name:   "vfio-pci-bind",
						Usage:  "bind all device used in VLAB to vfio-pci driver for PCI passthrough",
						Flags:  defaultFlags,
						Before: before(true),
						Action: func(c *cli.Context) error {
							if err := hhfab.PreparePassthrough(ctx, c.Args().Slice()); err != nil {
								return fmt.Errorf("preparing passthrough: %w", err)
							}

							return nil
						},
					},
					{
						Name:   "kill-stale-vms",
						Usage:  "kill stale VLAB VMs",
						Flags:  defaultFlags,
						Before: before(true),
						Action: func(_ *cli.Context) error {
							if _, err := hhfab.CheckStaleVMs(ctx, true); err != nil {
								return fmt.Errorf("killing stale vms: %w", err)
							}

							return nil
						},
					},
					{
						Name:      "serve-media",
						Usage:     "serve installer ISOs to BMCs on port 80 until stopped",
						ArgsUsage: "<url path>=<local path>...",
						Flags: flatten(defaultFlags, []cli.Flag{
							&cli.StringFlag{
								Name:     "id",
								Usage:    "ID to answer the health check with, tells this server apart from anything else on the port",
								Required: true,
							},
						}),
						Before: before(true),
						Action: func(c *cli.Context) error {
							if err := hhfab.ServeMedia(ctx, c.String("id"), c.Args().Slice()); err != nil {
								return fmt.Errorf("serving media: %w", err)
							}

							return nil
						},
					},
				},
			},
		},
	}

	err = app.Run(os.Args)

	if logFile != nil {
		logFile.Close()
	}

	return err //nolint:wrapcheck
}

func flatten[T any, Slice ~[]T](collection ...Slice) Slice {
	return lo.Flatten(collection)
}

func parseInterfaceMTU(c *cli.Context) (uint16, error) {
	const minMTU = 96   // matches the DHCP API lower bound
	const maxMTU = 9036 // matches the DHCP API upper bound
	mtu := c.Uint("interface-mtu")
	if mtu != 0 && mtu < minMTU {
		return 0, fmt.Errorf("interface-mtu %d is below minimum allowed value of %d", mtu, minMTU) //nolint:err113
	}
	if mtu > maxMTU {
		return 0, fmt.Errorf("interface-mtu %d exceeds maximum allowed value of %d", mtu, maxMTU) //nolint:err113
	}

	return uint16(mtu), nil
}

func handleL2VNI(in string) string {
	if in == "l2vni" {
		return ""
	}

	return in
}
