// Command fake-xendit answers as api.xendit.co for the API test in
// test/schemathesis. It must never run next to real money.
//
// The last digit of an amount decides what happens to a payment or a refund:
//
//	1  refused
//	2  answered with 500, and nothing was made
//	3  answered with 500, but it was made
//	4  made, and it stays pending
//
// Every other amount succeeds at once.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const host = "api.xendit.co"

type payment struct {
	id, reference, channel, status string
	amount                         int64
	created                        time.Time
}

type refund struct {
	ID          string `json:"refund_id"`
	ReferenceID string `json:"reference_id"`
	PaymentID   string `json:"payment_id"`
	Amount      int64  `json:"amount"`
	Status      string `json:"status"`
}

type fake struct {
	mu       sync.Mutex
	payments []payment
	refunds  []refund
}

// fate tells what happens to an amount. An empty status means that nothing is
// made, and a code other than 201 is the whole answer.
func fate(amount int64, pending string) (status string, code int) {
	switch amount % 10 {
	case 1:
		return "", http.StatusBadRequest
	case 2:
		return "", http.StatusInternalServerError
	case 3:
		return "SUCCEEDED", http.StatusInternalServerError
	case 4:
		return pending, http.StatusCreated
	}
	return "SUCCEEDED", http.StatusCreated
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, name, message string) {
	answer(w, code, map[string]string{"error_code": name, "message": message})
}

func (f *fake) createPayment(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ReferenceID string         `json:"reference_id"`
		Amount      int64          `json:"request_amount"`
		Channel     string         `json:"channel_code"`
		Properties  map[string]any `json:"channel_properties"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ReferenceID == "" {
		fail(w, http.StatusBadRequest, "API_VALIDATION_ERROR", "bad body")
		return
	}
	status, code := fate(in.Amount, "REQUIRES_ACTION")
	p := payment{"pr-" + rand.Text(), in.ReferenceID, in.Channel, status, in.Amount, time.Now().UTC()}
	if status != "" {
		f.mu.Lock()
		f.payments = append(f.payments, p)
		f.mu.Unlock()
	}
	if code != http.StatusCreated {
		fail(w, code, "FAKE_ERROR", "the amount asks for this")
		return
	}
	in.Properties["expires_at"] = p.created.Add(24 * time.Hour)
	answer(w, code, map[string]any{
		"payment_request_id": p.id, "reference_id": p.reference, "request_amount": p.amount, "status": p.status,
		"created": p.created, "channel_properties": in.Properties,
		"actions": []map[string]string{
			{"type": "PRESENT_TO_CUSTOMER", "descriptor": "QR_STRING", "value": "fake-qr-" + p.id},
			{"type": "PRESENT_TO_CUSTOMER", "descriptor": "VIRTUAL_ACCOUNT_NUMBER", "value": "1076612345678901"},
			{"type": "REDIRECT_CUSTOMER", "descriptor": "WEB_URL", "value": "https://wallet.invalid/" + p.id},
		},
	})
}

// findPayments is the older list, which also has the payments of v3.
func (f *fake) findPayments(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data := []map[string]any{}
	for _, p := range f.payments {
		if p.reference == r.URL.Query().Get("reference_id") {
			data = append(data, map[string]any{
				"id": p.id, "reference_id": p.reference, "amount": p.amount, "status": p.status, "created": p.created,
				"payment_method": map[string]any{"updated": p.created},
			})
		}
	}
	answer(w, http.StatusOK, map[string]any{"data": data, "has_more": false})
}

func (f *fake) getPayment(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.payments {
		if p.id == r.PathValue("id") {
			answer(w, http.StatusOK, map[string]string{"reference_id": p.reference, "latest_payment_id": "py-" + p.id})
			return
		}
	}
	fail(w, http.StatusNotFound, "DATA_NOT_FOUND", "no such payment request")
}

func (f *fake) createRefund(w http.ResponseWriter, r *http.Request) {
	var made refund
	if err := json.NewDecoder(r.Body).Decode(&made); err != nil {
		fail(w, http.StatusBadRequest, "API_VALIDATION_ERROR", "bad body")
		return
	}
	var code int
	made.ID = "rfd-" + rand.Text()
	made.Status, code = fate(made.Amount, "PENDING")
	if made.Status != "" {
		f.mu.Lock()
		f.refunds = append(f.refunds, made)
		f.mu.Unlock()
	}
	if code != http.StatusCreated {
		fail(w, code, "FAKE_ERROR", "the amount asks for this")
		return
	}
	answer(w, code, made)
}

func (f *fake) findRefunds(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	found := []refund{}
	for _, v := range f.refunds {
		if v.PaymentID == r.URL.Query().Get("payment_id") {
			found = append(found, v)
		}
	}
	answer(w, http.StatusOK, found)
}

func (f *fake) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v3/payment_requests", f.createPayment)
	mux.HandleFunc("GET /payment_requests", f.findPayments)
	mux.HandleFunc("GET /v3/payment_requests/{id}", f.getPayment)
	mux.HandleFunc("POST /v3/refunds", f.createRefund)
	mux.HandleFunc("GET /v3/refunds", f.findRefunds)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The real key has no place in this test.
		if key, _, _ := r.BasicAuth(); !strings.HasPrefix(key, "xnd_development_fake") {
			fail(w, http.StatusUnauthorized, "INVALID_API_KEY", "this is not the fake key")
			return
		}
		log.Println(r.Method, r.URL.Path)
		mux.ServeHTTP(w, r)
	})
}

// certificate makes a certificate for host that signs itself.
func certificate() (tls.Certificate, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	t := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake " + host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	var out bytes.Buffer
	err = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, out.Bytes(), err
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: fake-xendit <file for its certificate>")
	}
	cert, ca, err := certificate()
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[1], ca, 0o644); err != nil {
		log.Fatal(err)
	}
	// test/schemathesis/seed.sql puts these two in the database.
	f := &fake{payments: []payment{{id: "state-1", reference: "state-1"}, {id: "state-2", reference: "state-2"}}}
	srv := &http.Server{
		Addr: ":443", Handler: f.routes(), ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	log.Println("the fake " + host + " is ready")
	log.Fatal(srv.ListenAndServeTLS("", ""))
}
