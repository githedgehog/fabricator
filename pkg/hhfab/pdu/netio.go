// Copyright 2024 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package pdu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// NetioOutlet defines the structure for each outlet.
type Outlet struct {
	ID      int     `json:"ID"`
	Name    string  `json:"Name"`
	State   int     `json:"State"`
	Current float64 `json:"Current"`
	Load    int     `json:"Load"`
}

// NetioResponse defines the response structure containing multiple outlets.
type Response struct {
	Outputs []Outlet `json:"Outputs"`
}

type Agent struct {
	DeviceName string `json:"DeviceName"`
}

type AgentResponse struct {
	Agent Agent `json:"Agent"`
}

func GetStatus(ctx context.Context, pduIP, username, password string) (*Response, error) {
	url := fmt.Sprintf("http://%s/netio.json", pduIP)

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.SetBasicAuth(username, password)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	// Check if the response status is 200 OK, otherwise log the response body
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		slog.Error("Error response from PDU", "body", body)

		return nil, fmt.Errorf("unexpected response status: %d", resp.StatusCode) //nolint:err113
	}

	var Resp Response
	err = json.NewDecoder(resp.Body).Decode(&Resp)
	if err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return &Resp, nil
}

type Action string

const (
	ActionOn    Action = "on"
	ActionOff   Action = "off"
	ActionCycle Action = "cycle"
)

var Actions = []Action{
	ActionOn,
	ActionOff,
	ActionCycle,
}

var ActionMap = map[Action]int{
	ActionOff:   0,
	ActionOn:    1,
	ActionCycle: 2,
}

func ControlOutlet(ctx context.Context, pduIP, username, password string, outletID int, action Action) error {
	url := fmt.Sprintf("http://%s/netio.json", pduIP)
	data := fmt.Sprintf(`{"Outputs":[{"ID":%d,"Action":%d}]}`, outletID, ActionMap[action])

	// the caller's context may have no deadline, so a PDU that never answers would block forever otherwise
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(username, password)

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to control outlet: %s", resp.Status) //nolint:err113
	}

	return nil
}

const outletWaitTimeout = 30 * time.Second

// WaitOutlet waits for the outlet to report the state the on or off action sets
func WaitOutlet(ctx context.Context, pduIP, username, password string, outletID int, action Action) error {
	ctx, cancel := context.WithTimeout(ctx, outletWaitTimeout)
	defer cancel()

	for {
		resp, err := GetStatus(ctx, pduIP, username, password)
		if err != nil {
			slog.Debug("Failed to get PDU status while waiting for outlet", "pdu", pduIP, "err", err)
		} else {
			for _, outlet := range resp.Outputs {
				if outlet.ID == outletID && outlet.State == ActionMap[action] {
					return nil
				}
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for outlet %d to be %s: %w", outletID, action, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// a cycle switches the outlet off for the short off Delay (5s by default), so the off state is seen well before that
const cycleOffTimeout = 4 * time.Second

// held across the cycle requests and off waits of one switch, so concurrent callers (reinstall retries) cycle one
// outlet at a time and cannot cycle another switch between the outlets of a switch with several PSUs
var cycleSem = make(chan struct{}, 1)

// a PDU rejects any change to an outlet during the short off Delay (5s by default) of its cycle, plus a margin
const cycleInterval = 6 * time.Second

// when the PDU last accepted a cycle of the outlet, guarded by cycleSem
var lastCycle = map[PDUOutlet]time.Time{}

// PDUOutlet is an outlet on a PDU
type PDUOutlet struct {
	PDU string
	ID  int
}

// CycleOutlets cycles the outlets of one switch in order and waits for each to read off before the next, so the next
// outlet is only cycled after this one switched: back to back cycle requests can leave a NETIO outlet rejecting every
// change until the PDU is restarted. It fails if the outlets are not confirmed off all at the same time, as the switch may
// then have kept power.
func CycleOutlets(ctx context.Context, username, password string, outlets []PDUOutlet) error {
	select {
	case cycleSem <- struct{}{}:
		defer func() { <-cycleSem }()
	case <-ctx.Done():
		return fmt.Errorf("waiting to cycle outlets: %w", ctx.Err())
	}

	// wait for all outlets before the first request, as a wait between them could let the first one switch back on
	wait := time.Duration(0)
	for _, outlet := range outlets {
		wait = max(wait, time.Until(lastCycle[outlet].Add(cycleInterval)))
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return fmt.Errorf("waiting to cycle outlets again: %w", ctx.Err())
	}

	for _, outlet := range outlets {
		if err := ControlOutlet(ctx, outlet.PDU, username, password, outlet.ID, ActionCycle); err != nil {
			return fmt.Errorf("cycling outlet %d on PDU %s: %w", outlet.ID, outlet.PDU, err)
		}
		lastCycle[outlet] = time.Now()

		waitCtx, cancel := context.WithTimeout(ctx, cycleOffTimeout)
		err := WaitOutlet(waitCtx, outlet.PDU, username, password, outlet.ID, ActionOff)
		cancel()
		if err != nil {
			return fmt.Errorf("PDU %s accepted the cycle of outlet %d but did not switch it off: %w", outlet.PDU, outlet.ID, err)
		}
	}

	// an outlet that still reads off after the last one read off was off together with it
	for idx := range len(outlets) - 1 {
		outlet := outlets[idx]

		waitCtx, cancel := context.WithTimeout(ctx, cycleOffTimeout)
		err := WaitOutlet(waitCtx, outlet.PDU, username, password, outlet.ID, ActionOff)
		cancel()
		if err != nil {
			return fmt.Errorf("outlet %d on PDU %s not confirmed off together with the other outlets, switch may not have lost power: %w", outlet.ID, outlet.PDU, err)
		}
	}

	return nil
}

// GetPDUName queries the PDU for its name.
func GetPDUName(ctx context.Context, pduIP, username, password string) (string, error) {
	url := fmt.Sprintf("http://%s/netio.json", pduIP)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.SetBasicAuth(username, password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to query PDU: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode) //nolint:err113
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	var AgentResponse AgentResponse
	if err := json.Unmarshal(body, &AgentResponse); err != nil {
		return "", fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return AgentResponse.Agent.DeviceName, nil
}
