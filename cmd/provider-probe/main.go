// Command provider-probe calls the provider sandboxes directly and saves what
// they answer. It is experiment code and shares nothing with the adapters.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	fixtureDir = "experiments/fixtures"
	usage      = "usage: provider-probe create|duplicate|lost|cancel|refund|refund-lost|verify xendit|midtrans|doku [qris|va|ovo|dana|shopeepay]..."

	// Xendit allows 60 requests per minute per endpoint in test mode. The
	// others do not publish a limit, so all use 1.2 s, which gives 50.
	requestGap = 1200 * time.Millisecond
)

// fixture is published, so it must not hold a key or account details.
type fixture struct {
	SentAt     time.Time `json:"sent_at"`
	DurationMS int64     `json:"duration_ms"`
	URL        string    `json:"url"`
	// ExternalID is the X-EXTERNAL-ID of a SNAP request.
	ExternalID string            `json:"external_id,omitempty"`
	Request    json.RawMessage   `json:"request,omitempty"`
	Error      string            `json:"error,omitempty"`
	StatusCode int               `json:"status_code,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Response   json.RawMessage   `json:"response,omitempty"`

	raw []byte // the answer before redaction, never saved
}

// Xendit answers a VA request with a display_name other than the one we sent.
// It may be the account holder's name, so it is hidden too. A Midtrans QR code
// holds the merchant's name and city, and anyone who has the transaction_id can
// open its image.
var (
	accountFields = regexp.MustCompile(`("(?:business_id|display_name|customer_name|payer_name|account_name|description|merchant_id|merchantId|terminalId|store_code|mid|tid|ovo_account_name|check_sum|signature_key|token|qr_string|qrContent|transaction_id|referenceNo|originalReferenceNo|approval_code|sub_merchant_id|store_ext_id|merchant_ext_id)"\s*:\s*)"(?:[^"\\]|\\.)+"`)
	urlTokens     = regexp.MustCompile(`([?&](?:token|tref)=|/v[0-9]+/qris/)[^"&\\]+`)
)

// redact returns valid JSON without the secrets or account details.
func redact(raw []byte, secrets []string) (json.RawMessage, error) {
	for _, s := range secrets {
		if s == "" {
			continue
		}
		raw = bytes.ReplaceAll(raw, []byte(s), []byte("[REDACTED]"))
	}
	raw = accountFields.ReplaceAll(raw, []byte(`$1"[REDACTED]"`))
	raw = urlTokens.ReplaceAll(raw, []byte(`$1[REDACTED]`))
	if json.Valid(raw) {
		return raw, nil
	}
	return json.Marshal(string(raw))
}

