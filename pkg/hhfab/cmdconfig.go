// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/fab"
	"go.githedgehog.com/fabricator/pkg/fab/recipe"
	"go.githedgehog.com/fabricator/pkg/util/apiutil"
	"go.githedgehog.com/fabricator/pkg/util/tmplutil"
	"go.githedgehog.com/fabricator/pkg/version"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"oras.land/oras-go/v2/registry/remote/credentials"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
	kyaml "sigs.k8s.io/yaml"
)

const (
	RegistryConfigFile = ".registry.yaml"
	FabConfigFile      = "fab.yaml"
	IncludeDir         = "include"
	ResultDir          = "result"
	DefaultRepo        = "ghcr.io"
	DefaultPrefix      = "githedgehog"
	YAMLExt            = ".yaml"
	TmplExt            = ".tmpl"
	TmplYAMLExt        = TmplExt + YAMLExt
	YAMLTmplExt        = YAMLExt + TmplExt
	JoinTokenEnv       = "HHFAB_JOIN_TOKEN" //nolint:gosec
)

func isWiringSource(path string) bool {
	return strings.HasSuffix(path, YAMLExt) || strings.HasSuffix(path, YAMLTmplExt)
}

func wiringImportName(name string) string {
	if base, ok := strings.CutSuffix(name, YAMLTmplExt); ok {
		return base + YAMLExt
	}

	if base, ok := strings.CutSuffix(name, TmplYAMLExt); ok {
		return base + YAMLExt
	}

	return name
}

var (
	ErrExist    = fmt.Errorf("already exists")
	ErrNotExist = fmt.Errorf("does not exist")
	ErrNotDir   = fmt.Errorf("not a directory")
)

type Config struct {
	WorkDir        string
	CacheDir       string
	ExtraCacheDirs []string
	RegistryConfig
	Fab      fabapi.Fabricator
	Controls []fabapi.ControlNode
	Nodes    []fabapi.FabNode
	Client   kclient.Client // all resources (fab, fabric and gateway)
	UnusedHW UnusedHW       // removed from the above
	Shutdown atomic.Int32
}

