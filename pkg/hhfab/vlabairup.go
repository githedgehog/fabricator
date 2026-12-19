// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.githedgehog.com/fabricator/pkg/fab/recipe"
	"go.githedgehog.com/fabricator/pkg/util/sshutil"
)

const (
	AirDefaultAPI = "https://api.dsx-air.nvidia.com/api/v3"
	// AirTokenEnv holds the Air API key, sent as a bearer token; it's never written to the work dir
	AirTokenEnv = "HHFAB_AIR_TOKEN" //nolint:gosec

	// where the control node install runs on the control node
	AirInstallDir  = "/home/" + AirOOBServerUser + "/hhfab-air"
	AirInstallUnit = "hh-install"

	airPollInterval   = 15 * time.Second
	airImportTimeout  = 10 * time.Minute
	airStartTimeout   = 20 * time.Minute
	airInstallTimeout = 90 * time.Minute
)

var ErrAir = errors.New("air")

// airAPI is the small part of the DSX Air API v3 the simulation needs
type airAPI struct {
	base  string
	token string
	http  *http.Client
}

func newAirAPI(base, token string) (*airAPI, error) {
	if token == "" {
		return nil, fmt.Errorf("%w: set %s to an Air API key", ErrAir, AirTokenEnv)
	}
	if base == "" {
		base = AirDefaultAPI
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("parsing Air API URL: %w", err)
	}

	return &airAPI{
		base:  strings.TrimSuffix(base, "/"),
		token: token,
		http:  &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

func (a *airAPI) do(ctx context.Context, method, p string, query url.Values, body []byte, out any) error {
	u := a.base + p
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, p, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("%s %s: reading response: %w", method, p, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: %s %s: %s: %s", ErrAir, method, p, resp.Status, strings.TrimSpace(string(respBody)))
	}
	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("%s %s: parsing response: %w", method, p, err)
		}
	}

	return nil
}

type airSimulation struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type airNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type airInstruction struct {
	Node            string `json:"node"`
	Name            string `json:"name"`
	State           string `json:"state"`
	CreatedByClient bool   `json:"created_by_client"`
}

type airService struct {
	Name       string `json:"name"`
	NodePort   int    `json:"node_port"`
	WorkerFQDN string `json:"worker_fqdn"`
	WorkerPort int    `json:"worker_port"`
}

type airPage[T any] struct {
	Results []T `json:"results"`
}

func (a *airAPI) importSimulation(ctx context.Context, topology []byte) (*airSimulation, error) {
	sim := &airSimulation{}
	if err := a.do(ctx, http.MethodPost, "/simulations/import/", nil, topology, sim); err != nil {
		return nil, fmt.Errorf("importing simulation: %w", err)
	}
	if sim.ID == "" {
		return nil, fmt.Errorf("%w: import returned no simulation ID", ErrAir)
	}

	return sim, nil
}

func (a *airAPI) simulation(ctx context.Context, id string) (*airSimulation, error) {
	sim := &airSimulation{}
	if err := a.do(ctx, http.MethodGet, "/simulations/"+id+"/", nil, nil, sim); err != nil {
		return nil, fmt.Errorf("getting simulation: %w", err)
	}

	return sim, nil
}

func (a *airAPI) start(ctx context.Context, id string) error {
	// no checkpoint boots every node fresh
	if err := a.do(ctx, http.MethodPatch, "/simulations/"+id+"/start/", nil, []byte(`{"checkpoint":null}`), nil); err != nil {
		return fmt.Errorf("starting simulation: %w", err)
	}

	return nil
}

func (a *airAPI) nodes(ctx context.Context, id string) ([]airNode, error) {
	page := airPage[airNode]{}
	if err := a.do(ctx, http.MethodGet, "/simulations/nodes/", url.Values{"simulation": {id}, "limit": {"500"}}, nil, &page); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}

	return page.Results, nil
}

func (a *airAPI) instructions(ctx context.Context, id string) ([]airInstruction, error) {
	page := airPage[airInstruction]{}
	if err := a.do(ctx, http.MethodGet, "/simulations/nodes/instructions/", url.Values{"simulation": {id}, "limit": {"500"}}, nil, &page); err != nil {
		return nil, fmt.Errorf("listing instructions: %w", err)
	}

	return page.Results, nil
}

func (a *airAPI) services(ctx context.Context, id string) ([]airService, error) {
	page := airPage[airService]{}
	if err := a.do(ctx, http.MethodGet, "/simulations/nodes/interfaces/services/", url.Values{"simulation": {id}}, nil, &page); err != nil {
		return nil, fmt.Errorf("listing services: %w", err)
	}

	return page.Results, nil
}

// airWait calls check every airPollInterval until it reports done, fails or the timeout passes
func airWait(ctx context.Context, timeout time.Duration, what string, check func(ctx context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		done, err := check(ctx)
		if err != nil {
			return err
		}
		if done {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-time.After(airPollInterval):
		}
	}
}

