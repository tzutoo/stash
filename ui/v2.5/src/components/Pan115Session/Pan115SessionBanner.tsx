import React, { useCallback, useEffect, useRef, useState } from "react";
import { Alert, Button, Spinner } from "react-bootstrap";
import { useIntl } from "react-intl";
import QRCode from "qrcode";
import { usePan115Session } from "src/core/StashService";
import { ModalComponent } from "../Shared/Modal";

type QRFlowStatus =
  | "idle"
  | "starting"
  | "waiting"
  | "scanned"
  | "success"
  | "denied"
  | "expired"
  | "error";

/**
 * Warns when the 115 cloud session has expired (transcoded playback
 * unavailable) and offers QR renewal in-app via the login QR endpoints.
 * Renewal hot-swaps the server-side client and triggers an automatic
 * /115 remount in the container entrypoint — no logout or restart.
 */
export const Pan115SessionBanner: React.FC = () => {
  const intl = useIntl();
  const { data, refetch } = usePan115Session();
  const [dismissed, setDismissed] = useState(false);
  const [showModal, setShowModal] = useState(false);
  const [flow, setFlow] = useState<QRFlowStatus>("idle");
  const [qrUrl, setQrUrl] = useState<string | null>(null);
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const pollTimer = useRef<number | null>(null);
  const sessionId = useRef<string | null>(null);
  const terminalRef = useRef(false);

  const state = data?.pan115SessionState;
  const qrEnabled = data?.pan115QREnabled ?? false;
  const showBanner = state === "expired" && qrEnabled && !dismissed;

  const stopPolling = useCallback(() => {
    if (pollTimer.current !== null) {
      window.clearInterval(pollTimer.current);
      pollTimer.current = null;
    }
  }, []);

  useEffect(() => stopPolling, [stopPolling]);

  useEffect(() => {
    if (qrUrl && canvasRef.current) {
      QRCode.toCanvas(
        canvasRef.current,
        qrUrl,
        { width: 220, margin: 2 },
        () => {}
      );
    }
  }, [qrUrl]);

  const pollOnce = useCallback(async () => {
    if (!sessionId.current || terminalRef.current) return;
    try {
      const res = await fetch(
        `/login/qr/status?session_id=${encodeURIComponent(sessionId.current)}`
      );
      const d = await res.json();
      if (terminalRef.current) return;
      if (d.status === "signed_in") {
        terminalRef.current = true;
        stopPolling();
        setFlow("success");
        refetch();
      } else if (d.status === "scanned") {
        setFlow("scanned");
      } else if (d.status === "waiting") {
        setFlow("waiting");
      } else if (d.status === "denied") {
        terminalRef.current = true;
        stopPolling();
        setFlow("denied");
      } else if (d.status === "expired" || d.status === "canceled") {
        terminalRef.current = true;
        stopPolling();
        setFlow("expired");
      } else if (d.status === "error") {
        terminalRef.current = true;
        stopPolling();
        setFlow("error");
      }
    } catch {
      if (terminalRef.current) return;
      terminalRef.current = true;
      stopPolling();
      setFlow("error");
    }
  }, [refetch, stopPolling]);

  const startFlow = useCallback(async () => {
    stopPolling();
    terminalRef.current = false;
    setFlow("starting");
    setQrUrl(null);
    try {
      const res = await fetch("/login/qr/start", { method: "POST" });
      const d = await res.json();
      if (!d.qr_url || !d.session_id) throw new Error("no qr_url");
      sessionId.current = d.session_id;
      setQrUrl(d.qr_url);
      setFlow("waiting");
      pollTimer.current = window.setInterval(() => {
        void pollOnce();
      }, 2000);
    } catch {
      setFlow("error");
    }
  }, [pollOnce, stopPolling]);

  const handleClose = useCallback(() => {
    stopPolling();
    setShowModal(false);
    setFlow("idle");
    setQrUrl(null);
    sessionId.current = null;
  }, [stopPolling]);

  const handleRenew = useCallback(() => {
    setShowModal(true);
    void startFlow();
  }, [startFlow]);

  const isErrorState =
    flow === "denied" || flow === "expired" || flow === "error";

  const flowText = () => {
    switch (flow) {
      case "waiting":
        return intl.formatMessage({ id: "pan115.scan_hint" });
      case "scanned":
        return intl.formatMessage({ id: "pan115.scanned" });
      case "denied":
        return intl.formatMessage({ id: "pan115.denied" });
      case "expired":
        return intl.formatMessage({ id: "pan115.qr_expired" });
      case "error":
        return intl.formatMessage({ id: "pan115.error_retry" });
      default:
        return "";
    }
  };

  return (
    <>
      {showBanner && (
        <Alert
          variant="warning"
          dismissible
          onClose={() => setDismissed(true)}
          className="mb-0 rounded-0 border-0 border-bottom"
        >
          <div className="d-flex align-items-center gap-2 flex-wrap">
            <span>
              {intl.formatMessage({ id: "pan115.session_expired_body" })}
            </span>
            <Button size="sm" variant="warning" onClick={handleRenew}>
              {intl.formatMessage({ id: "pan115.renew" })}
            </Button>
          </div>
        </Alert>
      )}
      <ModalComponent
        show={showModal}
        onHide={handleClose}
        header={intl.formatMessage({ id: "pan115.session_expired_title" })}
        accept={{
          text: intl.formatMessage({ id: "pan115.close" }),
          onClick: handleClose,
        }}
        leftFooterButtons={
          isErrorState ? (
            <Button variant="primary" onClick={() => void startFlow()}>
              {intl.formatMessage({ id: "pan115.retry" })}
            </Button>
          ) : undefined
        }
      >
        {flow === "success" ? (
          <div className="text-center">
            <p className="fw-bold">
              {intl.formatMessage({ id: "pan115.success_title" })}
            </p>
            <p className="text-muted">
              {intl.formatMessage({ id: "pan115.success_body" })}
            </p>
          </div>
        ) : (
          <div className="text-center">
            {flow === "starting" && (
              <Spinner animation="border" role="status" className="m-3" />
            )}
            {qrUrl && (flow === "waiting" || flow === "scanned") && (
              <div>
                <canvas ref={canvasRef} className="mx-auto d-block" />
              </div>
            )}
            <p className={isErrorState ? "text-danger mt-2" : "mt-2"}>
              {flowText()}
            </p>
          </div>
        )}
      </ModalComponent>
    </>
  );
};
