// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package pdu

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// modelPDU models NETIO outlets: Action 2 switches the outlet off after a short delay and back on 5s after the request,
// and any state-changing request to it in that window gets 400. A stuck PDU accepts Action 2 and changes nothing. A
// request sent before every earlier cycled outlet was read off counts as early.
type modelPDU struct {
	stuck bool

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

	req := struct {
		Outputs []struct {
			ID     int `json:"ID"`
			Action int `json:"Action"`
		} `json:"Outputs"`
	}{}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Outputs) != 1 {
		w.WriteHeader(http.StatusBadRequest)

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
	if len(m.posts) != len(order) {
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
	if !strings.Contains(fmt.Sprint(m.posts), "1 2") {
		t.Errorf("PDU got requests for outlets %v, want outlets 1 and 2 back to back", m.posts)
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
