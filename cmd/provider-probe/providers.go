package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	// snap signs the request when it is set.
	snap *snap
	body map[string]any
}

// provider calls payment APIs only, never a provider's own checkout page. Its
// host is fixed to the sandbox. DOKU keys do not show whether they
// are live, so the host is what keeps this tool away from real money.
type provider struct {
	name    string
	host    string
	methods []string
	// secrets returns the credentials in the order that build expects.
	secrets func() ([]string, error)
	build   func(host string, secrets []string, method, reference string) call
	timeout time.Duration
	// status asks about one payment by the provider's own ID. pay simulates a
	// customer payment and is nil where the provider has no API for that.
	status func(host string, secrets []string, id string) call
	pay    func(host string, secrets []string, id string) call
	// cancel closes an unpaid payment. Its body is empty.
	cancel func(host string, secrets []string, id string) call
	// statusByReference is set when status also accepts our own reference.
	statusByReference bool
	// statusByExternalID is set when status wants the X-EXTERNAL-ID that we sent
	// instead of the ID of the provider.
	statusByExternalID bool
	// find lists the ways to look for a payment by our own reference. The first
	// one also shows unpaid payments.
	find []lookup
	// expireSoon makes a create request expire after about a minute.
	expireSoon func(body map[string]any)
	// fixedExpiry lists the methods that ignore expireSoon.
	fixedExpiry []string
	// notifyHeader sends the webhooks of one payment to another address. It is
	// empty where only the dashboard can set the address.
	notifyHeader string
	// webhookKey names the variable that holds the key for verify.
	webhookKey string
	verify     func(key string, headers map[string][]string, raw []byte) bool
	// refunds is nil where the sandbox cannot pay a method that has refunds.
	refunds *refundAPI
}

type lookup struct {
	name  string
	build func(host string, secrets []string, reference string) call
}

var xenditVersion = map[string]string{"api-version": "2024-11-11"}

