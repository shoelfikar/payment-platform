package main

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Nothing in a real client ID shows that it is for the sandbox.
const fakeClient = "SIMULATOR-"

const bca, qris = "VIRTUAL_ACCOUNT_BCA", "QRIS"

// When DOKU sends a webhook again, counted from the first time.
// https://docs.doku.com/developers/get-started-with-doku-api/notification/retry-notification.md
var dokuResends = []time.Duration{30 * time.Minute, 6 * time.Hour, 12 * time.Hour}

// dokuPayment is every payment except one by OVO.
type dokuPayment struct {
	channel, reference string
	// externalID is the X-EXTERNAL-ID of the create. DOKU uses it as the ID of a
	// payment, and has id as another one.
	externalID, id string
	amount         int64
	created        time.Time
	expires        time.Time
	settled        time.Time
	status         string // PENDING, SUCCESS, EXPIRED or FAILED

	// Only for a virtual account.
	name, customerNo, inquiry, bankNo string
	config                            bool

	// Only for a wallet. The service tells what last changed the payment, and
	// response is what the wallet answered then.
	title, service, response string
	refunds                  []dokuRefund
}

type dokuRefund struct {
	id, reference string
	amount        int64
	created       time.Time
}

type doku struct {
	*snap
	// own signs the requests for a token that come before a webhook.
	own *rsa.PrivateKey
	// merchantID and terminalID are for QRIS.
	merchantID, terminalID string
	// With 0, nobody pays.
	payAfter time.Duration
	// Without an address, there are no webhooks.
	webhookURL string
	client     *http.Client
	faults     *faults

	mu          sync.Mutex
	byReference map[string]*dokuPayment
	byID        map[string]*dokuPayment
	ovo         map[string]*ovoPayment
	// used has every X-EXTERNAL-ID.
	used map[string]bool
}

func newDoku(env func(string) string) (*doku, error) {
	d := &doku{
		merchantID: env("DOKU_QRIS_MERCHANT_ID"), terminalID: env("DOKU_QRIS_TERMINAL_ID"), webhookURL: env("DOKU_WEBHOOK_URL"),
		client:      &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		byReference: map[string]*dokuPayment{}, byID: map[string]*dokuPayment{}, ovo: map[string]*ovoPayment{}, used: map[string]bool{},
		faults: &faults{},
	}
	id := env("DOKU_CLIENT_ID")
	// With real credentials, payments of the real stack could end up here.
	if !strings.HasPrefix(id, fakeClient) {
		return nil, errors.New("DOKU_CLIENT_ID must start with " + fakeClient)
	}
	var err error
	if d.snap, err = newSnap(id, env("DOKU_SECRET_KEY"), id, env("DOKU_MERCHANT_PUBLIC_KEY")); err != nil {
		return nil, fmt.Errorf("DOKU: %w", err)
	}
	d.snap.doku = true
	if d.webhookURL == "" {
		return d, nil
	}
	der, err := base64.StdEncoding.DecodeString(env("DOKU_WEBHOOK_PRIVATE_KEY"))
	if err != nil {
		return nil, fmt.Errorf("DOKU_WEBHOOK_PRIVATE_KEY: %w", err)
	}
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("DOKU_WEBHOOK_PRIVATE_KEY: %w", err)
	}
	own, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("DOKU_WEBHOOK_PRIVATE_KEY is not RSA")
	}
	d.own = own
	return d, nil
}

func (d *doku) routes() http.Handler {
	on := func(request string, h http.HandlerFunc) http.HandlerFunc { return d.faults.wrap("doku", request, h) }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorization/v1/access-token/b2b", on("token", d.token))
	mux.HandleFunc("POST /virtual-accounts/bi-snap-va/v1.1/transfer-va/create-va", on("create", d.createVA))
	mux.HandleFunc("POST /direct-debit/core/v1/debit/payment-host-to-host", on("create", d.createWallet))
	mux.HandleFunc("POST /direct-debit/core/v1/debit/refund", on("refund", d.refund))
	mux.HandleFunc("POST /orders/v1.0/debit/status", on("find", d.debitStatus))
	mux.HandleFunc("GET /orders/v1/status/{id}", on("find", d.order))
	mux.HandleFunc("POST /ovo-emoney/v1/payment", on("create", d.payOVO))
	mux.HandleFunc("POST /snap-adapter/b2b/v1.0/qr/qr-mpm-generate", on("create", d.createQRIS))
	mux.HandleFunc("POST /snap-adapter/b2b/v1.0/qr/qr-mpm-query", on("find", d.statusQRIS))
	return mux
}

