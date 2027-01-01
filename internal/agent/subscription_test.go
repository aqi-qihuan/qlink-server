package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateWebhookURLSSRF(t *testing.T) {
	for _, bad := range []string{
		"http://127.0.0.1/hook", "http://localhost/hook", "http://10.0.0.1/hook",
		"http://169.254.169.254/latest/meta-data", "ftp://example.com/hook",
		"http://user:pass@example.com/hook", "https://[::1]/hook",
	} {
		if _, err := ValidateWebhookURL(bad, false); err == nil {
			t.Fatalf("SSRF url should be rejected: %s", bad)
		}
	}
	got, err := ValidateWebhookURL("https://example.com/hook", false)
	if err != nil || got != "https://example.com/hook" {
		t.Fatalf("public url rejected: %s %v", got, err)
	}
	if _, err := ValidateWebhookURL("http://127.0.0.1:18080/hook", true); err != nil {
		t.Fatalf("explicit local allow should work in tests: %v", err)
	}
}

func TestSignAndDeliverOne(t *testing.T) {
	secret := "test-secret-123"
	ts := "1798450000"
	body := []byte(`{"code":"ab1c2d0"}`)
	want := Sign(secret, ts, body)
	if len(want) != 71 || want[:7] != "sha256=" {
		t.Fatalf("bad signature format: %s", want)
	}
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		var buf []byte
		buf = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		if r.Header.Get("X-QLink-Signature") != Sign(secret, r.Header.Get("X-QLink-Timestamp"), buf) {
			t.Errorf("HMAC signature mismatch")
		}
		if r.Header.Get("X-QLink-Event") != "visit" {
			t.Errorf("event header missing")
		}
		var payload map[string]any
		_ = json.Unmarshal(buf, &payload)
		if payload["sample"] != false || payload["mode"] != "stream" {
			t.Errorf("missing sample:false/mode:stream contract: %v", payload)
		}
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	m := NewSubscriptionManager(nil, nil, nil, true)
	status, errMsg := m.deliverOne(EventSubscription{Endpoint: srv.URL, Secret: secret},
		VisitEvent{EventID: "ab1c2d0-1", Type: "visit", Code: "ab1c2d0", Sample: false, Mode: "stream"})
	if errMsg != "" || status != http.StatusOK || attempts != 2 {
		t.Fatalf("retry delivery failed: status=%d err=%s attempts=%d", status, errMsg, attempts)
	}
}