var providers = []provider{
	{
		name:    "xendit",
		host:    "https://api.xendit.co",
		methods: []string{"qris", "va", "ovo", "dana", "shopeepay"},
		secrets: func() ([]string, error) {
			key, err := config.XenditSecretKey()
			return []string{key}, err
		},
		build:   xendit,
		timeout: 30 * time.Second,
		status: func(host string, secrets []string, id string) call {
			return call{url: host + "/v3/payment_requests/" + id, headers: xenditVersion, user: secrets[0]}
		},
		// https://docs.xendit.co/apidocs/simulate-payment-test-mode
		pay: func(host string, secrets []string, id string) call {
			return call{url: host + "/v3/payment_requests/" + id + "/simulate", headers: xenditVersion, user: secrets[0], body: map[string]any{"amount": amount}}
		},
		// https://docs.xendit.co/apidocs/cancel-payment-request
		cancel: func(host string, secrets []string, id string) call {
			return call{url: host + "/v3/payment_requests/" + id + "/cancel", headers: xenditVersion, user: secrets[0], body: map[string]any{}}
		},
		// v3 has no lookup by reference. The older list also returns v3 payments.
		find: []lookup{
			{"payment_requests", func(host string, secrets []string, reference string) call {
				return call{url: host + "/payment_requests?reference_id=" + reference, user: secrets[0]}
			}},
			{"transactions", func(host string, secrets []string, reference string) call {
				return call{url: host + "/transactions?reference_id=" + reference, user: secrets[0]}
			}},
		},
		expireSoon: func(body map[string]any) {
			properties, ok := body["channel_properties"].(map[string]any)
			if !ok {
				properties = map[string]any{}
				body["channel_properties"] = properties
			}
			properties["expires_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		},
		// https://docs.xendit.co/docs/ovo gives 15 minutes, and the other two
		// pages give 24 hours and 30 minutes.
		fixedExpiry: wallets,
		webhookKey:  "XENDIT_WEBHOOK_TOKEN",
		verify:      xenditWebhook,
		refunds:     &refundAPI{amount: 3000, excess: 5000, scenarios: refundScenarios, create: xenditRefund, list: xenditRefunds},
	},
	{
		name:    "midtrans",
		host:    "https://api.sandbox.midtrans.com",
		methods: []string{"qris", "va", "ovo", "dana", "shopeepay"},
		secrets: func() ([]string, error) {
			key := os.Getenv("MIDTRANS_SECRET_KEY")
			if !strings.HasPrefix(key, "SB-Mid-server-") {
				return nil, errors.New("MIDTRANS_SECRET_KEY is not a sandbox server key")
			}
			// Only DANA needs the BI-SNAP credentials.
			return []string{key, os.Getenv("MIDTRANS_BI_SNAP_CLIENT_ID"), os.Getenv("MIDTRANS_BI_SNAP_CLIENT_SECRET"), os.Getenv("MIDTRANS_BI_SNAP_PARTNER_ID")}, nil
		},
		build:   midtrans,
		timeout: 30 * time.Second,
		status: func(host string, secrets []string, id string) call {
			return call{url: host + "/v2/" + id + "/status", user: secrets[0]}
		},
		// https://docs.midtrans.com/reference/cancel-transaction
		cancel: func(host string, secrets []string, id string) call {
			return call{url: host + "/v2/" + id + "/cancel", user: secrets[0], body: map[string]any{}}
		},
		statusByReference: true,
		find: []lookup{{"status", func(host string, secrets []string, reference string) call {
			return call{url: host + "/v2/" + reference + "/status", user: secrets[0]}
		}}},
		expireSoon: func(body map[string]any) {
			body["custom_expiry"] = map[string]any{"expiry_duration": 1, "unit": "minute"}
		},
		notifyHeader: "X-Override-Notification",
		webhookKey:   "MIDTRANS_SIGNATURE_KEY",
		verify:       midtransWebhook,
	},
	{
		name:    "doku",
		host:    "https://api-sandbox.doku.com",
		methods: []string{"qris", "va", "ovo", "dana", "shopeepay"},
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
		status:  dokuStatus,
		// The reference finds one payment only. The X-EXTERNAL-ID finds each one,
		// until DOKU drops the duplicates of a wallet some minutes later.
		statusByReference:  true,
		statusByExternalID: true,
		find:               []lookup{{"orders/v1/status", dokuStatus}},
		expireSoon: func(body map[string]any) {
			body["expiredDate"] = time.Now().Add(time.Minute).In(jakarta).Format(snapTime)
		},
		fixedExpiry: wallets,
		webhookKey:  "DOKU_SECRET_KEY",
		verify:      dokuWebhook,
		refunds:     &refundAPI{amount: 500, excess: 9800, scenarios: dokuRefundScenarios, onePayment: true, create: dokuRefund, list: dokuRefunds},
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
func xendit(host string, secrets []string, method, reference string) call {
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
		url:     host + "/v3/payment_requests",
		headers: xenditVersion,
		user:    secrets[0],
		body:    body,
	}
}

// https://docs.midtrans.com/reference/qris and the page of each other method
func midtrans(host string, secrets []string, method, reference string) call {
	if method == "dana" {
		return midtransDana(secrets, reference)
	}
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
	}
	return call{url: host + "/v2/charge", user: secrets[0], body: body}
}

// Core API has no DANA charge, so DANA uses BI-SNAP on its own host.
// https://docs.midtrans.com/reference/direct-debit-api-gopay
func midtransDana(secrets []string, reference string) call {
	const host = "https://merchants.sbx.midtrans.com"
	return call{
		url: host + "/v1.0/debit/payment-host-to-host",
		snap: &snap{
			tokenURL:  host + "/v1.0/access-token/b2b",
			clientID:  secrets[1],
			secret:    secrets[2],
			partnerID: secrets[3],
			channelID: "12345", // any 5 digits
			keyFile:   ".secrets/midtrans_private.pem",
		},
		body: map[string]any{
			"partnerReferenceNo": reference,
			"chargeToken":        "",
			"merchantId":         secrets[3],
			"urlParams":          []any{map[string]any{"url": "https://example.com/return", "type": "PAY_RETURN", "isDeeplink": "N"}},
			"payOptionDetails": []any{map[string]any{
				"payMethod":   "DANA",
				"payOption":   "DANA",
				"transAmount": map[string]any{"value": fmt.Sprintf("%d.00", amount), "currency": "IDR"},
			}},
		},
	}
}

var dokuWallets = map[string]string{"dana": "EMONEY_DANA_SNAP", "shopeepay": "EMONEY_SHOPEE_PAY_SNAP"}

func dokuSnap(host string, secrets []string) *snap {
	return &snap{
		tokenURL:  host + "/authorization/v1/access-token/b2b",
		clientID:  secrets[0],
		secret:    secrets[1],
		partnerID: secrets[0],
		channelID: "H2H",
		keyFile:   ".secrets/doku_private.pem",
	}
}

// OVO is the only method here that does not use SNAP.
func doku(host string, secrets []string, method, reference string) call {
	if method == "ovo" {
		return dokuOVO(host, secrets, reference)
	}
	total := map[string]any{"value": fmt.Sprintf("%d.00", amount), "currency": "IDR"}
	c := call{snap: dokuSnap(host, secrets)}
	// https://developers.doku.com/accept-payments/direct-api/snap/integration-guide/e-wallet
	// The page shows urlParam as an object, but the sandbox only accepts a list.
	// It also calls orderTitle optional, but the sandbox requires it for DANA.
	wallet := func() {
		c.url = host + "/direct-debit/core/v1/debit/payment-host-to-host"
		c.body = map[string]any{
			"partnerReferenceNo": reference,
			"pointOfInitiation":  "mweb",
			"urlParam":           []any{map[string]any{"url": "https://example.com/return", "type": "PAY_RETURN", "isDeepLink": "N"}},
			"amount":             total,
			"additionalInfo":     map[string]any{"channel": dokuWallets[method], "orderTitle": "Test order"},
		}
	}
	switch method {
	case "qris":
		// https://developers.doku.com/accept-payments/direct-api/snap/integration-guide/qris
		c.url = host + "/snap-adapter/b2b/v1.0/qr/qr-mpm-generate"
		c.body = map[string]any{
			"partnerReferenceNo": reference,
			"amount":             total,
			"merchantId":         os.Getenv("DOKU_QRIS_MERCHANT_ID"),
			"terminalId":         os.Getenv("DOKU_QRIS_TERMINAL_ID"),
			"additionalInfo":     map[string]any{"postalCode": "12190", "feeType": "1"},
		}
	case "va":
		// https://developers.doku.com/accept-payments/direct-api/snap/integration-guide/virtual-account/bca-virtual-account
		// DOKU's shared BCA prefix is 19008, padded to 8 characters. DOKU makes
		// the rest of the number after the leading 9.
		c.url = host + "/virtual-accounts/bi-snap-va/v1.1/transfer-va/create-va"
		c.body = map[string]any{
			"partnerServiceId":      "   19008",
			"customerNo":            "9",
			"virtualAccountNo":      "   190089",
			"virtualAccountName":    "Payment Gateway",
			"trxId":                 reference,
			"totalAmount":           total,
			"virtualAccountTrxType": "C",
			"expiredDate":           time.Now().Add(24 * time.Hour).In(jakarta).Format(snapTime),
			"additionalInfo":        map[string]any{"channel": "VIRTUAL_ACCOUNT_BCA"},
		}
	case "dana", "shopeepay":
		wallet()
	}
	return c
}

// dokuStatus takes our reference or an X-EXTERNAL-ID. The SNAP status API is
// not used, because it cannot find a VA whose number we never received.
// https://developers.doku.com/get-started-with-doku-api/check-status-api/non-snap
func dokuStatus(host string, secrets []string, id string) call {
	path, request, at := "/orders/v1/status/"+id, rand.Text(), time.Now().UTC().Format(time.RFC3339)
	mac := hmac.New(sha256.New, []byte(secrets[1]))
	fmt.Fprintf(mac, "Client-Id:%s\nRequest-Id:%s\nRequest-Timestamp:%s\nRequest-Target:%s", secrets[0], request, at, path)
	return call{url: host + path, headers: map[string]string{
		"Client-Id":         secrets[0],
		"Request-Id":        request,
		"Request-Timestamp": at,
		"Signature":         "HMACSHA256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	}}
}

// https://developers.doku.com/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment
func dokuOVO(host string, secrets []string, reference string) call {
	const phone = "081211111111"
	id, key := secrets[0], secrets[1]
	sum := sha256.Sum256(fmt.Appendf(nil, "%d%s%s%s%s", amount, id, reference, phone, key))
	return call{
		url: host + "/ovo-emoney/v1/payment",
		body: map[string]any{
			"client":   map[string]any{"id": id},
			"order":    map[string]any{"invoice_number": reference, "amount": amount},
			"ovo_info": map[string]any{"ovo_id": phone},
			"security": map[string]any{"check_sum": hex.EncodeToString(sum[:])},
		},
	}
}
