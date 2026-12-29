package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/stashapp/stash/internal/manager"
	"github.com/stashapp/stash/internal/manager/config"
	"github.com/stashapp/stash/pkg/logger"
	"github.com/stashapp/stash/pkg/pan115"
)

// 115 QR-code login (env-gated). When STASH_115_QR_LOGIN=1, the login page
// offers scanning a 115 passport QR code with the 115 app; a confirmed scan
// whose account UID matches the allowlist (STASH_115_QR_ALLOWED_UID, or the
// UID from the configured pan115 cookies) creates a normal Stash session.
// Password login remains available as break-glass fallback.
const (
	env115QREnabled      = "STASH_115_QR_LOGIN"
	env115QRAllowed      = "STASH_115_QR_ALLOWED_UID"
	env115QRTrustMachine = "STASH_115_QR_TRUST_MACHINE"
	envCookiesPath       = "STASH_PAN115_COOKIES_PATH"

	qr115TTL = 3 * time.Minute
)

func qr115Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(env115QREnabled)))
	return v == "1" || v == "true"
}

// qr115ModeForState maps a 115 session health state to the login-page QR
// section mode: enroll (no account bound), active (healthy; renewal
// offered quietly), expired/unknown (renewal offered prominently).
func qr115ModeForState(state pan115.SessionState) string {
	switch state {
	case pan115.SessionNone:
		return "enroll"
	case pan115.SessionOK:
		return "active"
	case pan115.SessionExpired:
		return "expired"
	default:
		return "unknown"
	}
}

// qr115LoginMode reports how the login page should render the 115 QR
// section, or "" when QR login is disabled (section hidden). Unlike the
// previous enrolled-only gate, an expired-but-enrolled session still gets
// the QR section so it can be renewed from the browser.
func qr115LoginMode() string {
	if !qr115Enabled() {
		return ""
	}
	return qr115ModeForState(pan115.Default().CheckSession())
}

const env115RenewFlag = "STASH_115_RENEW_FLAG"

// touch115RenewFlag signals the container entrypoint supervisor that the
// 115 cookies changed, so it can rebuild the rclone config and remount
// /115 with the new credentials. Best-effort: outside the container
// (native dev runs) the flag file is harmless.
func touch115RenewFlag() {
	p := strings.TrimSpace(os.Getenv(env115RenewFlag))
	if p == "" {
		p = "/tmp/115-renewed"
	}
	_ = os.WriteFile(p, []byte("renewed\n"), 0o644)
}

// qr115TrustMachineOK reports whether passwordless trust-machine mode is on:
// enabled by env and the instance is enrolled to a 115 account. Intended only
// for instances reachable solely via localhost/Tailscale.
func qr115TrustMachineOK() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(env115QRTrustMachine)))
	return (v == "1" || v == "true") && pan115.Default().Enrolled()
}

func cookieStringFromMap(cookies map[string]string) string {
	parts := []string{}
	for _, k := range []string{"UID", "CID", "SEID", "KID"} {
		if v := strings.TrimSpace(cookies[k]); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

func qr115AllowedUID() string {
	if v := strings.TrimSpace(os.Getenv(env115QRAllowed)); v != "" {
		return v
	}
	return pan115.Default().AllowedUserID()
}

func qrUIDBase(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "_"); i > 0 {
		return s[:i]
	}
	return s
}

func qrUIDMatches(allowed, got string) bool {
	a, g := qrUIDBase(allowed), qrUIDBase(got)
	return a != "" && a == g
}

type qr115Session struct {
	token   pan115.QRToken
	expires time.Time
}

var (
	qr115Mu       sync.Mutex
	qr115Sessions = map[string]qr115Session{}
)

func writeQRJSON(w http.ResponseWriter, code int, v map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// pruneQR115SessionsLocked drops expired sessions. Caller holds qr115Mu.
func pruneQR115SessionsLocked() {
	now := time.Now()
	for id, s := range qr115Sessions {
		if now.After(s.expires) {
			delete(qr115Sessions, id)
		}
	}
}

func handle115QRStart() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !qr115Enabled() {
			writeQRJSON(w, http.StatusNotFound, map[string]any{"error": "115 QR login not enabled"})
			return
		}
		qr115Mu.Lock()
		pruneQR115SessionsLocked()
		// Single active token at a time: reuse it instead of minting new QR
		// codes on every page load/poll.
		for id, s := range qr115Sessions {
			qr115Mu.Unlock()
			writeQRJSON(w, http.StatusOK, map[string]any{
				"session_id": id,
				"qr_url":     s.token.QRCodeURL,
			})
			return
		}
		qr115Mu.Unlock()

		tok, err := pan115.Default().QRToken(r.Context())
		if err != nil {
			logger.Warnf("[115qr] token request failed: %v", err)
			writeQRJSON(w, http.StatusBadGateway, map[string]any{"error": "115 passport unavailable"})
			return
		}
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			writeQRJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
			return
		}
		id := hex.EncodeToString(raw)
		qr115Mu.Lock()
		qr115Sessions[id] = qr115Session{token: tok, expires: time.Now().Add(qr115TTL)}
		qr115Mu.Unlock()
		writeQRJSON(w, http.StatusOK, map[string]any{
			"session_id": id,
			"qr_url":     tok.QRCodeURL,
		})
	}
}