// open also refuses an X-EXTERNAL-ID that was used before, even for a request
// that DOKU refused. The docs want another one for each request of a day. Here
// it is for good and for all paths, but only the same path is recorded.
func (d *doku) open(w http.ResponseWriter, r *http.Request, service string, in any) bool {
	key := r.Header.Get("X-EXTERNAL-ID")
	d.mu.Lock()
	used := d.used[key]
	d.used[key] = true
	d.mu.Unlock()
	if used {
		snapAnswer(w, "409"+service+"00", "Conflict", nil)
		return false
	}
	return d.snap.open(w, r, service, in)
}

// amountOf returns 0 for an amount that is not in whole rupiah.
func amountOf(m money) int64 {
	whole, ok := strings.CutSuffix(m.Value, ".00")
	amount, err := strconv.ParseInt(whole, 10, 64)
	if !ok || err != nil || m.Currency != "IDR" {
		return 0
	}
	return amount
}

func utc(t time.Time) string     { return t.UTC().Format(time.RFC3339) }
func compact(t time.Time) string { return t.In(jakarta).Format("20060102150405") }

// createVA makes a virtual account at BCA.
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/virtual-account/bca-virtual-account.md
func (d *doku) createVA(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Service   string `json:"partnerServiceId"`
		Customer  string `json:"customerNo"`
		Number    string `json:"virtualAccountNo"`
		Name      string `json:"virtualAccountName"`
		Reference string `json:"trxId"`
		Amount    money  `json:"totalAmount"`
		Type      string `json:"virtualAccountTrxType"`
		Expires   string `json:"expiredDate"`
		Info      struct {
			Channel string `json:"channel"`
			Config  *struct {
				Reusable bool `json:"reusableStatus"`
			} `json:"virtualAccountConfig"`
		} `json:"additionalInfo"`
	}
	if !d.open(w, r, "27", &in) {
		return
	}
	p := &dokuPayment{
		channel: bca, reference: in.Reference, externalID: r.Header.Get("X-EXTERNAL-ID"), amount: amountOf(in.Amount),
		name: in.Name, customerNo: in.Customer + digits(10), config: in.Info.Config != nil,
	}
	expires, err := time.Parse(time.RFC3339, in.Expires)
	wrong := ""
	switch {
	// Only the message for expiredDate is recorded. We share this prefix with
	// other merchants, and DOKU makes the rest of the number.
	case in.Service != "   19008" || in.Customer != "9" || in.Number != in.Service+in.Customer:
		wrong = "virtualAccountNo"
	case p.reference == "" || len(p.reference) > 64:
		wrong = "trxId"
	case p.name == "":
		wrong = "virtualAccountName"
	case p.amount <= 0:
		wrong = "totalAmount"
	case in.Type != "C" || in.Info.Config != nil && in.Info.Config.Reusable:
		wrong = "virtualAccountTrxType" // the simulator only has accounts for one amount and one payment
	case in.Info.Channel != bca:
		wrong = "additionalInfo.channel"
	case err != nil || !expires.After(time.Now()):
		wrong = "expiredDate"
	}
	if wrong != "" {
		snapAnswer(w, "4002701", "Invalid Field Format {"+wrong+"}", nil)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byReference[p.reference] != nil {
		snapAnswer(w, "4042718", "Inconsistent Request", nil)
		return
	}
	d.begin(p, expires)
	howTo := strings.TrimSpace(p.number()) + "/" + digits(40)
	snapAnswer(w, "2002700", "Successful", map[string]any{"virtualAccountData": map[string]any{
		"partnerServiceId": in.Service, "customerNo": p.customerNo, "virtualAccountNo": p.number(), "virtualAccountName": p.name,
		"trxId": p.reference, "totalAmount": in.Amount, "virtualAccountTrxType": in.Type, "expiredDate": snapTime(p.expires),
		"additionalInfo": map[string]any{"howToPayApi": "https://bank.invalid/pay-instruction/bca/" + howTo, "howToPayPage": "https://bank.invalid/how-to-pay-v2/virtual-account/bca/" + howTo},
	}})
}

