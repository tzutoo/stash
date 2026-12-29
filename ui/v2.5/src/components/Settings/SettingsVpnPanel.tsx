import React from "react";
import { Alert, Button, ButtonGroup, Spinner } from "react-bootstrap";
import { useIntl } from "react-intl";
import { usePan115VpnState, usePan115VpnSwitch } from "src/core/StashService";
import { SettingSection } from "./SettingSection";

const LOCATIONS = [
  { id: "off", labelID: "pan115.vpn_off" },
  { id: "CN", labelID: "pan115.vpn_cn" },
  { id: "KH", labelID: "pan115.vpn_kh" },
] as const;

/**
 * AdGuard VPN egress switcher for container 115 traffic.
 * Talks to the in-container gateway agent via the Stash backend
 * (pan115VpnState / pan115VpnSwitch); switching is instant once the
 * tunnel is up - the proxy shim in the gateway routes per choice.
 */
export const SettingsVpnPanel: React.FC = () => {
  const intl = useIntl();
  const { data, loading } = usePan115VpnState();
  const [switchVpn, { loading: switching }] = usePan115VpnSwitch();
  const state = data?.pan115VpnState;

  const onSwitch = (location: string) => {
    switchVpn({ variables: { location } });
  };

  return (
    <SettingSection headingID="pan115.vpn_title">
      <div className="mb-3">
        <ButtonGroup>
          {LOCATIONS.map((loc) => (
            <Button
              key={loc.id}
              active={state?.location === loc.id}
              variant={
                state?.location === loc.id ? "primary" : "outline-secondary"
              }
              disabled={switching || loading}
              onClick={() => onSwitch(loc.id)}
            >
              {intl.formatMessage({ id: loc.labelID })}
            </Button>
          ))}
        </ButtonGroup>
        {switching && (
          <span className="ms-3">
            <Spinner animation="border" size="sm" className="me-2" />
            {intl.formatMessage({ id: "pan115.vpn_switching" })}
          </span>
        )}
      </div>
      {loading && !state ? (
        <Spinner animation="border" />
      ) : (
        state && (
          <>
            <div>
              {intl.formatMessage({ id: "pan115.vpn_effective" })}{" "}
              <strong>{state.location}</strong>
              {state.exitIp && (
                <>
                  {" "}
                  · {intl.formatMessage({ id: "pan115.vpn_exit" })}{" "}
                  <code>
                    {state.exitIp}
                    {state.exitLoc ? ` (${state.exitLoc})` : ""}
                  </code>
                </>
              )}
            </div>
            <div className="text-muted">
              {intl.formatMessage({
                id: state.connected
                  ? "pan115.vpn_gateway_connected"
                  : "pan115.vpn_gateway_disconnected",
              })}
              {state.choice && state.choice !== state.location
                ? ` · choice: ${state.choice}`
                : ""}
            </div>
            {state.error && (
              <Alert variant="danger" className="mt-3 mb-0">
                {state.error}
              </Alert>
            )}
          </>
        )
      )}
    </SettingSection>
  );
};
