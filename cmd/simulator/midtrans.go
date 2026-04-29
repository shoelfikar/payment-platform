package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/big"
	mathrand "math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
	"uuid"
)

// jakarta is the time zone of every time at Midtrans.
var jakarta = time.FixedZone("WIB", 7*60*60)

// provider-service only takes a key that starts like one of the sandbox.
const fakeKey = "SB-Mid-server-simulator"

// The most that Midtrans waits before it sends a webhook again. It picks a
// random time up to that.
// https://docs.midtrans.com/docs/https-notification-webhooks
var resendAfter = []time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 90 * time.Minute, 210 * time.Minute}

type payment struct {
	id, orderID, method, status string
	amount                      int64
	created, expires, settled   time.Time
	// Only one of these is set, except for QRIS, which has none.
	vaNumber, phone, link string
	refunds               []refund
}

type refund struct {
	id      int
	key     string
	amount  int64
	reason  string
	created time.Time
}

type midtrans struct {
	serverKey, signatureKey string
	// With 0, nobody pays.
	payAfter time.Duration
	// Without an address, there are no webhooks.
	webhookURL string
	client     *http.Client
	// snap is nil without credentials. Only DANA needs it.
	snap   *snap
	faults *faults

	mu      sync.Mutex
	byID    map[string]*payment
	byOrder map[string]*payment
	// byExternalID only has payments by DANA.
	byExternalID map[string]*payment
	// answers has what a create answered, by its Idempotency-Key.
	answers map[string][]byte
	// busy has the keys of the creates that are not answered yet.
	busy    map[string]bool
	refunds int
}

func newMidtrans(env func(string) string) (*midtrans, error) {
	m := &midtrans{
		serverKey: env("MIDTRANS_SECRET_KEY"), signatureKey: env("MIDTRANS_SIGNATURE_KEY"), webhookURL: env("MIDTRANS_WEBHOOK_URL"),
		// Midtrans does not follow 301, 302 and 303, and we have no use for 307.
		client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		byID:   map[string]*payment{}, byOrder: map[string]*payment{}, byExternalID: map[string]*payment{}, answers: map[string][]byte{}, busy: map[string]bool{},
		faults: &faults{},
	}
	// With a real key, payments of the real stack could end up here.
	if !strings.HasPrefix(m.serverKey, fakeKey) {
		return nil, errors.New("MIDTRANS_SECRET_KEY must start with " + fakeKey)
	}
	if m.signatureKey == "" {
		return nil, errors.New("MIDTRANS_SIGNATURE_KEY must be set")
	}
	var err error
	m.snap, err = newSnap(env("MIDTRANS_BI_SNAP_CLIENT_ID"), env("MIDTRANS_BI_SNAP_CLIENT_SECRET"), env("MIDTRANS_BI_SNAP_PARTNER_ID"), env("MIDTRANS_PUBLIC_KEY"))
	return m, err
}

func (m *midtrans) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/charge", m.withKey(m.oneByOne(m.faults.wrap("midtrans", "create", m.charge))))
	mux.HandleFunc("GET /v2/{id}/status", m.withKey(m.faults.wrap("midtrans", "find", m.status)))
	mux.HandleFunc("POST /v2/{id}/refund", m.withKey(m.faults.wrap("midtrans", "refund", m.refund)))
	if m.snap != nil {
		mux.HandleFunc("POST /v1.0/access-token/b2b", m.faults.wrap("midtrans", "token", m.snap.token))
		mux.HandleFunc("POST /v1.0/debit/payment-host-to-host", m.faults.wrap("midtrans", "create", m.createDANA))
		mux.HandleFunc("POST /v1.0/debit/status", m.faults.wrap("midtrans", "find", m.statusDANA))
	}
	return mux
}

func (m *midtrans) withKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if key, _, _ := r.BasicAuth(); key != m.serverKey {
			answer(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
			return
		}
		next(w, r)
	}
}

// idempotencyKey ignores a key that is too long, because Midtrans does.
// https://docs.midtrans.com/reference/api-headers
func idempotencyKey(r *http.Request) string {
	if key := r.Header.Get("Idempotency-Key"); len(key) <= 46 {
		return key
	}
	return ""
}