// number starts with three spaces, because SNAP wants eight characters for 19008.
func (p *dokuPayment) number() string { return "   19008" + p.customerNo }

// begin keeps a new payment and starts its clock. The caller has the lock.
func (d *doku) begin(p *dokuPayment, expires time.Time) {
	p.status, p.created, p.expires = "PENDING", time.Now(), expires
	p.id = rand.Text()
	d.byReference[p.reference], d.byID[p.externalID] = p, p
	if d.payAfter > 0 && d.payAfter < time.Until(expires) {
		time.AfterFunc(d.payAfter, func() { d.pay(p) })
		return
	}
	// A virtual account ends by itself. DOKU asks a wallet about its unpaid
	// payments right after a quarter of an hour.
	if wallets[p.channel] != nil {
		expires = expires.Truncate(15 * time.Minute).Add(15 * time.Minute)
	}
	time.AfterFunc(time.Until(expires), func() { d.expire(p) })
}

func (d *doku) pay(p *dokuPayment) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p.status, p.service, p.settled = "SUCCESS", "56", time.Now()
	switch p.channel {
	case bca:
		p.inquiry, p.bankNo = "VA001"+rand.Text(), digits(15)
		d.notify(map[string]any{
			"partnerServiceId": "   19008", "customerNo": p.customerNo, "virtualAccountNo": p.number(), "virtualAccountName": p.name,
			"trxId": p.reference, "paymentRequestId": p.externalID, "paidAmount": money{rupiah(p.amount), "IDR"}, "totalAmount": money{rupiah(p.amount), "IDR"},
			"trxDateTime": snapTime(p.settled), "additionalInfo": map[string]any{"channel": bca},
		})
	case qris: // see qris.go
	default:
		d.notify(p.webhook())
	}
}

func (d *doku) expire(p *dokuPayment) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch p.channel {
	case bca:
		p.status = "EXPIRED"
	case qris:
		p.status = "FAILED"
	default:
		p.service, p.status = "55", "FAILED"
		// The sandbox calls an unpaid payment by DANA a success (E96).
		if p.channel == dana {
			p.status, p.response = "SUCCESS", "2005500"
		}
		d.notify(p.webhook())
	}
}

// order finds a payment by our reference or by its ID. SNAP has a search of its
// own.
// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/non-snap.md
func (d *doku) order(w http.ResponseWriter, r *http.Request) {
	h := r.Header
	if h.Get("Client-Id") != d.clientID || !hmac.Equal([]byte(h.Get("Signature")), []byte(d.signature(h.Get("Request-Id"), h.Get("Request-Timestamp"), r.URL.EscapedPath()))) {
		answer(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "invalid_signature", "message": "Invalid Header Signature", "type": "invalid_request_error"}})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	id := r.PathValue("id")
	p := d.byReference[id]
	if p == nil {
		p = d.byID[id]
	}
	o := d.ovo[id]
	switch {
	// A payment by OVO is unknown until the customer did something.
	case o != nil && !o.at.IsZero():
		answer(w, http.StatusOK, o.order())
	// The docs do not list QRIS for this search.
	case p == nil || p.channel == qris:
		answer(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "data_not_found", "type": "not_found", "message": "Invoice Number or Req ID not found"}})
	case p.channel == bca:
		answer(w, http.StatusOK, p.orderVA())
	default:
		answer(w, http.StatusOK, p.orderWallet())
	}
}

