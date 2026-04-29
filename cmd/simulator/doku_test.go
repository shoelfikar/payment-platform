package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// What the sandbox of DOKU answered, and its webhooks. The masks are those of
// midtrans.json, and "number" is any number.
//
//go:embed testdata/doku.json
var recordedDoku []byte

const (
	pathVA     = "/virtual-accounts/bi-snap-va/v1.1/transfer-va/create-va"
	pathWallet = "/direct-debit/core/v1/debit/payment-host-to-host"
	pathDebit  = "/orders/v1.0/debit/status"
	pathRefund = "/direct-debit/core/v1/debit/refund"
	pathOVO    = "/ovo-emoney/v1/payment"
	pathQRIS   = "/snap-adapter/b2b/v1.0/qr/"
	dokuClient = fakeClient + "1"
)

var merchantKey, dokuKey = newKey(), newKey()

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

func encoded(key any) string {
	var der []byte
	var err error
	if private, ok := key.(*rsa.PrivateKey); ok {
		der, err = x509.MarshalPKCS8PrivateKey(private)
	} else {
		der, err = x509.MarshalPKIXPublicKey(key)
	}
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func dokuEnv(change ...string) func(string) string {
	env := map[string]string{
		"DOKU_CLIENT_ID": dokuClient, "DOKU_SECRET_KEY": "secret", "DOKU_MERCHANT_PUBLIC_KEY": encoded(&merchantKey.PublicKey),
		"DOKU_WEBHOOK_PRIVATE_KEY": encoded(dokuKey), "DOKU_WEBHOOK_URL": "http://shop.invalid/webhooks/doku",
		"DOKU_QRIS_MERCHANT_ID": "merchant", "DOKU_QRIS_TERMINAL_ID": "A01",
	}
	for i := 0; i < len(change); i += 2 {
		env[change[i]] = change[i+1]
	}
	return func(name string) string { return env[name] }
}

// dokuShop is a merchant with a simulator of DOKU. It keeps the webhooks that
// arrive with the right signature.
type dokuShop struct {
	*doku
	t       *testing.T
	handler http.Handler
	bearer  string

	mu       sync.Mutex
	webhooks []object
	arrived  []time.Time
	tokens   int
	given    map[string]int // tokens that no webhook used yet
	// refuse makes the shop answer 500, to "token" or to "webhook".
	refuse string
}

func openDoku(t *testing.T, payAfter time.Duration) *dokuShop {
	t.Helper()
	d, err := newDoku(dokuEnv())
	if err != nil {
		t.Fatal(err)
	}
	s := &dokuShop{doku: d, t: t, handler: d.routes(), given: map[string]int{}}
	d.payAfter, d.client.Transport = payAfter, s
	s.login()
	return s
}

func (s *dokuShop) login() {
	s.t.Helper()
	_, got := s.askToken(dokuClient, merchantKey)
	s.bearer, _ = got["accessToken"].(string)
}

func sign(key *rsa.PrivateKey, text string) string {
	sum := sha256.Sum256([]byte(text))
	signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(signature)
}

// seal is the symmetric signature, from the list of components in the docs.
// https://docs.doku.com/developers/get-started-with-doku-api/signature-component/snap/symmetric-signature.md
func seal(secret, path, token string, body []byte, at string) string {
	mac := hmac.New(sha512.New, []byte(secret))
	fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body), at)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// RoundTrip takes the place of the network. It checks a webhook like the docs say.
