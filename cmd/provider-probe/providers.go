package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/shoelfikar/payment-shared/kit/config"
)

const amount = 10000

// call is one HTTP request before it is encoded.
type call struct {
	url     string
	headers map[string]string
	// user is sent as the basic auth user name, with an empty password.
	user string
	body map[string]any
}

// provider hosts are fixed to the sandbox. DOKU keys do not show whether they
// are live, so the host is what keeps this tool away from real money.
type provider struct {
	name    string
	hosts   []string
	methods []string
	// secrets returns the credentials in the order that build expects.
	secrets func() ([]string, error)
	build   func(hosts, secrets []string, method, reference string) call
	timeout time.Duration
}

var providers = []provider{
	{
		name:    "xendit",
		hosts:   []string{"https://api.xendit.co"},
		methods: []string{"qris", "va", "ovo", "dana", "shopeepay"},
		secrets: func() ([]string, error) {
			key, err := config.XenditSecretKey()
			return []string{key}, err
		},
		build:   xendit,
		timeout: 30 * time.Second,
	},
	{
		name:    "midtrans",
		hosts:   []string{"https://api.sandbox.midtrans.com", "https://app.sandbox.midtrans.com"},
		methods: []string{"qris", "va", "ovo", "dana", "shopeepay"},
		secrets: func() ([]string, error) {
			key := os.Getenv("MIDTRANS_SECRET_KEY")
			if !strings.HasPrefix(key, "SB-Mid-server-") {
				return nil, errors.New("MIDTRANS_SECRET_KEY is not a sandbox server key")
			}
			return []string{key}, nil
		},
		build:   midtrans,
		timeout: 30 * time.Second,
	},
	{
		// QRIS, VA, DANA and ShopeePay need SNAP credentials.
		name:    "doku",
		hosts:   []string{"https://api-sandbox.doku.com"},
		methods: []string{"ovo"},
		secrets: func() ([]string, error) {
			id, key := os.Getenv("DOKU_CLIENT_ID"), os.Getenv("DOKU_SECRET_KEY")
			if id == "" || key == "" {
				return nil, errors.New("DOKU_CLIENT_ID or DOKU_SECRET_KEY is empty")
			}
			return []string{id, key}, nil
		},
		build: doku,
		// The answer to an OVO payment waits up to 70 s for the customer.
		timeout: 90 * time.Second,
	},
}

func findProvider(name string) (provider, error) {
	for _, p := range providers {
		if p.name == name {
			return p, nil
		}
	}
	return provider{}, fmt.Errorf("unknown provider %q\n%s", name, usage)
}

// https://docs.xendit.co/apidocs/create-payment-request
func xendit(hosts, secrets []string, method, reference string) call {
	body := map[string]any{
		"reference_id":   reference,
		"type":           "PAY",
		"country":        "ID",
		"currency":       "IDR",
		"request_amount": amount,
	}
	returnURLs := map[string]any{
		"success_return_url": "https://example.com/success",
		"failure_return_url": "https://example.com/failure",
	}
	switch method {
	case "qris":
		body["channel_code"] = "QRIS"
	case "va":
		body["channel_code"] = "BCA_VIRTUAL_ACCOUNT"
		body["channel_properties"] = map[string]any{"display_name": "Payment Gateway"}
	case "ovo":
		body["channel_code"] = "OVO"
		body["channel_properties"] = map[string]any{"account_mobile_number": "+6281234567890"}
	case "dana":
		body["channel_code"] = "DANA"
		body["channel_properties"] = returnURLs
	case "shopeepay":
		body["channel_code"] = "SHOPEEPAY"
		body["channel_properties"] = returnURLs
	}
	return call{
		url:     hosts[0] + "/v3/payment_requests",
		headers: map[string]string{"api-version": "2024-11-11"},
		user:    secrets[0],
		body:    body,
	}
}

// https://docs.midtrans.com/reference/qris and the page of each other method
func midtrans(hosts, secrets []string, method, reference string) call {
	url := hosts[0] + "/v2/charge"
	body := map[string]any{
		"transaction_details": map[string]any{"order_id": reference, "gross_amount": amount},
	}
	switch method {
	case "qris":
		body["payment_type"] = "qris"
	case "va":
		body["payment_type"] = "bank_transfer"
		body["bank_transfer"] = map[string]any{"bank": "bca"}
	case "ovo":
		body["payment_type"] = "ovo"
		body["ovo"] = map[string]any{"payer_phone_number": "081234567890"}
	case "shopeepay":
		body["payment_type"] = "shopeepay"
		body["shopeepay"] = map[string]any{"callback_url": "https://example.com/return"}
	case "dana":
		// Core API has no DANA charge, only the Snap payment page has it.
		url = hosts[1] + "/snap/v1/transactions"
		body["enabled_payments"] = []string{"dana"}
	}
	return call{url: url, user: secrets[0], body: body}
}

// https://developers.doku.com/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment
func doku(hosts, secrets []string, _, reference string) call {
	const phone = "081211111111"
	id, key := secrets[0], secrets[1]
	sum := sha256.Sum256(fmt.Appendf(nil, "%d%s%s%s%s", amount, id, reference, phone, key))
	return call{
		url: hosts[0] + "/ovo-emoney/v1/payment",
		body: map[string]any{
			"client":   map[string]any{"id": id},
			"order":    map[string]any{"invoice_number": reference, "amount": amount},
			"ovo_info": map[string]any{"ovo_id": phone},
			"security": map[string]any{"check_sum": hex.EncodeToString(sum[:])},
		},
	}
}