// send makes a GET request when the call has no body.
func send(ctx context.Context, client *http.Client, c call, secrets []string, gap time.Duration) (fixture, error) {
	f, httpMethod := fixture{URL: c.url}, http.MethodGet
	var payload []byte
	if c.body != nil {
		httpMethod = http.MethodPost
		var err error
		if payload, err = json.Marshal(c.body); err != nil {
			return f, err
		}
		if f.Request, err = redact(payload, secrets); err != nil {
			return f, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, httpMethod, c.url, bytes.NewReader(payload))
	if err != nil {
		return f, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if c.snap != nil {
		signed, err := c.snap.headers(ctx, client, req.URL.Path, payload)
		if err != nil {
			return f, err
		}
		for k, v := range signed {
			req.Header.Set(k, v)
		}
		f.ExternalID = signed["X-EXTERNAL-ID"]
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, "")
	}

	// Waiting before the first request too keeps repeated runs under the limit.
	time.Sleep(gap)
	f.SentAt = time.Now().UTC()
	res, err := client.Do(req)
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
	f.raw = raw
	f.StatusCode = res.StatusCode
	f.Headers = map[string]string{}
	for _, h := range []string{"Request-Id", "X-Request-Id", "Rate-Limit-Limit", "Rate-Limit-Remaining", "Rate-Limit-Reset", "Retry-After"} {
		if v := res.Header.Get(h); v != "" {
			f.Headers[h] = v
		}
	}
	f.Response, err = redact(raw, secrets)
	return f, err
}

// noAnswer gives an error when f does not show what the provider decided.
// Midtrans also puts its status code in the body of an HTTP 200.
func noAnswer(f fixture) error {
	var body struct {
		Code string `json:"status_code"`
	}
	// A body that is not an object has no code of its own.
	_ = json.Unmarshal(f.raw, &body)
	code, _ := strconv.Atoi(body.Code)
	code = max(code, f.StatusCode)
	if f.Error == "" && code < 500 && !slices.Contains([]int{http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooManyRequests}, code) {
		return nil
	}
	return fmt.Errorf("no clear answer from %s: HTTP %d %s %.300s", f.URL, f.StatusCode, f.Error, f.Response)
}

// ask is send for a question about a payment. Only 2xx and 404 answer it, so a
// failed question never looks like a payment that does not exist.
func ask(ctx context.Context, client *http.Client, c call, secrets []string, gap time.Duration) (fixture, error) {
	f, err := send(ctx, client, c, secrets, gap)
	if err == nil {
		err = noAnswer(f)
	}
	if err == nil && f.StatusCode/100 != 2 && f.StatusCode != http.StatusNotFound {
		err = fmt.Errorf("%s refused the question: HTTP %d %.300s", f.URL, f.StatusCode, f.Response)
	}
	return f, err
}

// created reports whether the provider accepted the payment. Midtrans and DOKU
// answer HTTP 200 and put the real result in the body.
func created(f fixture) bool {
	var r struct {
		Code string `json:"status_code"`
		OVO  struct {
			Status string `json:"status"`
		} `json:"ovo_payment"`
	}
	// A body that is not an object has no result of its own.
	_ = json.Unmarshal(f.Response, &r)
	return f.Error == "" && f.StatusCode/100 == 2 && (r.Code == "" || strings.HasPrefix(r.Code, "2")) && r.OVO.Status != "FAILED"
}

// save never replaces a result. The fixtures are not in git, so an overwritten
// one is gone. A second result gets the time in its name.
func save(path string, f any) error {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	const flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	file, err := os.OpenFile(path, flags, 0o644)
	if errors.Is(err, fs.ErrExist) {
		path = strings.TrimSuffix(path, ".json") + time.Now().UTC().Format("-20060102T150405.000") + ".json"
		file, err = os.OpenFile(path, flags, 0o644)
	}
	if err != nil {
		return err
	}
	if _, err := file.Write(out.Bytes()); err != nil {
		return errors.Join(err, file.Close())
	}
	fmt.Println("saved", path)
	return file.Close()
}

func main() {
	log.SetFlags(0)
	if len(os.Args) < 3 || !slices.Contains([]string{"create", "duplicate", "lost", "cancel", "refund", "refund-lost", "verify"}, os.Args[1]) {
		log.Fatal(usage)
	}
	p, err := findProvider(os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	methods := os.Args[3:]
	if len(methods) == 0 {
		methods = p.methods
	}
	for _, m := range methods {
		if !slices.Contains(p.methods, m) {
			log.Fatalf("%s does not support %q here\n%s", p.name, m, usage)
		}
	}
	secrets, err := p.secrets()
	if err != nil {
		log.Fatal(err)
	}
	client := &http.Client{Timeout: p.timeout}
	switch os.Args[1] {
	case "duplicate":
		runDuplicate(client, p, secrets, methods)
		return
	case "lost":
		runLost(client, p, secrets, methods)
		return
	case "cancel":
		runCancel(client, p, secrets, methods)
		return
	case "refund":
		runRefund(client, p, secrets, methods)
		return
	case "refund-lost":
		runLostRefund(client, p, secrets, methods)
		return
	case "verify":
		runVerify(client, p, secrets)
		return
	}

	failed := false
	for _, m := range methods {
		c := p.build(p.host, secrets, m, "f1-"+m+"-"+rand.Text())
		f, err := send(context.Background(), client, c, secrets, requestGap)
		if err != nil {
			log.Fatal(err)
		}
		path := filepath.Join(fixtureDir, p.name, "create-"+m+".json")
		if err := save(path, f); err != nil {
			log.Fatal(err)
		}
		result := "created"
		if !created(f) {
			result, failed = "FAILED", true
		}
		fmt.Println(p.name, m, result, f.StatusCode)
	}
	if failed {
		os.Exit(1)
	}
}

func runDuplicate(client *http.Client, p provider, secrets, methods []string) {
	if p.status == nil {
		log.Fatalf("duplicate does not support %s yet", p.name)
	}
	for _, m := range methods {
		for _, s := range scenarios {
			d, err := worst(context.Background(), client, p, secrets, m, s, requestGap)
			if err != nil {
				log.Fatal(err)
			}
			path := filepath.Join(fixtureDir, p.name, "duplicate-"+m+"-"+s.Name+".json")
			if err := save(path, d); err != nil {
				log.Fatal(err)
			}
			fmt.Printf("%s %s %s rounds=%v creates=%q final=%v found=%s\n", p.name, m, s.Name, d.PaymentsPerRound, d.CreatedPayments, d.FinalStatus, d.FoundByReference)
		}
	}
}

func runLost(client *http.Client, p provider, secrets, methods []string) {
	if p.find == nil {
		log.Fatalf("lost does not support %s yet", p.name)
	}
	in, err := inboxFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	for _, m := range methods {
		l, err := lost(context.Background(), client, p, secrets, m, payInSandbox, in, lostWaits)
		if err != nil {
			log.Fatal(err)
		}
		path := filepath.Join(fixtureDir, p.name, "lost-"+m+".json")
		if err := save(path, l); err != nil {
			log.Fatal(err)
		}
		for _, f := range []lostFlow{l.Paid, l.Expired} {
			for _, s := range f.Lookups {
				fmt.Printf("%s %s %s %s after %.1fs statuses=%q same=%t\n", p.name, m, s.Phase, s.Lookup, s.SecondsAfterCreate, s.Statuses, s.SamePayment)
			}
			for _, h := range f.Webhooks {
				accepted := "unknown"
				if h.ChangedBytesAccepted != nil {
					accepted = fmt.Sprint(*h.ChangedBytesAccepted)
				}
				fmt.Printf("%s %s webhook %s after %.0fs same=%t signature=%s changed bytes accepted=%s/%d\n", p.name, m, h.Status, h.SecondsAfterCreate, h.SamePayment, h.SignatureCheck, accepted, h.Bytes)
			}
		}
		fmt.Println(p.name, m, "not paid:", l.Paid.NotPaid)
	}
}

// runVerify checks every stored webhook again and makes no payment.
func runVerify(client *http.Client, p provider, secrets []string) {
	if p.verify == nil {
		log.Fatalf("verify does not support %s yet", p.name)
	}
	list, err := ownInbox{list: listInCompose}.find(context.Background(), client, "")
	if err != nil {
		log.Fatal(err)
	}
	if err := verifyAll(p, secrets, list); err != nil {
		log.Fatal(err)
	}
}

func verifyAll(p provider, secrets []string, list []received) error {
	checked, failed := 0, 0
	for _, r := range list {
		if r.provider != p.name {
			continue
		}
		checked++
		h, err := readWebhook(p, secrets, lostFlow{}, r)
		if err != nil {
			return fmt.Errorf("%s: %w", r.id, err)
		}
		accepted := "unknown"
		if h.ChangedBytesAccepted != nil {
			accepted = fmt.Sprint(*h.ChangedBytesAccepted)
		} else {
			failed++
		}
		fmt.Printf("%s %s %s signature=%s changed bytes accepted=%s/%d\n", p.name, r.id, h.Status, h.SignatureCheck, accepted, h.Bytes)
	}
	if checked == 0 {
		return fmt.Errorf("the inbox holds no webhook from %s", p.name)
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d webhooks did not pass", failed, checked)
	}
	return nil
}

func runLostRefund(client *http.Client, p provider, secrets, methods []string) {
	pay, w := payForRefunds(client, p, secrets)
	ctx := context.Background()
	for _, m := range methods {
		var rounds []lostRefund
		for range 3 {
			r, err := loseRefund(ctx, client, p, secrets, m, pay(m), w)
			if err != nil {
				log.Fatal(m, ": ", err)
			}
			rounds = append(rounds, r)
			for _, l := range r.Lists {
				fmt.Printf("%s %s list %s after %.1fs lost=%q other=%q\n", p.name, m, l.Phase, l.SecondsAfterRefund, l.Lost, l.Other)
			}
			fmt.Println(p.name, m, "other refund", r.Other.StatusCode, string(r.Other.Response), "returned", r.Returned)
		}
		if err := save(filepath.Join(fixtureDir, p.name, "refund-"+m+"-lost.json"), rounds); err != nil {
			log.Fatal(err)
		}
	}
}

// payForRefunds returns a function that gives the ID of a paid payment.
func payForRefunds(client *http.Client, p provider, secrets []string) (func(method string) string, waits) {
	// shortcut: no Midtrans, add it when its sandbox can pay a refundable method.
	if p.refunds == nil {
		log.Fatalf("%s has no refunds here yet", p.name)
	}
	w := waits{gap: requestGap, poll: 2 * time.Second, tries: 15}
	paid := map[string]string{}
	return func(method string) string {
		if id := paid[method]; id != "" {
			return id
		}
		pw := w
		if p.refunds.onePayment {
			pw.tries = 60 // about 3 minutes for a person to pay
		}
		id, err := paidPayment(context.Background(), client, p, secrets, method, pw)
		if err != nil {
			log.Fatal(method, ": ", err)
		}
		if p.refunds.onePayment {
			paid[method] = id
		}
		return id
	}, w
}

func runRefund(client *http.Client, p provider, secrets, methods []string) {
	pay, w := payForRefunds(client, p, secrets)
	ctx := context.Background()
	for _, m := range methods {
		for _, s := range p.refunds.scenarios {
			var worst refundFixture
			var counts []int
			for range s.Rounds {
				r, err := refund(ctx, client, p, secrets, m, pay(m), s, w)
				if err != nil {
					log.Fatal(m, ": ", err)
				}
				if len(counts) == 0 || r.Returned > worst.Returned {
					worst = r
				}
				counts = append(counts, r.Returned)
			}
			worst.ReturnedPerRound = counts
			path := filepath.Join(fixtureDir, p.name, "refund-"+m+"-"+s.Name+".json")
			if err := save(path, worst); err != nil {
				log.Fatal(err)
			}
			var codes []int
			for _, f := range worst.Refunds {
				codes = append(codes, f.StatusCode)
			}
			excess := 0
			if worst.Excess != nil {
				excess = worst.Excess.StatusCode
			}
			fmt.Println(p.name, m, s.Name, "refund codes", codes, "returned", counts, "excess", excess)
		}
	}
}