// signature is that of a request without a body.
// https://docs.doku.com/developers/get-started-with-doku-api/signature-component/non-snap/signature-from-api-get-method.md
func (d *doku) signature(requestID, timestamp, path string) string {
	mac := hmac.New(sha256.New, []byte(d.secret))
	io.WriteString(mac, strings.Join([]string{"Client-Id:" + d.clientID, "Request-Id:" + requestID, "Request-Timestamp:" + timestamp, "Request-Target:" + path}, "\n"))
	return "HMACSHA256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (p *dokuPayment) orderVA() map[string]any {
	info := map[string]any{"virtual_account_number": strings.TrimSpace(p.number()), "created_date": compact(p.created), "expired_date": compact(p.expires), "reusable_status": false}
	more := map[string]any{"channel": bca}
	if p.config {
		more["virtual_account_config"] = map[string]any{"reusable_status": false}
	}
	out := map[string]any{
		"order":       map[string]any{"invoice_number": p.reference, "amount": p.amount},
		"transaction": map[string]any{"status": p.status, "original_request_id": p.externalID},
		"service":     map[string]any{"id": "VIRTUAL_ACCOUNT"},
		"acquirer":    map[string]any{"id": "BCA", "name": "Bank Central Asia"}, "channel": map[string]any{"id": bca},
		"virtual_account_info": info, "additional_info": more,
	}
	if p.settled.IsZero() {
		return out
	}
	out["order"] = map[string]any{"invoice_number": p.reference, "amount": p.amount, "currency": "IDR"}
	out["transaction"] = map[string]any{"status": p.status, "type": "PAYMENT", "date": utc(p.settled), "original_request_id": p.externalID}
	info["expired_date"] = nil
	out["virtual_account_inquiry"] = map[string]any{
		"status": "USED", "date": compact(p.settled), "systrace_number": p.inquiry, "reference_number": p.reference,
		"channel_code": "2", "channel_name": "ATM", "inquiry_request_id": p.inquiry,
	}
	out["virtual_account_payment"] = map[string]any{
		"identifier":   []any{named("REQUEST_ID", p.inquiry), named("REFERENCE", p.bankNo), named("customerNo", p.customerNo)},
		"channel_name": "ATM", "reference_number": p.bankNo, "systrace_number": p.inquiry, "date": compact(p.settled), "status": "SUCCESS", "payment_request_id": p.inquiry,
	}
	more["reference"] = []any{named("reference", p.bankNo)}
	more["transaction_setting"] = map[string]any{
		"settings": map[string]any{"partner_service_id": "19008", "bin_bank": "19008"}, "api_format": "SNAP", "source_payment": "NOTIFY", "source": "H2H", "api_version": "1.1",
	}
	return out
}

func named(name string, value any) map[string]any {
	return map[string]any{"name": name, "value": value}
}

// notify sends a webhook. Each attempt first asks the merchant for a token.
// https://docs.doku.com/developers/get-started-with-doku-api/notification/http-notification-sample-for-snap.md
func (d *doku) notify(v map[string]any) {
	if d.webhookURL == "" {
		return
	}
	body, _ := json.Marshal(v)
	start := time.Now()
	deliver := func() {
		for i := 0; ; i++ {
			err := d.send(body)
			if err == nil {
				return
			}
			if i == len(dokuResends) {
				log.Println("gave up on a webhook of DOKU:", err)
				return
			}
			time.Sleep(time.Until(start.Add(dokuResends[i])))
		}
	}
	for range d.faults.webhooks("doku") {
		go deliver()
	}
}

func (d *doku) send(body []byte) error {
	at := snapTime(time.Now())
	sum := sha256.Sum256([]byte(d.clientID + "|" + at))
	signature, err := rsa.SignPKCS1v15(nil, d.own, crypto.SHA256, sum[:])
	if err != nil {
		return err
	}
	var got struct {
		Token string `json:"accessToken"`
	}
	raw, err := d.post(d.webhookURL+"/token", []byte(`{"grantType":"client_credentials"}`), map[string]string{
		"X-CLIENT-KEY": d.clientID, "X-TIMESTAMP": at, "X-SIGNATURE": base64.StdEncoding.EncodeToString(signature),
	})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.Token == "" {
		return errors.New("the merchant gave no token")
	}
	u, err := http.NewRequest(http.MethodPost, d.webhookURL, nil)
	if err != nil {
		return err
	}
	_, err = d.post(d.webhookURL, body, map[string]string{
		"Authorization": "Bearer " + got.Token, "X-TIMESTAMP": at, "X-SIGNATURE": d.symmetric(u.URL.EscapedPath(), got.Token, hexSum(body), at),
		"X-PARTNER-ID": d.clientID, "X-EXTERNAL-ID": digits(19), "CHANNEL-ID": "H2H",
	})
	return err
}

func (d *doku) post(url string, body []byte, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err == nil && res.StatusCode/100 != 2 {
		err = fmt.Errorf("%s answered HTTP %d", req.URL.Path, res.StatusCode)
	}
	return raw, err
}
