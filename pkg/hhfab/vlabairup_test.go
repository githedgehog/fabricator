// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfab

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAirAPI(t *testing.T) {
	_, err := newAirAPI("", "")
	require.ErrorIs(t, err, ErrAir, "no token")

	var imported []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)

			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v3/simulations/import/":
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			imported, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"id":"sim-1","name":"hedgehog-vlab","state":"IMPORTING"}`))
		case "GET /api/v3/simulations/sim-1/":
			_, _ = w.Write([]byte(`{"id":"sim-1","name":"hedgehog-vlab","state":"INACTIVE"}`))
		case "PATCH /api/v3/simulations/sim-1/start/":
			body, _ := io.ReadAll(r.Body)
			require.JSONEq(t, `{"checkpoint":null}`, string(body), "boots fresh")
			_, _ = w.Write([]byte(`{"state":"REQUESTING"}`))
		case "GET /api/v3/simulations/nodes/":
			require.Equal(t, "sim-1", r.URL.Query().Get("simulation"))
			_, _ = w.Write([]byte(`{"results":[{"id":"n-1","name":"control-1"},{"id":"n-2","name":"mgmt-switch"}]}`))
		case "GET /api/v3/simulations/nodes/instructions/":
			_, _ = w.Write([]byte(`{"results":[{"node":"n-1","name":"prepare","state":"COMPLETE","created_by_client":true}]}`))
		case "GET /api/v3/simulations/nodes/interfaces/services/":
			_, _ = w.Write([]byte(`{"results":[{"name":"ssh","node_port":22,"worker_fqdn":"worker.example","worker_port":2222}]}`))
		default:
			http.Error(w, `{"detail":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := t.Context()
	api, err := newAirAPI(srv.URL+"/api/v3/", "secret")
	require.NoError(t, err)

	sim, err := api.importSimulation(ctx, []byte(`{"format":"JSON"}`))
	require.NoError(t, err)
	require.Equal(t, "sim-1", sim.ID)
	require.JSONEq(t, `{"format":"JSON"}`, string(imported))

	sim, err = api.simulation(ctx, "sim-1")
	require.NoError(t, err)
	require.Equal(t, "INACTIVE", sim.State)

	require.NoError(t, api.start(ctx, "sim-1"))

	nodes, err := api.nodes(ctx, "sim-1")
	require.NoError(t, err)
	require.Equal(t, []airNode{{ID: "n-1", Name: "control-1"}, {ID: "n-2", Name: "mgmt-switch"}}, nodes)

	instrs, err := api.instructions(ctx, "sim-1")
	require.NoError(t, err)
	done, err := airInstructionsDone(instrs, "n-1")
	require.NoError(t, err)
	require.True(t, done)

	services, err := api.services(ctx, "sim-1")
	require.NoError(t, err)
	require.Equal(t, []airService{{Name: "ssh", NodePort: 22, WorkerFQDN: "worker.example", WorkerPort: 2222}}, services)

	_, err = api.simulation(ctx, "missing")
	require.ErrorIs(t, err, ErrAir)
	require.ErrorContains(t, err, "404", "the API error is in the message")

	bad, err := newAirAPI(srv.URL+"/api/v3", "wrong")
	require.NoError(t, err)
	_, err = bad.simulation(ctx, "sim-1")
	require.ErrorContains(t, err, "401")
}

func TestAirInstructionsDone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		instrs []airInstruction
		done   bool
		err    bool
	}{
		{name: "none yet", instrs: nil},
		{name: "only Air's own", instrs: []airInstruction{{Node: "n-1", State: "COMPLETE"}}},
		{name: "other node", instrs: []airInstruction{{Node: "n-2", State: "COMPLETE", CreatedByClient: true}}},
		{name: "running", instrs: []airInstruction{{Node: "n-1", State: "IN_PROGRESS", CreatedByClient: true}}},
		{name: "complete", instrs: []airInstruction{
			{Node: "n-1", State: "COMPLETE", CreatedByClient: true},
			{Node: "n-1", State: "READY"}, // Air's own hostname init doesn't count
		}, done: true},
		{name: "failed", instrs: []airInstruction{{Node: "n-1", State: "FAILED", CreatedByClient: true}}, err: true},
		{name: "cancelled", instrs: []airInstruction{{Node: "n-1", State: "CANCELLED", CreatedByClient: true}}, err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := airInstructionsDone(tc.instrs, "n-1")
			if tc.err {
				require.ErrorIs(t, err, ErrAir)

				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.done, done)
		})
	}
}

func TestAirInstallScript(t *testing.T) {
	script := airInstallScript("control-1", RegistryConfig{Repo: "ghcr.io", Prefix: "githedgehog"})
	require.Equal(t, "set -euo pipefail\n"+
		"cd /home/ubuntu/hhfab-air\n"+
		"./hhfab init -f -c fab.yaml -w include.yaml --registry-repo 'ghcr.io' --registry-prefix 'githedgehog'\n"+
		"./hhfab build --mode manual\n"+
		"cd result/control--control-1--install\n"+
		"./hhfab-recipe install -v\n", script)
	if bash, err := exec.LookPath("bash"); err == nil {
		out, err := exec.CommandContext(t.Context(), bash, "-n", "-c", script).CombinedOutput()
		require.NoError(t, err, "script syntax: %s", out)
	}

	require.Contains(t, airInstallScript("control-1", RegistryConfig{Repo: "a'b", Prefix: "p"}), `--registry-repo 'a'\''b'`)
}

func TestIsLocalRegistry(t *testing.T) {
	for repo, local := range map[string]bool{
		"127.0.0.1:30000":  true,
		"localhost":        true,
		"localhost:5000":   true,
		"192.168.1.10:443": true,
		"ghcr.io":          false,
		"ghcr.io:443":      false,
		"203.0.113.7":      false,
	} {
		require.Equal(t, local, isLocalRegistry(repo), repo)
	}
}
