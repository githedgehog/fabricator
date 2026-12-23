// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package pdu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// modelPDU models NETIO outlets: Action 2 switches the outlet off after a short delay and back on 5s after the request,
// and any state-changing request to it in that window gets 400. A stuck PDU accepts Action 2 and changes nothing. A
// request sent before every earlier cycled outlet was read off counts as early. Requests to outlets in postDelay reach
// the PDU after that delay.
type modelPDU struct {
	stuck     bool
	postDelay map[int]time.Duration

	mu       sync.Mutex
	state    map[int]int
	offAt    map[int]time.Time
	offUntil map[int]time.Time
	seenOff  map[int]bool
	posts    []int
	rejected int
	early    int
}

func newModelPDU(t *testing.T, stuck bool, ids ...int) (*modelPDU, string) {
	t.Helper()

	m := &modelPDU{
		stuck:    stuck,
		state:    map[int]int{},
		offAt:    map[int]time.Time{},
		offUntil: map[int]time.Time{},
		seenOff:  map[int]bool{},
	}
	for _, id := range ids {
		m.state[id] = 1
	}

	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)

	return m, strings.TrimPrefix(srv.URL, "http://")
}

func (m *modelPDU) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	req := struct {
		Outputs []struct {
			ID     int `json:"ID"`
			Action int `json:"Action"`
		} `json:"Outputs"`
	}{}
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Outputs) != 1 {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		time.Sleep(m.postDelay[req.Outputs[0].ID])
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	for id, at := range m.offAt {
		if !now.Before(at) {
			m.state[id] = 0
			delete(m.offAt, id)
		}
	}
	for id, until := range m.offUntil {
		if !now.Before(until) {
			m.state[id] = 1
			delete(m.offUntil, id)
		}
	}

	if r.Method == http.MethodGet {
		resp := Response{}
		for id, state := range m.state {
			resp.Outputs = append(resp.Outputs, Outlet{ID: id, State: state})
			if state == 0 {
				m.seenOff[id] = true
			}
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
		}

		return
	}

	id := req.Outputs[0].ID
	for _, prev := range m.posts {
		if !m.seenOff[prev] {
			m.early++
		}
	}
	m.posts = append(m.posts, id)

	if _, busy := m.offUntil[id]; busy || req.Outputs[0].Action != 2 {
		m.rejected++
		w.WriteHeader(http.StatusBadRequest)

		return
	}
	if !m.stuck {
		m.offAt[id] = now.Add(200 * time.Millisecond)
		m.offUntil[id] = now.Add(5 * time.Second)
	}
}

func outlets(host string, ids ...int) []PDUOutlet {
	res := make([]PDUOutlet, 0, len(ids))
	for _, id := range ids {
		res = append(res, PDUOutlet{PDU: host, ID: id})
	}

	return res
}

func TestCycleOutlets(t *testing.T) {
	m, host := newModelPDU(t, false, 1, 2, 3, 4, 5)

	order := []int{3, 4, 5, 1, 2}
	for _, id := range order {
		if err := CycleOutlets(t.Context(), "user", "pass", outlets(host, id)); err != nil {
			t.Fatalf("cycling outlet %d: %v", id, err)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rejected != 0 || m.early != 0 {
		t.Errorf("PDU rejected %d requests, got %d before the previous outlet read off", m.rejected, m.early)
	}
	if !slices.Equal(m.posts, order) {
		t.Errorf("PDU got requests for outlets %v, want %v", m.posts, order)
	}
}

// switch 1 has two PSUs on outlets 1 and 2: no other switch may be cycled between them
func TestCycleOutletsConcurrent(t *testing.T) {
	m, host := newModelPDU(t, false, 1, 2, 3, 4)

	wg := sync.WaitGroup{}
	for _, ids := range [][]int{{1, 2}, {3}, {4}} {
		wg.Go(func() {
			if err := CycleOutlets(t.Context(), "user", "pass", outlets(host, ids...)); err != nil {
				t.Errorf("cycling outlets %v: %v", ids, err)
			}
		})
	}
	wg.Wait()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rejected != 0 || m.early != 0 {
		t.Errorf("PDU rejected %d requests, got %d before the previous outlet read off", m.rejected, m.early)
	}
	if posts := slices.Sorted(slices.Values(m.posts)); !slices.Equal(posts, []int{1, 2, 3, 4}) {
		t.Errorf("PDU got requests for outlets %v, want one for each of 1 to 4", m.posts)
	}
	if !strings.Contains(fmt.Sprint(m.posts), "1 2") {
		t.Errorf("PDU got requests for outlets %v, want outlets 1 and 2 back to back", m.posts)
	}
}

// the request for the second PSU reaches the PDU only when the first one is about to switch back on, so both read off but
// never at the same time
func TestCycleOutletsNoOverlap(t *testing.T) {
	m, host := newModelPDU(t, false, 1, 2)
	m.postDelay = map[int]time.Duration{2: 5 * time.Second}

	err := CycleOutlets(t.Context(), "user", "pass", outlets(host, 1, 2))
	if err == nil || !strings.Contains(err.Error(), "outlet 1 on PDU "+host+" not confirmed off together") {
		t.Fatalf("got %v, want the not confirmed off together error", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(m.posts, []int{1, 2}) || !m.seenOff[1] || !m.seenOff[2] {
		t.Errorf("PDU got requests for outlets %v, read off %v, want both cycled and read off", m.posts, m.seenOff)
	}
}

// a reinstall retry and the hard reset can cycle the same switch right after each other
func TestCycleOutletsSameSwitchAgain(t *testing.T) {
	m, host := newModelPDU(t, false, 1, 2)

	for range 2 {
		if err := CycleOutlets(t.Context(), "user", "pass", outlets(host, 1, 2)); err != nil {
			t.Fatalf("cycling outlets: %v", err)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rejected != 0 || !slices.Equal(m.posts, []int{1, 2, 1, 2}) {
		t.Errorf("PDU got requests for outlets %v and rejected %d, want both cycled twice", m.posts, m.rejected)
	}
}

// a caller waiting for another switch to be cycled returns when its context is cancelled
func TestCycleOutletsCancelledWhileWaiting(t *testing.T) {
	m, host := newModelPDU(t, false, 1)

	cycleSem <- struct{}{}
	defer func() { <-cycleSem }()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if err := CycleOutlets(ctx, "user", "pass", outlets(host, 1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want the context error", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.posts) != 0 {
		t.Errorf("PDU got requests for outlets %v, want none", m.posts)
	}
}

func TestCycleOutletsNotSwitchedOff(t *testing.T) {
	m, host := newModelPDU(t, true, 5, 6)

	err := CycleOutlets(t.Context(), "user", "pass", outlets(host, 5, 6))
	if err == nil || !strings.Contains(err.Error(), "PDU "+host+" accepted the cycle of outlet 5 but did not switch it off") {
		t.Fatalf("got %v, want the not switched off error", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.posts) != 1 {
		t.Errorf("PDU got %d requests, want 1", len(m.posts))
	}
}
