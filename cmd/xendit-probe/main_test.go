package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testKey = "xnd_development_unit"

func newProber(t *testing.T, gap time.Duration, h http.HandlerFunc) prober {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return prober{srv.URL, testKey, gap, srv.Client()}
}

func TestCreateSendsRequestAndHidesSecrets(t *testing.T) {
	p := newProber(t, 0, func(w http.ResponseWriter, r *http.Request) {
		user, _, _ := r.BasicAuth()
		if user != testKey || r.Header.Get("api-version") != apiVersion || r.URL.Path != "/v3/payment_requests" {
			t.Errorf("unexpected request: %s %v", r.URL.Path, r.Header)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["channel_code"] != "QRIS" || body["type"] != "PAY" || body["reference_id"] == "" {
			t.Errorf("unexpected body: %v", body)
		}
		w.Header().Set("Rate-Limit-Remaining", "59")
		w.Header().Set("Set-Cookie", "session=private")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"business_id": "acct-1", "latest_payment": {"business_id":"acct-1"}, "echo": "` + testKey + `", "display_name": "Jane \"JJ\" Doe", "value": "https://pay.test/?token=tok-1", "status": "REQUIRES_ACTION"}`))
	})
	f, err := p.create(context.Background(), methods[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := save(dir, "create-qris", f); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "create-qris.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{testKey, "acct-1", "Doe", "tok-1", "private", "Authorization"} {
		if strings.Contains(string(saved), secret) {
			t.Errorf("fixture contains %q", secret)
		}
	}
	for _, want := range []string{`"status_code": 201`, `"Rate-Limit-Remaining": "59"`, "REQUIRES_ACTION"} {
		if !strings.Contains(string(saved), want) {
			t.Errorf("fixture misses %q", want)
		}
	}
}

func TestCreateRecordsFailures(t *testing.T) {
	p := newProber(t, 0, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("<html>bad gateway</html>"))
	})
	f, err := p.create(context.Background(), methods[0])
	if err != nil || f.StatusCode != http.StatusBadGateway || !json.Valid(f.Response) {
		t.Errorf("non-JSON answer: %+v, %v", f, err)
	}

	p = newProber(t, 0, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	f, err = p.create(context.Background(), methods[0])
	if err != nil || f.Error == "" || f.StatusCode != 0 {
		t.Errorf("lost response: %+v, %v", f, err)
	}
}

func TestCreateWaitsBeforeEveryRequest(t *testing.T) {
	if perMinute := time.Minute / requestGap; perMinute >= 60 {
		t.Errorf("gap allows %d requests per minute", perMinute)
	}
	const gap = 50 * time.Millisecond
	p := newProber(t, gap, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })
	start := time.Now()
	for range 3 {
		if _, err := p.create(context.Background(), methods[0]); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 3*gap {
		t.Errorf("3 requests took %s, want at least %s", took, 3*gap)
	}
}

func TestPick(t *testing.T) {
	if all, err := pick(nil); err != nil || len(all) != len(methods) {
		t.Errorf("no names: %v, %v", all, err)
	}
	if got, err := pick([]string{"va", "ovo"}); err != nil || len(got) != 2 || got[0].name != "va" {
		t.Errorf("two names: %v, %v", got, err)
	}
	if _, err := pick([]string{"gopay"}); err == nil {
		t.Error("unknown method accepted")
	}
}
