package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// state is the -state file: one entry per pair. It holds MQTT passwords and
// Pilot tokens of simulated devices, so it is written 0600.
type state struct {
	path  string
	mu    sync.Mutex
	Pairs []*pairState `json:"pairs"`
}

type pairState struct {
	RCSN         string    `json:"rc_sn"`
	AircraftSN   string    `json:"aircraft_sn"`
	Token        string    `json:"token,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	MQTTHost     string    `json:"mqtt_host,omitempty"`
	MQTTUsername string    `json:"mqtt_username,omitempty"`
	MQTTPassword string    `json:"mqtt_password,omitempty"`
}

func loadState(path string) (*state, error) {
	st := &state{path: path}
	b, err := os.ReadFile(path) //nolint:gosec // operator's own file
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	st.path = path
	return st, nil
}

// pair returns entry i, creating it (with random SNs unless given) when new.
// SNs given on the command line replace the saved ones and drop the saved
// login, which belonged to the old SN.
func (s *state) pair(i int, o options) *pairState {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.Pairs) <= i {
		s.Pairs = append(s.Pairs, &pairState{RCSN: "SIMRC" + randID(9), AircraftSN: "SIMAC" + randID(9)})
	}
	p := s.Pairs[i]
	if o.RCSN != "" && o.RCSN != p.RCSN {
		*p = pairState{RCSN: o.RCSN, AircraftSN: p.AircraftSN}
	}
	if o.AircraftSN != "" {
		p.AircraftSN = o.AircraftSN
	}
	return p
}

func (s *state) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, b, 0o600)
}

const idChars = "0123456789ABCDEFGHJKLMNPQRSTUVWXYZ"

func randID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = idChars[int(b[i])%len(idChars)]
	}
	return string(b)
}