// oneByOne refuses a key while the first request with it is in progress. The
// sandbox sometimes lets both through, and then makes two payments.
func (m *midtrans) oneByOne(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := idempotencyKey(r)
		if key == "" {
			next(w, r)
			return
		}
		m.mu.Lock()
		busy := m.busy[key]
		m.busy[key] = true
		m.mu.Unlock()
		if busy {
			answer(w, http.StatusAccepted, map[string]any{
				"id": uuid.New().String(), "status_message": "Received multiple request with the same idempotency key, while the first request is on process. Please try again",
			})
			return
		}
		defer func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.busy, key)
		}()
		next(w, r)
	}
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// refuse sends HTTP 200 for a refusal, because Midtrans does. Only the body has
// the real code.
func refuse(w http.ResponseWriter, code, message string) {
	answer(w, http.StatusOK, map[string]any{"status_code": code, "status_message": message, "id": uuid.New().String()})
}

func invalid(w http.ResponseWriter, problem string) {
	answer(w, http.StatusBadRequest, map[string]any{
		"status_code": "400", "status_message": "One or more parameters in the payload is invalid.",
		"validation_messages": []string{problem}, "id": uuid.New().String(),
	})
}

func clock(t time.Time) string   { return t.In(jakarta).Format(time.DateTime) }
func rupiah(amount int64) string { return fmt.Sprintf("%d.00", amount) }

// charge makes a payment.
// https://docs.midtrans.com/reference/charge-transactions-1
func (m *midtrans) charge(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Method  string `json:"payment_type"`
		Details struct {
			OrderID string `json:"order_id"`
			Amount  int64  `json:"gross_amount"`
		} `json:"transaction_details"`
		Bank   struct{ Bank string } `json:"bank_transfer"`
		Expiry struct {
			Duration int64 `json:"expiry_duration"`
			Unit     string
		} `json:"custom_expiry"`
		OVO struct {
			Phone string `json:"payer_phone_number"`
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		invalid(w, "the body is not the JSON that we expect")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Only a create that worked is kept, for five minutes, and the body does not
	// matter.
	// https://docs.midtrans.com/reference/api-headers
	key := idempotencyKey(r)
	if old := m.answers[key]; key != "" && old != nil {
		answer(w, http.StatusOK, json.RawMessage(old))
		return
	}

	p := &payment{id: uuid.New().String(), orderID: in.Details.OrderID, method: in.Method, amount: in.Details.Amount}
	message, lasts := "", 15*time.Minute
	switch {
	case p.orderID == "":
		invalid(w, "transaction_details.order_id is required")
		return
	case p.amount <= 0:
		invalid(w, "transaction_details.gross_amount must be greater than 0")
		return
	case p.method == "qris":
		message = "Qris transaction is created"
	case p.method == "bank_transfer" && in.Bank.Bank == "bca":
		message, lasts = "Success, Bank Transfer transaction is created", 24*time.Hour
		p.vaNumber = "51791" + digits(18)
	// https://docs.midtrans.com/reference/ewallet-ovo
	case p.method == "ovo" && in.OVO.Phone != "":
		message, p.phone = "Ovo transaction is created", in.OVO.Phone
	// The docs show the link only in a search.
	// https://docs.midtrans.com/reference/get-transaction-status
	case p.method == "shopeepay":
		message, lasts = "ShopeePay transaction is created", 5*time.Minute
		p.link = "https://wallet.invalid/shopeepay/" + p.id
	default:
		invalid(w, "payment_type is not supported: "+p.method)
		return
	}
	if unit := map[string]time.Duration{"second": time.Second, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour}[in.Expiry.Unit]; in.Expiry.Duration > 0 && unit > 0 {
		lasts = time.Duration(in.Expiry.Duration) * unit
	}
	if p.method == "ovo" {
		lasts = 65 * time.Second // always
	}
	if m.byOrder[p.orderID] != nil {
		refuse(w, "406", "The request could not be completed due to a conflict with the current state of the target resource, please try again")
		return
	}
	m.byOrder[p.orderID] = p
	m.begin(p, lasts)

	out := p.fields()
	out["status_code"], out["status_message"], out["expiry_time"] = "201", message, clock(p.expires)
	switch p.method {
	case "qris":
		out["acquirer"], out["qr_string"] = "gopay", "simulator-qris-"+p.id
		out["actions"] = []map[string]string{
			{"name": "generate-qr-code", "method": "GET", "url": "https://api.sandbox.midtrans.com/v2/qris/" + p.id + "/qr-code"},
			{"name": "generate-qr-code-v2", "method": "GET", "url": "https://merchants-app.sbx.midtrans.com/v4/qris/gopay/" + p.id + "/qr-code"},
		}
	case "bank_transfer":
		out["va_numbers"] = p.vaNumbers()
	case "ovo":
		out["payer_phone_number"] = p.phone
	case "shopeepay":
		out["actions"] = p.deeplink()
	}
	body, _ := json.Marshal(out)
	if key != "" {
		m.answers[key] = body
		time.AfterFunc(5*time.Minute, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.answers, key)
		})
	}
	answer(w, http.StatusOK, json.RawMessage(body))
}