func handle115QRStatus() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !qr115Enabled() {
			writeQRJSON(w, http.StatusNotFound, map[string]any{"error": "115 QR login not enabled"})
			return
		}
		id := r.URL.Query().Get("session_id")
		qr115Mu.Lock()
		sess, ok := qr115Sessions[id]
		if ok && time.Now().After(sess.expires) {
			delete(qr115Sessions, id)
			ok = false
		}
		qr115Mu.Unlock()
		if !ok {
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "expired"})
			return
		}
		deleteSession := func() {
			qr115Mu.Lock()
			delete(qr115Sessions, id)
			qr115Mu.Unlock()
		}

		status, err := pan115.Default().QRStatus(r.Context(), sess.token)
		if err != nil {
			logger.Warnf("[115qr] status poll failed: %v", err)
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "error", "error": "passport unavailable"})
			return
		}
		switch status {
		case pan115.QRStatusWaiting:
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "waiting"})
		case pan115.QRStatusScanned:
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "scanned"})
		case pan115.QRStatusExpired:
			deleteSession()
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "expired"})
		case pan115.QRStatusCanceled:
			deleteSession()
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "canceled"})
		case pan115.QRStatusSignedIn:
			writeQRJSON(w, http.StatusOK, handle115QRSignedIn(w, r, sess, deleteSession))
		default:
			writeQRJSON(w, http.StatusOK, map[string]any{"status": "waiting"})
		}
	}
}

func handle115QRSignedIn(w http.ResponseWriter, r *http.Request, sess qr115Session, deleteSession func()) map[string]any {
	cookies, err := pan115.Default().QRResultCookies(r.Context(), sess.token.UID)
	if err != nil {
		logger.Warnf("[115qr] result exchange failed: %v", err)
		return map[string]any{"status": "error", "error": "passport result failed"}
	}
	allowed := qr115AllowedUID()
	if allowed != "" && !qrUIDMatches(allowed, cookies["UID"]) {
		logger.Warnf("[115qr] scanned account UID does not match allowlist")
		deleteSession()
		return map[string]any{"status": "denied", "error": "115 account not authorized for this Stash instance"}
	}
	if allowed == "" {
		logger.Warnf("[115qr] binding 115 account without UID allowlist; set %s to restrict", env115QRAllowed)
	}
	cookieStr := cookieStringFromMap(cookies)
	if cookieStr == "" {
		return map[string]any{"status": "error", "error": "passport returned no usable cookies"}
	}
	if p := strings.TrimSpace(os.Getenv(envCookiesPath)); p != "" {
		if err := os.WriteFile(p, []byte(cookieStr), 0o600); err != nil {
			logger.Errorf("[115qr] writing cookies file failed: %v", err)
			return map[string]any{"status": "error", "error": "internal error"}
		}
	}
	pan115.Default().SetCookies(cookieStr)
	touch115RenewFlag()
	logger.Infof("[115qr] 115 account bound to this Stash instance")
	username := config.GetInstance().GetUsername()
	if username == "" {
		return map[string]any{"status": "error", "error": "stash username not configured"}
	}
	if err := manager.GetInstance().SessionStore.LoginAsUser(w, r, username); err != nil {
		logger.Errorf("[115qr] session creation failed: %v", err)
		return map[string]any{"status": "error", "error": "internal error"}
	}
	deleteSession()
	return map[string]any{"status": "signed_in"}
}
