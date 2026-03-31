package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) (string, *http.Client) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL, srv.Client()
}

func TestFixtureHidesSecrets(t *testing.T) {
	url, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if user, _, _ := r.BasicAuth(); user != "key-1" || r.Header.Get("api-version") != "v" {
			t.Errorf("unexpected headers: %v", r.Header)
		}
		w.Header().Set("Rate-Limit-Remaining", "59")
		w.Header().Set("Set-Cookie", "session=private")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"business_id": "acct-1", "nested": {"merchant_id":"acct-1"}, "echo": "key-1", "display_name": "Jane \"JJ\" Doe", "account_name": "Doe", "payer_name": "Doe", "description": "Doe",
			"value": "https://pay.test/?token=tok-1", "token": "tok-1", "transaction_id": "tx-1", "qr_string": "qr-1", "url": "https://pay.test/v2/qris/tx-1/qr-code", "status": "PENDING"}`))
	})
	f, err := send(context.Background(), client, call{
		url:     url,
		headers: map[string]string{"api-version": "v"},
		user:    "key-1",
		body:    map[string]any{"client": "id-1", "check_sum": "sum-1", "order": "ref-1"},
	}, []string{"key-1", "", "id-1"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "new", "f.json")
	if err := save(path, f); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"key-1", "id-1", "sum-1", "acct-1", "Doe", "tok-1", "tx-1", "qr-1", "private", "Authorization"} {
		if strings.Contains(string(saved), secret) {
			t.Errorf("fixture contains %q", secret)
		}
	}
	for _, want := range []string{`"status_code": 201`, `"Rate-Limit-Remaining": "59"`, "PENDING", "ref-1"} {
		if !strings.Contains(string(saved), want) {
			t.Errorf("fixture misses %q", want)
		}
	}
}

func TestSendRecordsFailures(t *testing.T) {
	url, client := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("<html>bad gateway</html>"))
	})
	f, err := send(context.Background(), client, call{url: url}, nil, 0)
	if err != nil || f.StatusCode != http.StatusBadGateway || !json.Valid(f.Response) || created(f) {
		t.Errorf("non-JSON answer: %+v, %v", f, err)
	}

	url, client = serve(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	f, err = send(context.Background(), client, call{url: url}, nil, 0)
	if err != nil || f.Error == "" || f.StatusCode != 0 || created(f) {
		t.Errorf("lost response: %+v, %v", f, err)
	}
}

func TestCreatedReadsResultInBody(t *testing.T) {
	for body, want := range map[string]bool{
		`{"status_code":"201"}`:                true,
		`{"status_code":"402"}`:                false,
		`{"token":"x"}`:                        true,
		`{"ovo_payment":{"status":"SUCCESS"}}`: true,
		`{"ovo_payment":{"status":"FAILED"}}`:  false,
	} {
		if got := created(fixture{StatusCode: 200, Response: json.RawMessage(body)}); got != want {
			t.Errorf("created(%s) = %v", body, got)
		}
	}
}

func TestSendWaitsBeforeEveryRequest(t *testing.T) {
	if perMinute := time.Minute / requestGap; perMinute > 50 {
		t.Errorf("gap allows %d requests per minute", perMinute)
	}
	const gap = 50 * time.Millisecond
	url, client := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })
	start := time.Now()
	for range 3 {
		if _, err := send(context.Background(), client, call{url: url}, nil, gap); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 3*gap {
		t.Errorf("3 requests took %s, want at least %s", took, 3*gap)
	}
}

func TestProvidersUseSandboxHosts(t *testing.T) {
	want := map[string]bool{
		"https://api.xendit.co":              true, // the key prefix selects test mode
		"https://api.sandbox.midtrans.com":   true,
		"https://merchants.sbx.midtrans.com": true,
		"https://api-sandbox.doku.com":       true,
	}
	for _, p := range providers {
		for _, m := range p.methods {
			c := p.build(p.host, []string{"a", "b", "c", "d"}, m, "ref-1")
			host := strings.Join(strings.SplitN(c.url, "/", 4)[:3], "/")
			if !want[host] {
				t.Errorf("%s %s calls %s", p.name, m, host)
			}
			body, err := json.Marshal(c.body)
			if err != nil || !strings.Contains(string(body), "ref-1") {
				t.Errorf("%s %s has no reference: %s, %v", p.name, m, body, err)
			}
		}
	}
}

func TestLiveKeysAreRejected(t *testing.T) {
	t.Setenv("XENDIT_SECRET_KEY", "xnd_production_x")
	t.Setenv("MIDTRANS_SECRET_KEY", "Mid-server-x")
	t.Setenv("DOKU_CLIENT_ID", "")
	for _, p := range providers {
		if _, err := p.secrets(); err == nil {
			t.Errorf("%s accepted a bad key", p.name)
		}
	}
}

// The expected value was made with: printf '%s' <the parts in order> | shasum -a 256
func TestDokuCheckSum(t *testing.T) {
	c := doku("", []string{"MCH-1", "SK-1"}, "ovo", "INV-1")
	got := c.body["security"].(map[string]any)["check_sum"]
	if want := "deb447b61dbfee7440556fe85cd9baf6a48d84e8ea019d30d2c54d3d11cf5315"; got != want {
		t.Errorf("check_sum = %v, want %s", got, want)
	}
}

func TestDokuSnapMethods(t *testing.T) {
	for method, field := range map[string]string{"qris": "partnerReferenceNo", "va": "trxId", "dana": "partnerReferenceNo", "shopeepay": "partnerReferenceNo"} {
		c := doku("", []string{"BRN-1", "SK-1"}, method, "INV-1")
		if c.snap == nil || c.snap.partnerID != "BRN-1" || c.snap.channelID != "H2H" || c.body[field] != "INV-1" {
			t.Errorf("%s: snap = %v, %s = %v", method, c.snap, field, c.body[field])
		}
	}
	if doku("", []string{"BRN-1", "SK-1"}, "ovo", "INV-1").snap != nil {
		t.Error("OVO must not use SNAP")
	}
}

func TestSaveKeepsOlderResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xendit", "create-va.json")
	for _, result := range []string{"old", "new"} {
		if err := save(path, result); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := os.ReadFile(path)
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "create-va*.json"))
	if err != nil || string(kept) != "\"old\"\n" || len(files) != 2 {
		t.Errorf("kept %s, %q, %v", kept, files, err)
	}
}

func TestAskWantsAnAnswer(t *testing.T) {
	for _, tt := range []struct {
		code int
		body string
		ok   bool
	}{
		{200, `{"data":[]}`, true},
		{404, `{"error_code":"DATA_NOT_FOUND"}`, true},
		{200, `{"status_code":"404"}`, true},
		{200, `{"status_code":"407"}`, true}, // an expired Midtrans payment
		{200, `{"status_code":"500"}`, false},
		{400, `{}`, false},
		{401, `{}`, false},
		{403, `{}`, false},
		{429, `{}`, false},
		{502, `<html>`, false},
	} {
		url, client := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.code)
			io.WriteString(w, tt.body)
		})
		if _, err := ask(context.Background(), client, call{url: url}, nil, 0); (err == nil) != tt.ok {
			t.Errorf("HTTP %d %s: %v", tt.code, tt.body, err)
		}
	}
	if _, err := ask(context.Background(), http.DefaultClient, call{url: "http://127.0.0.1:1"}, nil, 0); err == nil {
		t.Error("a refused connection is no answer")
	}
}