// begin keeps a new payment and starts its clock. The caller has the lock.
func (m *midtrans) begin(p *payment, lasts time.Duration) {
	p.status, p.created = "pending", time.Now()
	p.expires = p.created.Add(lasts)
	m.byID[p.id] = p
	m.notify(p, "201", 0)
	if m.payAfter > 0 && m.payAfter < lasts {
		time.AfterFunc(m.payAfter, func() { m.end(p, "settlement") })
		return
	}
	time.AfterFunc(lasts, func() { m.end(p, "expire") })
}

func (m *midtrans) end(p *payment, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.status = status
	if status == "settlement" {
		p.settled = time.Now()
		m.notify(p, "200", 0)
		return
	}
	// A search already says 407 then. The webhook came a minute later, with 202.
	m.notify(p, "202", time.Minute)
}

func digits(n int) string {
	most := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
	v, _ := rand.Int(rand.Reader, most) // rand.Reader never fails
	return fmt.Sprintf("%0*d", n, v)
}

// fields is what every answer about a payment has.
func (p *payment) fields() map[string]any {
	return map[string]any{
		"transaction_id": p.id, "order_id": p.orderID, "merchant_id": "G000000000", "gross_amount": rupiah(p.amount), "currency": "IDR",
		"payment_type": p.method, "transaction_time": clock(p.created), "transaction_status": p.status, "fraud_status": "accept",
	}
}

func (p *payment) vaNumbers() []map[string]string {
	return []map[string]string{{"bank": "bca", "va_number": p.vaNumber}}
}

func (p *payment) deeplink() []map[string]string {
	return []map[string]string{{"name": "deeplink-redirect", "method": "GET", "url": p.link}}
}

func (p *payment) refunded() (sum int64) {
	for _, r := range p.refunds {
		sum += r.amount
	}
	return sum
}

// details is what a search and a webhook both have.
func (m *midtrans) details(p *payment, code string) map[string]any {
	out := p.fields()
	out["status_code"], out["expiry_time"] = code, clock(p.expires)
	// https://docs.midtrans.com/docs/https-notification-webhooks
	out["signature_key"] = fmt.Sprintf("%x", sha512.Sum512([]byte(p.orderID+code+rupiah(p.amount)+m.signatureKey)))
	if !p.settled.IsZero() {
		out["settlement_time"] = clock(p.settled)
	}
	if p.vaNumber != "" {
		out["va_numbers"], out["payment_amounts"] = p.vaNumbers(), []any{}
	}
	if p.phone != "" {
		out["payer_phone_number"] = p.phone
	}
	if len(p.refunds) > 0 {
		list := []map[string]any{}
		for _, r := range p.refunds {
			list = append(list, map[string]any{
				"refund_chargeback_id": r.id, "refund_amount": rupiah(r.amount), "created_at": clock(r.created), "reason": r.reason, "refund_key": r.key,
			})
		}
		out["refund_amount"], out["refunds"] = rupiah(p.refunded()), list
	}
	return out
}

// status takes the ID of a payment or its order. Of several with one order, it
// finds the last one. DANA only works with the ID.
// https://docs.midtrans.com/reference/get-transaction-status
func (m *midtrans) status(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.find(r.PathValue("id"))
	if p == nil {
		refuse(w, "404", "Transaction doesn't exist.")
		return
	}
	code, message := "200", "Success, transaction is found"
	switch p.status {
	case "pending":
		code = "201"
	case "expire":
		code = "407"
	case "refund", "partial_refund":
		message = "Success, refund request is approved by the bank"
	}
	// The docs show an unpaid payment by DANA or ShopeePay as PENDING with 200.
	shouts := p.link != "" && p.status == "pending"
	if shouts {
		code = "200"
	}
	out := m.details(p, code)
	out["status_message"] = message
	if shouts {
		out["transaction_status"], out["actions"] = "PENDING", p.deeplink()
	}
	answer(w, http.StatusOK, out)
}

