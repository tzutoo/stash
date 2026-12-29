package pan115

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// QRToken is one 115 passport QR-login token.
type QRToken struct {
	UID       string
	Time      int64
	Sign      string
	QRCodeURL string
}

// QRStatus codes returned by the passport status endpoint.
const (
	QRStatusWaiting  = 0
	QRStatusScanned  = 1
	QRStatusSignedIn = 2
	QRStatusExpired  = -1
	QRStatusCanceled = -2
)

func (c *Client) qrGet(ctx context.Context, urlPath string, params url.Values) (map[string]any, error) {
	u := strings.TrimSuffix(c.qrBase, "/") + urlPath
	if encoded := params.Encode(); encoded != "" {
		u += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.apiHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("pan115: passport HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("pan115: invalid passport response: %w", err)
	}
	if msg, failed := apiStateError(parsed); failed {
		return nil, fmt.Errorf("pan115: passport request failed: %s", msg)
	}
	return parsed, nil
}

func qrData(resp map[string]any) (map[string]any, error) {
	data, ok := resp["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("pan115: passport response missing data")
	}
	return data, nil
}

// qrBindApp is the device class bound to the session at result-exchange
// time (mirrors p115qrcode's scan_qrcode default). It must not be
// "android": an android-bound session shares ssoent F1 with the phone app,
// so approving the QR logs the phone out, and logging the phone back in
// kills this session — mutual kick-out. alipaymini (R2) is a class users
// never hold interactively, so the sessions coexist.
const qrBindApp = "alipaymini"

// QRToken requests a new web QR login token from the 115 passport. The
// token endpoint is web-scoped in p115qrcode regardless of bind class;
// binding happens at result exchange (see QRResultCookies).
func (c *Client) QRToken(ctx context.Context) (QRToken, error) {
	resp, err := c.qrGet(ctx, "/api/1.0/web/1.0/token/", nil)
	if err != nil {
		return QRToken{}, err
	}
	data, err := qrData(resp)
	if err != nil {
		return QRToken{}, err
	}
	uid := entryString(data, "uid")
	tok := QRToken{
		UID:       uid,
		Time:      entryInt64(data, "time"),
		Sign:      entryString(data, "sign"),
		QRCodeURL: entryString(data, "qrcode"),
	}
	if tok.QRCodeURL == "" && uid != "" {
		tok.QRCodeURL = "https://115.com/scan/dg-" + uid
	}
	if tok.UID == "" {
		return QRToken{}, fmt.Errorf("pan115: passport token missing uid")
	}
	return tok, nil
}

// QRStatus polls the scan status for a token: 0 waiting, 1 scanned,
// 2 signed in, -1 expired, -2 canceled.
func (c *Client) QRStatus(ctx context.Context, tok QRToken) (int, error) {
	params := url.Values{}
	params.Set("uid", tok.UID)
	params.Set("time", strconv.FormatInt(tok.Time, 10))
	params.Set("sign", tok.Sign)
	resp, err := c.qrGet(ctx, "/get/status/", params)
	if err != nil {
		return 0, err
	}
	data, err := qrData(resp)
	if err != nil {
		return 0, err
	}
	return int(entryInt64(data, "status")), nil
}

// QRResultCookies exchanges a signed-in QR uid for the account cookies
// (UID/CID/SEID/KID map) from the passport result endpoint, binding the
// session to qrBindApp's device class.
func (c *Client) QRResultCookies(ctx context.Context, uid string) (map[string]string, error) {
	u := strings.TrimSuffix(c.qrBase, "/") + "/app/1.0/" + qrBindApp + "/1.0/login/qrcode/"
	form := url.Values{}
	form.Set("account", uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.apiHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("pan115: passport HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("pan115: invalid passport response: %w", err)
	}
	if msg, failed := apiStateError(parsed); failed {
		return nil, fmt.Errorf("pan115: passport result failed: %s", msg)
	}
	dmap, err := qrData(parsed)
	if err != nil {
		return nil, err
	}
	raw, ok := dmap["cookie"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("pan115: passport result missing cookie")
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out, nil
}