func (s *dokuShop) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	h, at := r.Header, r.Header.Get("X-TIMESTAMP")
	switch r.URL.String() {
	case "http://shop.invalid/webhooks/doku/token":
		s.tokens++
		signature, err := base64.StdEncoding.DecodeString(h.Get("X-SIGNATURE"))
		sum := sha256.Sum256([]byte(dokuClient + "|" + at))
		if err != nil || h.Get("X-CLIENT-KEY") != dokuClient || rsa.VerifyPKCS1v15(&dokuKey.PublicKey, crypto.SHA256, sum[:], signature) != nil {
			s.t.Error("the request for a token has a wrong signature")
		}
		if s.refuse == "token" {
			return reply(500, "")
		}
		token := fmt.Sprintf("shop-%d", s.tokens)
		s.given[token] = 1
		return reply(200, `{"accessToken":"`+token+`"}`)
	case "http://shop.invalid/webhooks/doku":
		token, _ := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
		if s.given[token]--; s.given[token] != 0 {
			s.t.Error("a webhook came without a new token")
		}
		if h.Get("X-SIGNATURE") != seal("secret", "/webhooks/doku", token, raw, at) {
			s.t.Error("a webhook has a wrong signature")
		}
		if h.Get("X-PARTNER-ID") != dokuClient || h.Get("X-EXTERNAL-ID") == "" || h.Get("CHANNEL-ID") != "H2H" {
			s.t.Errorf("the headers of a webhook: %v", h)
		}
		var body object
		if err := json.Unmarshal(raw, &body); err != nil {
			s.t.Error(err)
		}
		s.webhooks, s.arrived = append(s.webhooks, body), append(s.arrived, time.Now())
		if s.refuse == "webhook" {
			return reply(500, "")
		}
		return reply(200, "")
	}
	return nil, errors.New("unexpected request to " + r.URL.String())
}

// quiet fails if DOKU wanted to send a webhook.
func (s *dokuShop) quiet() {
	s.t.Helper()
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens != 0 {
		s.t.Errorf("DOKU asked for %d tokens, and sent %v", s.tokens, s.webhooks)
	}
}

// last waits for the webhook number n, and is that webhook.
func (s *dokuShop) last(n int) object {
	s.t.Helper()
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.webhooks) != n {
		s.t.Fatalf("%d webhooks, want %d", len(s.webhooks), n)
	}
	return s.webhooks[n-1]
}

func (s *dokuShop) do(ctx context.Context, method, path string, body []byte, headers map[string]string) (int, object) {
	s.t.Helper()
	r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	var out object
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil && ctx.Err() == nil {
		s.t.Fatalf("%s: %v in %q", path, err, w.Body)
	}
	return w.Code, out
}

func (s *dokuShop) askToken(client string, key *rsa.PrivateKey) (int, object) {
	s.t.Helper()
	at := snapTime(time.Now())
	return s.do(s.t.Context(), "POST", "/authorization/v1/access-token/b2b", []byte(`{"grantType":"client_credentials"}`),
		map[string]string{"X-CLIENT-KEY": client, "X-TIMESTAMP": at, "X-SIGNATURE": sign(key, client+"|"+at)})
}

// raw signs a body as it is. change replaces headers after that.
func (s *dokuShop) raw(path, externalID string, body []byte, change ...string) (int, object) {
	s.t.Helper()
	at := snapTime(time.Now())
	headers := map[string]string{
		"Authorization": "Bearer " + s.bearer, "X-TIMESTAMP": at, "X-SIGNATURE": seal("secret", path, s.bearer, body, at),
		"X-PARTNER-ID": dokuClient, "X-EXTERNAL-ID": externalID, "CHANNEL-ID": "H2H",
	}
	for i := 0; i < len(change); i += 2 {
		headers[change[i]] = change[i+1]
	}
	return s.do(s.t.Context(), "POST", path, body, headers)
}

func (s *dokuShop) snapPost(path, externalID string, in any, change ...string) (int, object) {
	s.t.Helper()
	var body bytes.Buffer
	e := json.NewEncoder(&body)
	e.SetEscapeHTML(false)
	if err := e.Encode(in); err != nil {
		s.t.Fatal(err)
	}
	return s.raw(path, externalID, bytes.TrimSpace(body.Bytes()), change...)
}