func (m *midtrans) find(id string) *payment {
	if p := m.byID[id]; p != nil {
		return p
	}
	return m.byOrder[id]
}

// refund pays money back.
// https://docs.midtrans.com/reference/refund-transaction
func (m *midtrans) refund(w http.ResponseWriter, r *http.Request) {
	in := struct {
		Key    string `json:"refund_key"`
		Amount *int64
		Reason string
	}{Key: uuid.New().String()}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		invalid(w, "the body is not the JSON that we expect")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.find(r.PathValue("id"))
	if p == nil {
		refuse(w, "404", "Transaction doesn't exist.")
		return
	}
	left := p.amount - p.refunded()
	if in.Amount == nil {
		in.Amount = &left
	}
	known := false
	for _, old := range p.refunds {
		known = known || old.key == in.Key
	}
	switch {
	case *in.Amount <= 0 && !known:
		invalid(w, "refundRequest.amount must be between 0.01 - 999999999.00")
		return
	case p.settled.IsZero():
		refuse(w, "412", "Merchant cannot modify the status of the transaction.")
		return
	case known:
		refuse(w, "406", "Duplicate refund ID")
		return
	// The docs say that ShopeePay and OVO take no partial refund, but not with
	// which code they refuse it.
	case *in.Amount > left, *in.Amount < p.amount && (p.method == "shopeepay" || p.method == "ovo"):
		refuse(w, "414", "Refund request is rejected due to invalid amount.")
		return
	case p.method == "bank_transfer":
		refuse(w, "418", "Payment Provider doesn't allow refund within this time")
		return
	}
	m.refunds++
	made := refund{m.refunds, in.Key, *in.Amount, in.Reason, time.Now()}
	p.refunds = append(p.refunds, made)
	p.status = "partial_refund"
	if made.amount == left {
		p.status = "refund"
	}
	m.notify(p, "200", 0)

	out := p.fields()
	out["status_code"], out["status_message"] = "200", "Success, refund request is approved"
	out["refund_amount"], out["refund_key"] = rupiah(made.amount), made.key
	if p.method == "dana" {
		// https://docs.midtrans.com/reference/dana
		delete(out, "transaction_id")
		out["order_id"], out["settlement_time"] = p.id, clock(p.settled)
	} else {
		out["refund_chargeback_id"] = made.id
	}
	answer(w, http.StatusOK, out)
}

// notify sends a webhook with what is true now. The caller has the lock.
func (m *midtrans) notify(p *payment, code string, wait time.Duration) {
	// Payments of BI-SNAP have notifications of their own, which we do not take.
	if m.webhookURL == "" || p.method == "dana" {
		return
	}
	out := m.details(p, code)
	out["status_message"], out["customer_details"] = "midtrans payment notification", map[string]any{}
	if p.method == "qris" {
		out["transaction_type"] = "off-us"
		if !p.settled.IsZero() {
			maps.Copy(out, map[string]any{"acquirer": "gopay", "issuer": "gopay", "merchant_cross_reference_id": uuid.New().String()})
		}
	}
	body, _ := json.Marshal(out)
	deliver := func() {
		time.Sleep(wait)
		for i := 0; ; i++ {
			code, err := m.send(body)
			if i >= resends(code) {
				if code/100 != 2 {
					log.Println("gave up on a webhook for", p.orderID, code, err)
				}
				return
			}
			time.Sleep(resendAfter[i]/4 + mathrand.N(resendAfter[i]*3/4))
		}
	}
	for range m.faults.webhooks("midtrans") {
		go deliver()
	}
}

// send returns the code 0 without an answer.
func (m *midtrans) send(body []byte) (int, error) {
	res, err := m.client.Post(m.webhookURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, nil
}

// resends is how often Midtrans sends a webhook again after an answer.
// https://docs.midtrans.com/docs/https-notification-webhooks
func resends(code int) int {
	switch {
	case code/100 == 2, code == 301, code == 302, code == 303:
		return 0
	case code == 500:
		return 1
	case code == 400, code == 404:
		return 2
	case code == 503:
		return 4
	}
	return len(resendAfter)
}