type RegistryConfig struct {
	Repo   string `json:"repo,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

type ShutdownType int32

const (
	ShutdownTypeError ShutdownType = iota
	ShutdownTypeGraceful
)

func checkWorkCacheDir(workDir, cacheDir string) error {
	stat, err := os.Stat(workDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("work dir %q: %w", workDir, ErrNotExist)
		}

		return fmt.Errorf("checking work dir: %w", err)
	}
	if !stat.IsDir() {
		return fmt.Errorf("work dir %q: %w", workDir, ErrNotDir)
	}

	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fmt.Errorf("creating cache dir %q: %w", cacheDir, err)
	}

	return nil
}

type InitConfig struct {
	WorkDir            string
	CacheDir           string
	Repo               string
	Prefix             string
	ImportConfig       string
	Force              bool
	Wiring             []string
	Values             []string
	Set                []string
	Overrides          recipe.OverridesMode
	ImportHostUpstream bool
	fab.InitConfigInput
}

func Init(ctx context.Context, c InitConfig) error {
	if err := checkWorkCacheDir(c.WorkDir, c.CacheDir); err != nil {
		return err
	}

	// do it before anything is written so a bad values file fails early
	values, err := LoadTemplateValues(c.Values, c.Set)
	if err != nil {
		return err
	}

	if (len(c.Values) > 0 || len(c.Set) > 0) && c.ImportConfig == "" && len(c.Wiring) == 0 {
		return fmt.Errorf("--values and --set only render the config (-c) and wiring (-w) being imported, but none is passed") //nolint:err113
	}

	if c.Overrides == "" {
		c.Overrides = recipe.OverridesReject
	}
	if !slices.Contains(InitOverridesModes, c.Overrides) {
		return fmt.Errorf("invalid overrides mode %q, expected one of %v", c.Overrides, InitOverridesModes) //nolint:err113
	}

	_, err = os.Stat(filepath.Join(c.WorkDir, FabConfigFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking config %q: %w", FabConfigFile, err)
	}
	if err == nil {
		if c.Force {
			slog.Debug("Overwriting existing config", "config", FabConfigFile)
		} else {
			slog.Warn("Delete manually or re-run with -f/--force to overwrite", "config", FabConfigFile)

			return fmt.Errorf("config %q: %w", FabConfigFile, ErrExist)
		}
	}

	regConf := RegistryConfig{
		Repo:   c.Repo,
		Prefix: c.Prefix,
	}

	if c.Repo != DefaultRepo || c.Prefix != DefaultPrefix {
		slog.Info("Using custom registry config", "repo", c.Repo, "prefix", c.Prefix)
	}

	regConfData, err := kyaml.Marshal(regConf)
	if err != nil {
		return fmt.Errorf("marshalling registry config: %w", err)
	}

	if err := os.WriteFile(filepath.Join(c.WorkDir, RegistryConfigFile), regConfData, 0o600); err != nil {
		return fmt.Errorf("writing registry config: %w", err)
	}

	var fabCfgData []byte
	tmplData := TemplateData{Values: values, Version: version.Version, Release: fab.Release}
	if c.ImportConfig != "" {
		fabCfgData, tmplData, err = importConfig(ctx, c.ImportConfig, values)
		if err != nil {
			return err
		}

		if err := checkImportOverrides(c.Overrides, tmplData.Fab); err != nil {
			return fmt.Errorf("importing config %q: %w", c.ImportConfig, err)
		}

		slog.Info("Imported config", "source", c.ImportConfig)
	} else {
		if c.ImportHostUpstream {
			username, password, err := getLocalDockerCredsFor(ctx, c.Repo)
			if err != nil {
				return fmt.Errorf("getting creds from docker config: %w", err)
			}

			c.InitConfigInput.RegUpstream = &fabapi.ControlConfigRegistryUpstream{
				Repo:     c.Repo,
				Prefix:   c.Prefix,
				Username: username,
				Password: password,
			}
		}

		fabCfgData, err = fab.InitConfig(ctx, c.InitConfigInput)
		if err != nil {
			return fmt.Errorf("generating fab config: %w", err)
		}

		l := apiutil.NewLoader()
		if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, fabCfgData); err != nil {
			return fmt.Errorf("loading generated config: %w", err)
		}

		f, controls, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient(), fab.GetFabAndNodesOpts{AllowNotHydrated: true})
		if err != nil {
			return fmt.Errorf("loading generated config: getting fabricator and control nodes: %w", err)
		}
		tmplData.Fab = f
		tmplData.setNodes(controls, nodes)

		slog.Info("Generated initial config")
	}

	if err := os.WriteFile(filepath.Join(c.WorkDir, FabConfigFile), fabCfgData, 0o600); err != nil { // the user picks the workdir
		return fmt.Errorf("writing fab config: %w", err)
	}

	if err := os.RemoveAll(filepath.Join(c.WorkDir, IncludeDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing include dir: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(c.WorkDir, IncludeDir), 0o700); err != nil {
		return fmt.Errorf("creating include dir: %w", err)
	}

	if err := os.RemoveAll(filepath.Join(c.WorkDir, ResultDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing result dir: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(c.WorkDir, ResultDir), 0o700); err != nil {
		return fmt.Errorf("creating result dir: %w", err)
	}

	if err := os.RemoveAll(filepath.Join(c.WorkDir, VLABDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing VLAB dir: %w", err)
	}

	if err := importFabricGateway(c, tmplData); err != nil {
		return err
	}

	slog.Info("Adjust configs (incl. credentials, modes, subnets, etc.)", "file", FabConfigFile)
	slog.Info("Include wiring (fabric/gateway) files (.yaml) or adjust imported ones", "dir", IncludeDir)

	return nil
}

// importConfig reads and renders the config to import with the default template data, and
// returns the rendered config with the template data for the wiring, built from it.
func importConfig(ctx context.Context, source string, values map[string]any) ([]byte, TemplateData, error) {
	data, err := os.ReadFile(source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, TemplateData{}, fmt.Errorf("import config %q: %w", source, ErrNotExist)
		}

		return nil, TemplateData{}, fmt.Errorf("reading config %q to import: %w", source, err)
	}

	tmplData, err := defaultsTemplateData(values)
	if err != nil {
		return nil, TemplateData{}, err
	}

	data, err = renderTemplate(source, data, tmplData)
	if err != nil {
		return nil, TemplateData{}, fmt.Errorf("importing config %q: %w", source, err)
	}

	l := apiutil.NewLoader()
	if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, data); err != nil {
		return nil, TemplateData{}, fmt.Errorf("loading config to import %q: loading: %w", source, err)
	}

	f, controls, nodes, err := fab.GetFabAndNodes(ctx, l.GetClient(), fab.GetFabAndNodesOpts{AllowNotHydrated: true})
	if err != nil {
		return nil, TemplateData{}, fmt.Errorf("loading config to import %q: getting fabricator and controls nodes: %w", source, err)
	}
	tmplData.Fab = f
	tmplData.setNodes(controls, nodes)

	return data, tmplData, nil
}

// InitOverridesModes are the overrides modes init supports, the overrides are removed from the config by hand
var InitOverridesModes = []recipe.OverridesMode{recipe.OverridesReject, recipe.OverridesAccept}

// checkImportOverrides applies the overrides mode to the imported config, as its spec.overrides would pin versions
// instead of using the ones of this hhfab
func checkImportOverrides(mode recipe.OverridesMode, f fabapi.Fabricator) error {
	// Semantic treats nil and empty maps as equal
	if apiequality.Semantic.DeepEqual(f.Spec.Overrides, fabapi.FabOverrides{}) {
		return nil
	}

	overrides, err := json.Marshal(f.Spec.Overrides)
	if err != nil {
		return fmt.Errorf("marshaling overrides: %w", err)
	}

	switch mode { //nolint:exhaustive
	case recipe.OverridesAccept:
		slog.Warn("Importing config with version overrides, they're kept", "overrides", string(overrides))
	case recipe.OverridesReject:
		return fmt.Errorf("config has version overrides %s, remove spec.overrides from it to use the versions of this hhfab "+ //nolint:err113
			"or use --overrides=%s to keep them", overrides, recipe.OverridesAccept)
	default:
		return fmt.Errorf("unsupported overrides mode %q", mode) //nolint:err113
	}

	return nil
}

// renderTemplate renders the imported config or wiring file, plain YAML without any actions
// is an identity transform through text/template.
func renderTemplate(source string, data []byte, tmplData TemplateData) ([]byte, error) {
	rendered, err := tmplutil.FromTemplateLenient(source, string(data), tmplData)
	if err != nil {
		return nil, fmt.Errorf("rendering template: %w", err)
	}

	return []byte(rendered), nil
}

func importFabricGateway(c InitConfig, tmplData TemplateData) error {
	for _, wiringFile := range c.Wiring {
		name := ""
		source := ""
		if strings.Contains(wiringFile, ":") {
			parts := strings.Split(wiringFile, ":")
			if len(parts) != 2 {
				return fmt.Errorf("importing %q: should be '<path>' or '<path>:<import-name>'", wiringFile) //nolint:err113
			}

			source = parts[0]
			if parts[1] != filepath.Base(parts[1]) {
				return fmt.Errorf("importing %q: import name %q should be a file name", wiringFile, parts[1]) //nolint:err113
			}
			name = wiringImportName(parts[1])
			if !strings.HasSuffix(name, YAMLExt) {
				name += YAMLExt
			}
		} else {
			source = wiringFile
			name = wiringImportName(filepath.Base(wiringFile))
		}

		if !isWiringSource(source) {
			return fmt.Errorf("importing %q: should have %s, %s or %s extension", source, YAMLExt, TmplYAMLExt, YAMLTmplExt) //nolint:err113
		}

		data, err := os.ReadFile(source)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("importing %q: %w", source, ErrNotExist)
			}

			return fmt.Errorf("importing %q: reading: %w", source, err)
		}

		data, err = renderTemplate(source, data, tmplData)
		if err != nil {
			return fmt.Errorf("importing %q: %w", source, err)
		}

		target := filepath.Join(c.WorkDir, IncludeDir, name)
		relName := filepath.Join(IncludeDir, name)
		_, err = os.Stat(target)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("importing %q: checking target %q: %w", source, relName, err)
		}
		if err == nil {
			return fmt.Errorf("importing %q: target %q: %w", source, relName, ErrExist)
		}

		objs, err := apiutil.NewLoader().Load(apiutil.FabricGatewayGVKs, data)
		if err != nil {
			return fmt.Errorf("importing %q: loading: %w", source, err)
		}
		// most likely a template that rendered nothing, e.g. a loop over a value that isn't set
		if len(objs) == 0 {
			return fmt.Errorf("importing %q: no objects", source) //nolint:err113
		}

		if err := os.WriteFile(target, data, 0o600); err != nil { //nolint:gosec // the user picks the workdir, the import name is checked to be a file name
			return fmt.Errorf("importing %q: target %q: writing: %w", source, relName, err)
		}

		slog.Info("Imported wiring file", "name", relName, "source", source)
	}

	return nil
}

func Validate(ctx context.Context, workDir, cacheDir string, hMode HydrateMode) error {
	_, err := load(ctx, workDir, cacheDir, nil, true, hMode, "")
	if err != nil {
		return err
	}

	slog.Info("Fabricator config and wiring are valid")

	return nil
}

func Versions(ctx context.Context, workDir, cacheDir string, hMode HydrateMode) error {
	configPath := filepath.Join(workDir, FabConfigFile)
	if _, err := os.Stat(configPath); err != nil && errors.Is(err, os.ErrNotExist) {
		slog.Info("No configuration found", "file", FabConfigFile, "action", "Showing release versions")
		freshFab := fabapi.Fabricator{}
		if err := freshFab.CalculateVersions(fab.Versions); err != nil {
			return fmt.Errorf("calculating default versions: %w", err)
		}
		data, err := kyaml.Marshal(freshFab.Status.Versions)
		if err != nil {
			return fmt.Errorf("marshalling versions: %w", err)
		}
		fmt.Fprintln(os.Stdout, string(data))

		return nil
	}

	cfg, err := load(ctx, workDir, cacheDir, nil, true, hMode, "")
	if err != nil {
		return err
	}

	slog.Info("Printing versions of all components")

	data, err := kyaml.Marshal(cfg.Fab.Status.Versions)
	if err != nil {
		return fmt.Errorf("marshalling versions: %w", err)
	}

	fmt.Fprintln(os.Stdout, string(data))

	return nil
}

func load(ctx context.Context, workDir, cacheDir string, extraCacheDirs []string, wiringAndHydration bool, mode HydrateMode, setJoinToken string) (*Config, error) {
	if err := checkWorkCacheDir(workDir, cacheDir); err != nil {
		return nil, err
	}

	_, err := os.Stat(filepath.Join(workDir, FabConfigFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config %q: %w", FabConfigFile, ErrNotExist)
		}

		return nil, fmt.Errorf("checking config %q: %w", FabConfigFile, err)
	}

	regConf, err := loadRegConf(workDir)
	if err != nil {
		return nil, err
	}

	fabCfg, err := os.ReadFile(filepath.Join(workDir, FabConfigFile))
	if err != nil {
		return nil, fmt.Errorf("reading fab config: %w", err)
	}

	l := apiutil.NewLoader()
	if err := l.LoadAdd(ctx, apiutil.FabricatorGVKs, fabCfg); err != nil {
		return nil, fmt.Errorf("loading fab config: %w", err)
	}

	kube := l.GetClient()
	f, controls, nodes, err := fab.GetFabAndNodes(ctx, kube, fab.GetFabAndNodesOpts{AllowNotHydrated: true})
	if err != nil {
		return nil, fmt.Errorf("getting fabricator and controls nodes: %w", err)
	}

	if setJoinToken != "" {
		if f.Spec.Config.Control.JoinToken != "" {
			slog.Warn("Overriding join token as requested (from flag or env variable)")
		}

		f.Spec.Config.Control.JoinToken = setJoinToken
	}

	cfg := &Config{
		WorkDir:        workDir,
		CacheDir:       cacheDir,
		ExtraCacheDirs: extraCacheDirs,
		RegistryConfig: *regConf,
		Fab:            f,
		Controls:       controls,
		Nodes:          nodes,
		Client:         l.GetClient(),
	}

	if wiringAndHydration {
		if err := cfg.loadHydrateValidate(ctx, mode); err != nil {
			return nil, fmt.Errorf("loading wiring and hydrating: %w", err)
		}

		for _, control := range cfg.Controls {
			if err := control.Validate(ctx, &f.Spec.Config, false); err != nil {
				return nil, fmt.Errorf("validating control node %q: %w", control.Name, err)
			}
		}

		for _, node := range cfg.Nodes {
			if err := node.Validate(ctx, &f.Spec.Config, false, kube); err != nil {
				return nil, fmt.Errorf("validating node %q: %w", node.Name, err)
			}
		}
	}

	return cfg, nil
}

func loadRegConf(workDir string) (*RegistryConfig, error) {
	regConf := &RegistryConfig{
		Repo:   DefaultRepo,
		Prefix: DefaultPrefix,
	}

	regConfData, err := os.ReadFile(filepath.Join(workDir, RegistryConfigFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading registry config: %w", err)
	}

	if err == nil {
		if err := kyaml.UnmarshalStrict(regConfData, regConf); err != nil {
			return nil, fmt.Errorf("unmarshalling registry config: %w", err)
		}
	}

	return regConf, nil
}

func getLocalDockerCredsFor(ctx context.Context, repo string) (string, string, error) {
	storeOpts := credentials.StoreOptions{}
	credStore, err := credentials.NewStoreFromDocker(storeOpts)
	if err != nil {
		return "", "", fmt.Errorf("loading docker config: %w", err)
	}

	creds, err := credStore.Get(ctx, repo)
	if err != nil {
		return "", "", fmt.Errorf("getting creds for %q: %w", repo, err)
	}

	return creds.Username, creds.Password, nil
}