func (s *dokuShop) order(id string, change ...string) (int, object) {
	s.t.Helper()
	path, at := "/orders/v1/status/"+id, utc(time.Now())
	mac := hmac.New(sha256.New, []byte("secret"))
	fmt.Fprintf(mac, "Client-Id:%s\nRequest-Id:r\nRequest-Timestamp:%s\nRequest-Target:%s", dokuClient, at, path)
	headers := map[string]string{"Client-Id": dokuClient, "Request-Id": "r", "Request-Timestamp": at, "Signature": "HMACSHA256=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))}
	for i := 0; i < len(change); i += 2 {
		headers[change[i]] = change[i+1]
	}
	return s.do(s.t.Context(), "GET", path, nil, headers)
}

func (s *dokuShop) debit(reference string) (int, object) {
	s.t.Helper()
	return s.snapPost(pathDebit, rand.Text(), object{"originalPartnerReferenceNo": reference, "serviceCode": "55"})
}

func idr(value string) object { return object{"value": value, "currency": "IDR"} }

// with returns a copy of in with other fields. A nil removes one.
func with(in object, change object) object {
	out := maps.Clone(in)
	for k, v := range change {
		if out[k] = v; v == nil {
			delete(out, k)
		}
	}
	return out
}

func va(reference string, ends time.Duration) object {
	return object{
		"partnerServiceId": "   19008", "customerNo": "9", "virtualAccountNo": "   190089", "virtualAccountName": "Payment Gateway", "trxId": reference,
		"totalAmount": idr("10000.00"), "virtualAccountTrxType": "C", "expiredDate": snapTime(time.Now().Add(ends)), "additionalInfo": object{"channel": bca},
	}
}

func byWallet(channel, reference string, ends time.Duration) object {
	return object{
		"partnerReferenceNo": reference, "pointOfInitiation": "mweb", "validUpTo": snapTime(time.Now().Add(ends)), "amount": idr("10000.00"),
		"urlParam":       []any{object{"url": "https://example.com/?a=1&b=2", "type": "PAY_RETURN", "isDeepLink": "N"}},
		"additionalInfo": object{"channel": channel, "orderTitle": "Payment"},
	}
}

func refundOf(channel, reference, refund, amount string) object {
	return object{"originalPartnerReferenceNo": reference, "partnerRefundNo": refund, "refundAmount": idr(amount), "reason": "Test", "additionalInfo": object{"channel": channel}}
}

func (s *dokuShop) payOVO(ctx context.Context, reference, phone string, amount int, change object) (int, object) {
	s.t.Helper()
	sum := sha256.Sum256(fmt.Appendf(nil, "%d%s%s%s%s", amount, dokuClient, reference, phone, "secret"))
	body, err := json.Marshal(with(object{
		"client": object{"id": dokuClient}, "order": object{"invoice_number": reference, "amount": amount},
		"ovo_info": object{"ovo_id": phone}, "security": object{"check_sum": fmt.Sprintf("%x", sum)},
	}, change))
	if err != nil {
		s.t.Fatal(err)
	}
	return s.do(ctx, "POST", pathOVO, body, nil)
}

func TestDokuRecordings(t *testing.T) {
	check := against(t, recordedDoku)
	synctest.Test(t, func(t *testing.T) {
		const minute = time.Minute
		ctx := t.Context()
		compare := func(name string) func(int, object) {
			return func(code int, got object) { t.Helper(); check(name, code, got) }
		}
		s := openDoku(t, 0)
		compare("token")(s.askToken(dokuClient, merchantKey))
		compare("token, wrong client")(s.askToken("other", merchantKey))
		compare("token, wrong signature")(s.askToken(dokuClient, dokuKey))
		compare("unknown")(s.order("nothing"))
		compare("wrong secret status")(s.order("nothing", "Signature", "HMACSHA256=AAAA"))
		compare("snap unknown")(s.debit("nothing"))
		compare("snap wrong secret")(s.snapPost(pathDebit, "x", object{}, "X-SIGNATURE", "AAAA"))

		// A virtual account that nobody pays.
		compare("create va, wrong secret")(s.snapPost(pathVA, "va1", va("va", minute), "X-SIGNATURE", "AAAA"))
		compare("wrong token")(s.snapPost(pathVA, "va2", va("va", minute), "Authorization", "Bearer other"))
		compare("create va, ended")(s.snapPost(pathVA, "va3", va("va", -time.Second)))
		compare("create va")(s.snapPost(pathVA, "va4", va("va", minute)))
		compare("create va, same key")(s.snapPost(pathVA, "va4", va("va", minute)))
		compare("create va again")(s.snapPost(pathVA, "va5", va("va", minute)))
		compare("order va pending")(s.order("va"))
		if code, _ := s.snapPost(pathVA, "va6", with(va("config", minute), object{"additionalInfo": object{"channel": bca, "virtualAccountConfig": object{"reusableStatus": false}}})); code != 200 {
			t.Errorf("a virtual account with a config: HTTP %d", code)
		}
		compare("order va pending, config")(s.order("config"))
		time.Sleep(minute + time.Second)
		compare("order va expired")(s.order("va4"))

		// Creates that DOKU refuses.
		wallet := byWallet(dana, "dana", minute)
		for name, in := range map[string]object{
			"create dana, ended":                         with(wallet, object{"validUpTo": snapTime(time.Now())}),
			"create dana, no orderTitle":                 with(wallet, object{"additionalInfo": object{"channel": dana}}),
			"create dana, no pointOfInitiation":          with(wallet, object{"pointOfInitiation": nil}),
			"create dana, urlParam as an object":         with(wallet, object{"urlParam": object{"url": "https://example.com/"}}),
			"create dana, urlParams instead of urlParam": with(wallet, object{"urlParam": nil, "urlParams": wallet["urlParam"]}),
		} {
			compare(name)(s.snapPost(pathWallet, name, in))
		}
		compare("create dana, CHANNEL-ID 12345")(s.snapPost(pathWallet, "dana1", wallet, "CHANNEL-ID", "12345"))
		spaces, _ := json.MarshalIndent(wallet, "", " ")
		compare("create dana, body with spaces")(s.raw(pathWallet, "dana2", spaces))
		escaped, _ := json.Marshal(wallet)
		compare("create dana, & escaped")(s.raw(pathWallet, "dana3", escaped))
		compare("create dana, too much money")(s.snapPost(pathWallet, "much", with(byWallet(dana, "much", minute), object{"amount": idr("20000000.00")})))
		compare("create dana, same key")(s.snapPost(pathWallet, "much", byWallet(dana, "other", minute)))
		compare("order dana failed")(s.order("much"))
		compare("snap dana failed")(s.debit("much"))
		compare("qris, another merchant")(s.snapPost(pathQRIS+"qr-mpm-generate", "q", object{"partnerReferenceNo": "q", "merchantId": "other"}))

		// Payments by a wallet that nobody pays. DOKU only asks the wallet after a
		// quarter of an hour.
		time.Sleep(time.Until(time.Now().Truncate(15 * minute).Add(15 * minute)))
		s.login()
		compare("create dana")(s.snapPost(pathWallet, "dana4", byWallet(dana, "dana", minute)))
		compare("create dana again")(s.snapPost(pathWallet, "dana5", byWallet(dana, "dana", minute)))
		compare("create shopeepay")(s.snapPost(pathWallet, "shopeepay", byWallet(shopeepay, "shopeepay", minute)))
		time.Sleep(15*minute - time.Second)
		compare("order dana pending")(s.order("dana4"))
		compare("snap dana pending")(s.debit("dana"))
		compare("order shopeepay pending")(s.order("shopeepay"))
		compare("refund unpaid")(s.snapPost(pathRefund, "r0", refundOf(dana, "dana", "r", "1000.00")))
		s.quiet()
		time.Sleep(time.Second)
		s.last(2)
		for _, w := range s.webhooks {
			if w["originalPartnerReferenceNo"] == "shopeepay" {
				check("webhook shopeepay unpaid", 0, w)
			} else if w["latestTransactionStatus"] != "00" {
				t.Errorf("the webhook of an unpaid DANA: %v", w)
			}
		}
		s.login()
		compare("order dana unpaid")(s.order("dana"))
		compare("snap dana unpaid")(s.debit("dana"))
		compare("order shopeepay unpaid")(s.order("shopeepay"))
		compare("snap shopeepay unpaid")(s.debit("shopeepay"))
		if code, got := s.snapPost(pathRefund, "r1", refundOf(dana, "dana", "r", "1000.00")); code != 404 {
			t.Errorf("a refund of a DANA that nobody paid: HTTP %d %v", code, got)
		}

		// Payments that a customer pays after a second, and their refunds.
		s = openDoku(t, time.Second)
		s.snapPost(pathVA, "va", va("va", minute))
		time.Sleep(time.Second)
		check("webhook va", 0, s.last(1))
		compare("order va paid")(s.order("va"))
		compare("refund va")(s.snapPost(pathRefund, "r0", refundOf(bca, "va", "r", "1000.00")))
		for i, channel := range []string{dana, shopeepay} {
			name := []string{"dana", "shopeepay"}[i]
			s := openDoku(t, time.Second)
			s.snapPost(pathWallet, "w", byWallet(channel, "w", minute))
			time.Sleep(time.Second)
			check("webhook "+name, 0, s.last(1))
			compare("order " + name + " paid")(s.order("w"))
			if channel == dana {
				compare("snap dana paid")(s.debit("w"))
				compare("refund dana")(s.snapPost(pathRefund, "r1", refundOf(dana, "w", "first", "500.00")))
				compare("snap dana refunded")(s.debit("w"))
				compare("refund, same key")(s.snapPost(pathRefund, "r1", refundOf(dana, "w", "other", "500.00")))
				compare("refund again")(s.snapPost(pathRefund, "r2", refundOf(dana, "w", "first", "500.00")))
				compare("refund too much")(s.snapPost(pathRefund, "r3", refundOf(dana, "w", "second", "9501.00")))
				s.last(2)
				s.snapPost(pathRefund, "r4", refundOf(dana, "w", "second", "3000.00"))
			} else {
				s.snapPost(pathRefund, "r0", refundOf(channel, "w", "first", "6000.00"))
				s.last(2)
				compare("refund shopeepay")(s.snapPost(pathRefund, "r1", refundOf(channel, "w", "second", "3000.00")))
			}
			check("webhook "+name+" refund", 0, s.last(3))
			compare("order " + name + " refunded in part")(s.order("w"))
			if channel == shopeepay {
				s.snapPost(pathRefund, "r2", refundOf(channel, "w", "third", "1000.00"))
				compare("order shopeepay refunded")(s.order("w"))
			}
		}

		// OVO.
		const phone = "081211111111"
		s = openDoku(t, 0)
		compare("ovo, wrong checksum")(s.payOVO(ctx, "a", phone, 10000, object{"security": object{"check_sum": "00"}}))
		compare("ovo, another client")(s.payOVO(ctx, "a", phone, 10000, object{"client": object{"id": "other"}}))
		compare("ovo, no ovo_info")(s.payOVO(ctx, "a", phone, 10000, object{"ovo_info": nil}))
		compare("ovo, no security")(s.payOVO(ctx, "a", phone, 10000, object{"security": nil}))
		compare("ovo, no money")(s.payOVO(ctx, "a", phone, 0, nil))
		compare("ovo, +62")(s.payOVO(ctx, "a", "+6281211111111", 10000, nil))
		compare("ovo, letters")(s.payOVO(ctx, "a", "08121111abcd", 10000, nil))
		compare("ovo blocked")(s.payOVO(ctx, "blocked", blockedPhone, 10000, nil))
		compare("order ovo blocked")(s.order("blocked"))
		start := time.Now()
		go func() {
			time.Sleep(time.Second)
			compare("ovo waiting")(s.payOVO(ctx, "idle", "080012345123", 10000, nil))
			if code, got := s.order("idle"); code != 404 || time.Since(start) != time.Second {
				t.Errorf("a search while OVO waits: HTTP %d %v", code, got)
			}
		}()
		code, got := s.payOVO(ctx, "idle", "080012345123", 10000, nil)
		got["ovo_info"].(object)["ovo_id"] = "081522222222" // the phone of the recording
		check("ovo idle", code, got)
		if took := time.Since(start); took != 70500*time.Millisecond {
			t.Errorf("OVO answered after %v", took)
		}
		code, got = s.order("idle")
		got["ovo_info"].(object)["ovo_id"] = phone
		check("order ovo idle", code, got)
		pays := openDoku(t, 3*time.Second)
		began := time.Now()
		code, got = pays.payOVO(ctx, "paid", "081522222222", 10000, nil)
		check("ovo paid", code, got)
		if took := time.Since(began); took != 3*time.Second {
			t.Errorf("OVO answered a payment after %v", took)
		}
		compare("order ovo paid")(pays.order("paid"))
		if _, again := pays.payOVO(ctx, "paid", "081522222222", 10000, nil); len(differs("", got, again)) > 0 || time.Since(began) != 3*time.Second {
			t.Errorf("the same order again: %v", again)
		}
		if _, got := pays.payOVO(ctx, "much", phone, 10_000_001, nil); got["ovo_payment"].(object)["response_code"] != "61" {
			t.Errorf("too much money for OVO: %v", got)
		}
		s.quiet()
		pays.quiet()
	})
}

// A payment by OVO goes on without the connection that made it.
func TestOVOWithoutMerchant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openDoku(t, 10*time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		s.payOVO(ctx, "a", "081211111111", 10000, nil)
		if took := time.Since(start); took != time.Second {
			t.Errorf("the answer took %v", took)
		}
		time.Sleep(10 * time.Second)
		if _, got := s.order("a"); got["transaction"].(object)["status"] != "SUCCESS" {
			t.Errorf("the payment: %v", got)
		}
	})
}

