// Command xendit-probe calls the Xendit sandbox directly and saves what it
// answers. It is experiment code and shares nothing with the adapter.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shoelfikar/payment-shared/kit/config"
)

const (
	apiURL     = "https://api.xendit.co"
	apiVersion = "2024-11-11"
	fixtureDir = "experiments/fixtures/xendit"
	usage      = "usage: xendit-probe create [qris|va|ovo|dana|shopeepay]..."

	// Test mode allows 60 requests per minute per endpoint. 1.2 s gives 50.
	requestGap = 1200 * time.Millisecond
)

type method struct {
	name       string
	channel    string
	properties map[string]any
}

var returnURLs = map[string]any{
	"success_return_url": "https://example.com/success",
	"failure_return_url": "https://example.com/failure",
}

var methods = []method{
	{"qris", "QRIS", nil},
	{"va", "BCA_VIRTUAL_ACCOUNT", map[string]any{"display_name": "Payment Gateway"}},
	{"ovo", "OVO", map[string]any{"account_mobile_number": "+6281234567890"}},
	{"dana", "DANA", returnURLs},
	{"shopeepay", "SHOPEEPAY", returnURLs},
}

// fixture is published, so it must not hold the key or account details.
type fixture struct {
	SentAt     time.Time         `json:"sent_at"`
	DurationMS int64             `json:"duration_ms"`
	Request    map[string]any    `json:"request"`
	Error      string            `json:"error,omitempty"`
	StatusCode int               `json:"status_code,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Response   json.RawMessage   `json:"response,omitempty"`
}

type prober struct {
	url    string
	key    string
	gap    time.Duration
	client *http.Client
}

// Xendit answers a VA request with a display_name other than the one we sent.
// It may be the account holder's name, so it is hidden too.
var (
	accountFields  = regexp.MustCompile(`("(?:business_id|display_name)"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	checkoutTokens = regexp.MustCompile(`([?&]token=)[^"&\\]+`)
)

func (p prober) create(ctx context.Context, m method) (fixture, error) {
	body := map[string]any{
		"reference_id":   "f1-create-" + m.name + "-" + rand.Text(),
		"type":           "PAY",
		"country":        "ID",
		"currency":       "IDR",
		"request_amount": 10000,
		"channel_code":   m.channel,
	}
	if m.properties != nil {
		body["channel_properties"] = m.properties
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return fixture{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+"/v3/payment_requests", bytes.NewReader(payload))
	if err != nil {
		return fixture{}, err
	}
	req.SetBasicAuth(p.key, "")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api-version", apiVersion)

	// Waiting before the first request too keeps repeated runs under the limit.
	time.Sleep(p.gap)
	f := fixture{SentAt: time.Now().UTC(), Request: body}
	res, err := p.client.Do(req)
	if err != nil {
		f.DurationMS = time.Since(f.SentAt).Milliseconds()
		f.Error = err.Error()
		return f, nil
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	f.DurationMS = time.Since(f.SentAt).Milliseconds()
	if err != nil {
		f.Error = err.Error()
	}
	f.StatusCode = res.StatusCode
	f.Headers = map[string]string{}
	for _, h := range []string{"Request-Id", "Rate-Limit-Limit", "Rate-Limit-Remaining", "Rate-Limit-Reset"} {
		if v := res.Header.Get(h); v != "" {
			f.Headers[h] = v
		}
	}
	raw = bytes.ReplaceAll(raw, []byte(p.key), []byte("[REDACTED]"))
	raw = accountFields.ReplaceAll(raw, []byte(`$1"[REDACTED]"`))
	raw = checkoutTokens.ReplaceAll(raw, []byte(`$1[REDACTED]`))
	if !json.Valid(raw) {
		if raw, err = json.Marshal(string(raw)); err != nil {
			return f, err
		}
	}
	f.Response = raw
	return f, nil
}

func save(dir, name string, f fixture) error {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name+".json"), out.Bytes(), 0o644)
}

func pick(names []string) ([]method, error) {
	if len(names) == 0 {
		return methods, nil
	}
	var picked []method
next:
	for _, n := range names {
		for _, m := range methods {
			if m.name == n {
				picked = append(picked, m)
				continue next
			}
		}
		return nil, fmt.Errorf("unknown method %q\n%s", n, usage)
	}
	return picked, nil
}

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 || os.Args[1] != "create" {
		log.Fatal(usage)
	}
	picked, err := pick(os.Args[2:])
	if err != nil {
		log.Fatal(err)
	}
	p := prober{apiURL, config.MustXenditSecretKey(), requestGap, &http.Client{Timeout: 30 * time.Second}}

	failed := false
	for _, m := range picked {
		f, err := p.create(context.Background(), m)
		if err != nil {
			log.Fatal(err)
		}
		if err := save(fixtureDir, "create-"+m.name, f); err != nil {
			log.Fatal(err)
		}
		var r struct {
			ID      string `json:"payment_request_id"`
			Status  string `json:"status"`
			Code    string `json:"error_code"`
			Message string `json:"message"`
		}
		// A body that is not an object is saved as is, so there is nothing to show.
		_ = json.Unmarshal(f.Response, &r)
		fmt.Println(strings.Join(strings.Fields(fmt.Sprintf("%s %d %s %s %s %s %s", m.name, f.StatusCode, r.ID, r.Status, r.Code, r.Message, f.Error)), " "))
		failed = failed || f.StatusCode != http.StatusCreated || f.Error != ""
	}
	if failed {
		os.Exit(1)
	}
}
