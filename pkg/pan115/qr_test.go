package pan115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func fakePassport(t *testing.T, status int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/1.0/web/1.0/token/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"uid": "999888", "time": float64(1700000000), "sign": "signx",
				"qrcode": "https://115.com/scan/dg-999888",
			},
		})
	})
	mux.HandleFunc("/get/status/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("uid") != "999888" || r.URL.Query().Get("sign") != "signx" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data":  map[string]any{"status": float64(status)},
		})
	})
	mux.HandleFunc("/app/1.0/"+qrBindApp+"/1.0/login/qrcode/", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("account") != "999888" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{"cookie": map[string]any{
				"UID": "999888_abc", "CID": "c1", "SEID": "s1", "KID": "k1",
			}},
		})
	})
	return httptest.NewServer(mux)
}

func TestQRFlow(t *testing.T) {
	srv := fakePassport(t, QRStatusSignedIn)
	defer srv.Close()

	c := New(testCookies)
	c.qrBase = srv.URL

	tok, err := c.QRToken(context.Background())
	if err != nil {
		t.Fatalf("QRToken: %v", err)
	}
	if tok.UID != "999888" || tok.Time != 1700000000 || tok.Sign != "signx" || tok.QRCodeURL != "https://115.com/scan/dg-999888" {
		t.Fatalf("token = %+v", tok)
	}
	st, err := c.QRStatus(context.Background(), tok)
	if err != nil {
		t.Fatalf("QRStatus: %v", err)
	}
	if st != QRStatusSignedIn {
		t.Fatalf("status = %d, want %d", st, QRStatusSignedIn)
	}
	cookies, err := c.QRResultCookies(context.Background(), tok.UID)
	if err != nil {
		t.Fatalf("QRResultCookies: %v", err)
	}
	if cookies["UID"] != "999888_abc" || cookies["CID"] != "c1" || cookies["SEID"] != "s1" || cookies["KID"] != "k1" {
		t.Fatalf("cookies = %v", cookies)
	}
}

func TestQRStatusWaiting(t *testing.T) {
	srv := fakePassport(t, QRStatusWaiting)
	defer srv.Close()

	c := New(testCookies)
	c.qrBase = srv.URL

	tok, err := c.QRToken(context.Background())
	if err != nil {
		t.Fatalf("QRToken: %v", err)
	}
	st, err := c.QRStatus(context.Background(), tok)
	if err != nil {
		t.Fatalf("QRStatus: %v", err)
	}
	if st != QRStatusWaiting {
		t.Fatalf("status = %d, want %d", st, QRStatusWaiting)
	}
}