// https://docs.doku.com/developers/get-started-with-doku-api/notification/retry-notification.md
func TestDokuWebhookAgain(t *testing.T) {
	for _, refuse := range []string{"token", "webhook"} {
		synctest.Test(t, func(t *testing.T) {
			s := openDoku(t, time.Second)
			s.refuse = refuse
			start := time.Now().Add(time.Second)
			s.snapPost(pathVA, "va", va("va", time.Hour))
			time.Sleep(24 * time.Hour)
			synctest.Wait()
			if s.tokens != 4 {
				t.Errorf("DOKU asked for %d tokens, want 4", s.tokens)
			}
			var after []time.Duration
			for _, at := range s.arrived {
				after = append(after, at.Sub(start))
			}
			if want := []time.Duration{0, 30 * time.Minute, 6 * time.Hour, 12 * time.Hour}; refuse == "webhook" && !slices.Equal(after, want) {
				t.Errorf("webhooks arrived after %v", after)
			} else if refuse == "token" && after != nil {
				t.Error("a webhook arrived without a token")
			}
		})
	}
}

// QRIS is from the docs, so this only shows that it does what we read there.
func TestQRIS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := func(reference string, change object) object {
			return with(object{
				"partnerReferenceNo": reference, "amount": idr("10000.00"), "merchantId": "merchant", "terminalId": "A01",
				"validityPeriod": snapTime(time.Now().Add(time.Minute)), "additionalInfo": object{"postalCode": "12190", "feeType": "1"},
			}, change)
		}
		for _, tt := range []struct {
			payAfter time.Duration
			want     string
		}{{time.Second, "00"}, {0, "06"}} {
			s := openDoku(t, tt.payAfter)
			_, made := s.snapPost(pathQRIS+"qr-mpm-generate", "q", in("q", nil))
			id, _ := made["referenceNo"].(string)
			if made["responseCode"] != "2004700" || id == "" || made["qrContent"] == "" || made["partnerReferenceNo"] != "q" {
				t.Fatalf("create: %v", made)
			}
			find := func(id, reference string) object {
				_, got := s.snapPost(pathQRIS+"qr-mpm-query", rand.Text(), object{"originalReferenceNo": id, "originalPartnerReferenceNo": reference, "serviceCode": "47", "merchantId": "merchant"})
				return got
			}
			if got := find(id, "q"); got["latestTransactionStatus"] != "03" || got["paidTime"] != nil {
				t.Errorf("before the payment: %v", got)
			}
			if got := find("other", "q"); got["responseCode"] != "4045101" {
				t.Errorf("another ID: %v", got)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if got := find(id, "q"); got["latestTransactionStatus"] != tt.want || (got["paidTime"] != nil) != (tt.want == "00") {
				t.Errorf("after the payment: %v", got)
			}
			if code, _ := s.order("q"); code != 404 {
				t.Errorf("the other search finds QRIS: HTTP %d", code)
			}
			for name, change := range map[string]object{
				"no cents": {"amount": idr("10000")}, "ended": {"validityPeriod": snapTime(time.Now())},
				"another terminal": {"terminalId": "B01"}, "no postal code": {"additionalInfo": object{"feeType": "1"}},
			} {
				if code, got := s.snapPost(pathQRIS+"qr-mpm-generate", name, in(name, change)); code != 400 {
					t.Errorf("%s: HTTP %d %v", name, code, got)
				}
			}
			if code, _ := s.snapPost(pathQRIS+"qr-mpm-generate", "q2", in("q", nil)); code != 409 {
				t.Errorf("the same reference again: HTTP %d", code)
			}
			s.quiet()
		}
	})
}