// airInstructionsDone reports whether every instruction we created for the node completed, and fails on any that
// failed or was cancelled
func airInstructionsDone(instrs []airInstruction, nodeID string) (bool, error) {
	found := false
	for _, instr := range instrs {
		if instr.Node != nodeID || !instr.CreatedByClient {
			continue
		}
		found = true
		switch instr.State {
		case "COMPLETE":
		case "FAILED", "CANCELLED":
			return false, fmt.Errorf("%w: instruction %q is %s", ErrAir, instr.Name, instr.State)
		default:
			return false, nil
		}
	}

	return found, nil
}

// airInstallScript returns the script that installs the control node from the uploaded hhfab, config and wiring, the
// same steps as a manual install: init with the Air config, build the manual installer and run it
func airInstallScript(controlName string, reg RegistryConfig) string {
	installDir := path.Join("result", string(recipe.TypeControl)+recipe.Separator+controlName+recipe.Separator+recipe.InstallSuffix)

	return strings.Join([]string{
		"set -euo pipefail",
		"cd " + AirInstallDir,
		fmt.Sprintf("./hhfab init -f -c fab.yaml -w include.yaml --registry-repo %s --registry-prefix %s", shellQuote(reg.Repo), shellQuote(reg.Prefix)),
		"./hhfab build --mode " + string(recipe.BuildModeManual),
		"cd " + installDir,
		"./hhfab-recipe install -v",
	}, "\n") + "\n"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// AirUp imports the generated topology into Air, starts it, waits for the control node host to be prepared, then
// uploads this hhfab with the Air config and wiring to it and installs the control node there over SSH through the
// oob-mgmt-server
func (c *Config) AirUp(ctx context.Context, opts AirOpts) error {
	api, err := newAirAPI(opts.API, opts.Token)
	if err != nil {
		return err
	}

	resultDir := filepath.Join(c.WorkDir, ResultDir, "air")
	topology, err := os.ReadFile(filepath.Join(resultDir, "topology.json"))
	if err != nil {
		return fmt.Errorf("reading topology: %w", err)
	}

	if host := c.Repo; host == "" || isLocalRegistry(host) {
		return fmt.Errorf("%w: registry %q isn't reachable from Air, init the work dir with --registry-repo set to one that is", ErrAir, host)
	}

	// this hhfab is uploaded to and runs on the control node
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return fmt.Errorf("%w: this hhfab is %s/%s, the control node needs a linux/amd64 one", ErrAir, runtime.GOOS, runtime.GOARCH)
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding hhfab binary: %w", err)
	}

	keyPath := filepath.Join(c.WorkDir, VLABDir, VLABSSHKeyFile)
	if _, err := os.Stat(keyPath); err != nil {
		return fmt.Errorf("VLAB SSH key: %w", err)
	}

	sim, err := api.importSimulation(ctx, topology)
	if err != nil {
		return err
	}
	slog.Info("Imported Air simulation", "name", sim.Name, "id", sim.ID)

	if err := airWait(ctx, airImportTimeout, "import", func(ctx context.Context) (bool, error) {
		sim, err := api.simulation(ctx, sim.ID)
		if err != nil {
			return false, err
		}
		switch sim.State {
		case "IMPORTING", "CREATING":
			return false, nil
		case "INACTIVE":
			return true, nil
		default:
			return false, fmt.Errorf("%w: simulation is %s after import", ErrAir, sim.State)
		}
	}); err != nil {
		return err
	}

	if err := api.start(ctx, sim.ID); err != nil {
		return err
	}
	slog.Info("Starting Air simulation", "id", sim.ID)

	controlName := c.Controls[0].Name
	nodes, err := api.nodes(ctx, sim.ID)
	if err != nil {
		return err
	}
	nodeIDs := map[string]string{}
	for _, node := range nodes {
		nodeIDs[node.Name] = node.ID
	}
	for _, name := range []string{controlName, AirOOBServerName} {
		if nodeIDs[name] == "" {
			return fmt.Errorf("%w: no node %s in the simulation", ErrAir, name)
		}
	}

	// their instructions install the VLAB SSH key, set up the control node host and the server VLAN it's reached on
	if err := airWait(ctx, airStartTimeout, "the control node host and the oob-mgmt-server", func(ctx context.Context) (bool, error) {
		instrs, err := api.instructions(ctx, sim.ID)
		if err != nil {
			return false, err
		}
		for _, name := range []string{AirOOBServerName, controlName} {
			done, err := airInstructionsDone(instrs, nodeIDs[name])
			if err != nil || !done {
				return false, err
			}
		}

		return true, nil
	}); err != nil {
		return err
	}
	slog.Info("Control node host prepared", "node", controlName)

	services, err := api.services(ctx, sim.ID)
	if err != nil {
		return err
	}
	var sshSvc *airService
	for idx := range services {
		if services[idx].NodePort == 22 && services[idx].WorkerFQDN != "" && services[idx].WorkerPort > 0 {
			sshSvc = &services[idx]
		}
	}
	if sshSvc == nil {
		return fmt.Errorf("%w: no SSH service address in the simulation", ErrAir)
	}
	// the control node is reached through the oob-mgmt-server, on the server VLAN
	controlIP := airServerVLANAddr(AirControlLease).String()
	slog.Info("oob-mgmt-server SSH", "command", fmt.Sprintf("ssh -i %s -p %d %s@%s", keyPath, sshSvc.WorkerPort, AirOOBServerUser, sshSvc.WorkerFQDN))
	slog.Info("Control node SSH", "command", fmt.Sprintf("ssh -i %s -J %s@%s:%d %s@%s", keyPath,
		AirOOBServerUser, sshSvc.WorkerFQDN, sshSvc.WorkerPort, AirOOBServerUser, controlIP))

	ssh := &sshutil.Config{
		Remote: sshutil.Remote{
			User: AirOOBServerUser,
			Host: controlIP,
			Port: 22,
		},
		Proxy: &sshutil.Remote{
			User: AirOOBServerUser,
			Host: sshSvc.WorkerFQDN,
			Port: uint(sshSvc.WorkerPort),
		},
		SSHKeyPath: keyPath,
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := ssh.Wait(waitCtx); err != nil {
		return fmt.Errorf("waiting for SSH to the control node: %w", err)
	}

	if out, stderr, err := ssh.Run(ctx, "mkdir -p "+AirInstallDir); err != nil {
		return fmt.Errorf("creating install dir: %w: %s%s", err, out, stderr)
	}
	installScript := filepath.Join(resultDir, "install.sh")
	if err := os.WriteFile(installScript, []byte(airInstallScript(controlName, c.RegistryConfig)), 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing install script: %w", err)
	}

	ftp, closeFtp, err := ssh.NewSftp()
	if err != nil {
		return fmt.Errorf("connecting sftp: %w", err)
	}
	for local, remote := range map[string]string{
		self:                                     "hhfab",
		filepath.Join(resultDir, "config.yaml"):  "fab.yaml",
		filepath.Join(resultDir, "include.yaml"): "include.yaml",
		installScript:                            "install.sh",
	} {
		slog.Info("Uploading", "file", remote)
		if err := sshutil.UploadPathWith(ftp, local, path.Join(AirInstallDir, remote)); err != nil {
			_ = closeFtp()

			return fmt.Errorf("uploading %s: %w", remote, err)
		}
	}
	if err := closeFtp(); err != nil {
		return fmt.Errorf("closing sftp: %w", err)
	}

	// a transient unit so the install survives the SSH session, which only follows its log
	start := strings.Join([]string{
		"chmod +x " + path.Join(AirInstallDir, "hhfab"),
		"sudo systemctl reset-failed " + AirInstallUnit + " 2>/dev/null || true",
		// system units have no HOME, which hhfab needs for its cache dir
		"sudo systemd-run --unit=" + AirInstallUnit + " --property=Type=exec --setenv=HOME=/root /bin/bash " + path.Join(AirInstallDir, "install.sh"),
	}, " && ")
	if out, stderr, err := ssh.Run(ctx, start); err != nil {
		return fmt.Errorf("starting install: %w: %s%s", err, out, stderr)
	}
	slog.Info("Installing control node", "unit", AirInstallUnit, "follow", "journalctl -fu "+AirInstallUnit)

	installCtx, cancelInstall := context.WithTimeout(ctx, airInstallTimeout)
	defer cancelInstall()
	// a finished transient unit is garbage collected unless it failed, so its Result reads success then
	follow := fmt.Sprintf("sudo bash -c 'journalctl -fu %[1]s -o cat -n all & J=$!; "+
		"while systemctl is-active -q %[1]s; do sleep 5; done; sleep 2; kill $J'", AirInstallUnit)
	if err := ssh.StreamLog(installCtx, follow, controlName, slog.Info); err != nil {
		return fmt.Errorf("following install: %w", err)
	}

	result, stderr, err := ssh.Run(ctx, "systemctl show -p Result --value "+AirInstallUnit)
	if err != nil {
		return fmt.Errorf("checking install: %w: %s", err, stderr)
	}
	if strings.TrimSpace(result) != "success" {
		return fmt.Errorf("%w: control node install %s, see journalctl -u %s", ErrAir, strings.TrimSpace(result), AirInstallUnit)
	}

	slog.Info("Control node installed", "simulation", sim.ID)

	return nil
}

// isLocalRegistry reports whether the registry host is only reachable from this machine, like the local zot
func isLocalRegistry(repo string) bool {
	host := repo
	if h, _, err := net.SplitHostPort(repo); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)

	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}
