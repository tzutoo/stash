package pan115

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// VpnState mirrors the gateway agent's /state response (vpn-gateway/agent.py).
type VpnState struct {
	Location        string  `json:"location"`
	Choice          string  `json:"choice"`
	GatewayLocation *string `json:"gatewayLocation"`
	Connected       bool    `json:"connected"`
	GatewayStatus   string  `json:"gatewayStatus"`
	ExitIP          *string `json:"exitIp"`
	ExitLoc         *string `json:"exitLoc"`
	Error           *string `json:"error"`
}

const envVpnAgentURL = "STASH_PAN115_VPN_AGENT"

func vpnAgentBase() string {
	if v := strings.TrimSpace(os.Getenv(envVpnAgentURL)); v != "" {
		return strings.TrimSuffix(v, "/")
	}
	return "http://127.0.0.1:8798"
}

// vpnAgentClient never uses env proxies: the agent is loopback-only in
// the shared network namespace, and Stash's own egress must not loop
// through the shim when asking the agent about the shim.
var vpnAgentClient = &http.Client{
	Timeout:   120 * time.Second,
	Transport: &http.Transport{Proxy: nil},
}

func callVpnAgent(ctx context.Context, method, path string, body any) (VpnState, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return VpnState{}, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, vpnAgentBase()+path, rdr)
	if err != nil {
		return VpnState{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := vpnAgentClient.Do(req)
	if err != nil {
		return VpnState{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return VpnState{}, err
	}
	var st VpnState
	if err := json.Unmarshal(data, &st); err != nil {
		return VpnState{}, fmt.Errorf("pan115: bad agent response: %w", err)
	}
	if st.Error != nil && *st.Error != "" && resp.StatusCode >= 400 {
		return st, fmt.Errorf("pan115: vpn agent: %s", *st.Error)
	}
	return st, nil
}

// FetchVpnState returns the gateway agent's current state. On agent
// failure it returns an "unknown" state carrying the error, so the UI
// can render a degraded banner instead of a GraphQL error.
func FetchVpnState(ctx context.Context) VpnState {
	st, err := callVpnAgent(ctx, http.MethodGet, "/state", nil)
	if err != nil {
		msg := err.Error()
		return VpnState{
			Location:  "unknown",
			Choice:    "unknown",
			Connected: false,
			Error:     &msg,
		}
	}
	return st
}

// SwitchVpn asks the agent to switch egress location: off|KH|CN.
func SwitchVpn(ctx context.Context, location string) (VpnState, error) {
	return callVpnAgent(ctx, http.MethodPost, "/set", map[string]string{"location": location})
}