// Refusals without a recording.
func TestDokuRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openDoku(t, time.Second)
		for name, tt := range map[string]struct {
			path   string
			in     object
			change []string
			want   string
		}{
			"another partner":     {pathVA, va("a", time.Minute), []string{"X-PARTNER-ID", "other"}, "4012700"},
			"another time":        {pathVA, va("a", time.Minute), []string{"X-TIMESTAMP", "2026-04-28T17:00:01+07:00"}, "4012700"},
			"no external ID":      {pathVA, va("a", time.Minute), []string{"X-EXTERNAL-ID", ""}, "4002702"},
			"va, no cents":        {pathVA, with(va("a", time.Minute), object{"totalAmount": idr("10000")}), nil, "4002701"},
			"va, dollars":         {pathVA, with(va("a", time.Minute), object{"totalAmount": object{"value": "10000.00", "currency": "USD"}}), nil, "4002701"},
			"va, another prefix":  {pathVA, with(va("a", time.Minute), object{"partnerServiceId": "19008"}), nil, "4002701"},
			"va, no reference":    {pathVA, with(va("a", time.Minute), object{"trxId": nil}), nil, "4002701"},
			"va, any amount":      {pathVA, with(va("a", time.Minute), object{"virtualAccountTrxType": "O"}), nil, "4002701"},
			"va, another bank":    {pathVA, with(va("a", time.Minute), object{"additionalInfo": object{"channel": "VIRTUAL_ACCOUNT_BRI"}}), nil, "4002701"},
			"wallet, no cents":    {pathWallet, with(byWallet(dana, "a", time.Minute), object{"amount": idr("10000")}), nil, "4005401"},
			"wallet, other":       {pathWallet, byWallet("EMONEY_OVO_SNAP", "a", time.Minute), nil, "4005401"},
			"wallet, no name":     {pathWallet, byWallet(dana, "", time.Minute), nil, "4005402"},
			"debit, other":        {pathDebit, object{"originalPartnerReferenceNo": "a", "serviceCode": "54"}, nil, "4005501"},
			"refund without name": {pathRefund, refundOf(dana, "a", "", "1000.00"), nil, "4005802"},
			"refund of nothing":   {pathRefund, refundOf(dana, "a", "r", "0.00"), nil, "4005802"},
		} {
			code, got := s.snapPost(tt.path, name, tt.in, tt.change...)
			if got["responseCode"] != tt.want || fmt.Sprint(code) != tt.want[:3] {
				t.Errorf("%s: HTTP %d %v, want %s", name, code, got, tt.want)
			}
		}
		s.snapPost(pathVA, "va", va("va", time.Minute))
		s.snapPost(pathWallet, "w", byWallet(dana, "w", time.Minute))
		time.Sleep(time.Second)
		s.last(2)
		if code, _ := s.debit("va"); code != 404 {
			t.Errorf("the search for wallets finds a virtual account: HTTP %d", code)
		}
		if code, _ := s.snapPost(pathRefund, "r", refundOf(shopeepay, "w", "r", "1000.00")); code != 404 {
			t.Errorf("a refund for another wallet: HTTP %d", code)
		}
		if code, _ := s.order("w", "Client-Id", "other"); code != 400 {
			t.Errorf("a search of another client: HTTP %d", code)
		}
		time.Sleep(15 * time.Minute)
		if _, got := s.debit("w"); got["responseCode"] != "4015501" {
			t.Errorf("an old token: %v", got)
		}
	})
}

