package api

import (
	"context"
	"fmt"

	"github.com/stashapp/stash/pkg/pan115"
)

func vpnStateModel(st pan115.VpnState) *Pan115VpnState {
	return &Pan115VpnState{
		Location:        st.Location,
		Choice:          st.Choice,
		GatewayLocation: st.GatewayLocation,
		Connected:       st.Connected,
		ExitIP:          st.ExitIP,
		ExitLoc:         st.ExitLoc,
		Error:           st.Error,
	}
}

func (r *mutationResolver) Pan115VpnSwitch(ctx context.Context, location string) (*Pan115VpnState, error) {
	switch location {
	case "off", "KH", "CN":
	default:
		return nil, fmt.Errorf("pan115: invalid vpn location %q (want off|KH|CN)", location)
	}
	st, err := pan115.SwitchVpn(ctx, location)
	if err != nil && st.Location == "" {
		msg := err.Error()
		return &Pan115VpnState{
			Location:  "unknown",
			Choice:    "unknown",
			Connected: false,
			Error:     &msg,
		}, nil
	}
	return vpnStateModel(st), nil
}