// The docs have a body and its sum, but their signatures have no key.
// https://docs.doku.com/developers/get-started-with-doku-api/signature-component/snap/symmetric-signature.md
func TestSumOfTheDocs(t *testing.T) {
	const body = `{"partnerServiceId":"  088899","customerNo":"12345678901234567890","virtualAccountNo":"  08889912345678901234567890","virtualAccountName":"Jokul Doe","virtualAccountEmail":"jokul@email.com","virtualAccountPhone":"6281828384858","trxId":"abcdefgh1234","totalAmount":{"value":"12345678.00","currency":"IDR"}}`
	if got := hexSum([]byte(body)); got != "3274fab8dac896837b106a16da2a974e7e65142dcecb4b768ef0294102838977" {
		t.Errorf("the sum is %s", got)
	}
}

func TestProviders(t *testing.T) {
	midtransOnly := map[string]string{"MIDTRANS_SECRET_KEY": fakeKey, "MIDTRANS_SIGNATURE_KEY": "signature-key"}
	both := func(name string) string { return cmp.Or(midtransOnly[name], dokuEnv()(name)) }
	for name, tt := range map[string]struct {
		env         func(string) string
		hosts, lost []string
	}{
		"only Midtrans": {func(n string) string { return midtransOnly[n] }, []string{hostMidtrans, hostMidtransSNAP}, []string{hostDoku}},
		"only DOKU":     {dokuEnv(), []string{hostDoku}, []string{hostMidtrans}},
		"both":          {both, []string{hostMidtrans, hostMidtransSNAP, hostDoku}, []string{"example.com"}},
	} {
		h, err := routes(tt.env, 0, &faults{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// Neither search is signed, so its provider refuses it.
		status := func(host string) (out [2]int) {
			for i, path := range []string{"/v2/a/status", "/orders/v1/status/a"} {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "https://"+host+path, nil))
				out[i] = w.Code
			}
			return out
		}
		for _, host := range tt.hosts {
			want := [2]int{401, 404}
			if host == hostDoku {
				want = [2]int{404, 400}
			}
			if got := status(host); got != want {
				t.Errorf("%s: %s answers HTTP %v", name, host, got)
			}
		}
		for _, host := range tt.lost {
			if got := status(host); got != [2]int{404, 404} {
				t.Errorf("%s: %s answers HTTP %v", name, host, got)
			}
		}
	}
	for name, env := range map[string]func(string) string{
		"nothing":           func(string) string { return "" },
		"a real client":     dokuEnv("DOKU_CLIENT_ID", "BRN-0000-1"),
		"no secret":         dokuEnv("DOKU_SECRET_KEY", ""),
		"no merchant key":   dokuEnv("DOKU_MERCHANT_PUBLIC_KEY", ""),
		"no key of its own": dokuEnv("DOKU_WEBHOOK_PRIVATE_KEY", ""),
	} {
		if _, err := routes(env, 0, &faults{}); err == nil {
			t.Errorf("the simulator starts with %s", name)
		}
	}
	if d, err := newDoku(dokuEnv("DOKU_WEBHOOK_URL", "", "DOKU_WEBHOOK_PRIVATE_KEY", "")); err != nil || d.webhookURL != "" {
		t.Errorf("without webhooks: %v", err)
	}
}
