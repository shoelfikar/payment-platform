package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shoelfikar/payment-platform/internal/dropproxy"
)

// lostFixture follows two payments whose create response never arrived. One is
// paid and the other is left to expire. Expired is empty for a method whose
// expiry cannot be shortened.
type lostFixture struct {
	Paid    lostFlow `json:"paid"`
	Expired lostFlow `json:"expired,omitzero"`
}

type lostFlow struct {
	Create  fixture  `json:"create"`
	Dropped dropped  `json:"dropped"`
	NotPaid string   `json:"not_paid,omitempty"`
	Lookups []search `json:"lookups"`
	// Webhooks is filled when an inbox is set, see inboxFromEnv.
	Webhooks []webhook `json:"webhooks,omitempty"`

	reference string
	id        string // the ID in a lookup answer, known from the proxy or from us
}

// dropped is the answer that only the proxy saw.
type dropped struct {
	At         time.Time       `json:"at"`
	StatusCode int             `json:"status_code"`
	Response   json.RawMessage `json:"response"`

	raw []byte // before redaction, never saved
}

type search struct {
	// Phase is before_create, created, paid or expired.
	Phase              string   `json:"phase"`
	Lookup             string   `json:"lookup"`
	SecondsAfterCreate float64  `json:"seconds_after_create"`
	Statuses           []string `json:"statuses"`
	// SamePayment is true when the answer holds the ID that the proxy saw.
	SamePayment bool    `json:"same_payment"`
	Answer      fixture `json:"answer"`
}

type waits struct {
	gap    time.Duration
	expiry time.Duration // from create until the payment has expired
	poll   time.Duration
	tries  int
	// Webhooks have their own pace, because webhook.site has a low limit.
	hookPoll  time.Duration
	hookTries int
}

var lostWaits = waits{gap: requestGap, expiry: 62 * time.Second, poll: 5 * time.Second, tries: 12, hookPoll: 15 * time.Second, hookTries: 5}

var errNoSimulator = errors.New("no working simulator for this method")

type payFunc func(ctx context.Context, client *http.Client, p provider, secrets []string, method, id string, created []byte) error

// payInSandbox pays with what the customer would have seen on the screen.
func payInSandbox(ctx context.Context, client *http.Client, p provider, secrets []string, method, id string, created []byte) error {
	if p.pay != nil {
		// Xendit simulates QRIS and VA only.
		switch method {
		case "ovo":
			return nil // the sandbox approves it without a phone
		case "dana", "shopeepay":
			return payWallet(ctx, client, created)
		}
		f, err := send(ctx, client, p.pay(p.host, secrets, id), secrets, requestGap)
		if err == nil && f.StatusCode != http.StatusOK {
			err = fmt.Errorf("simulated payment answered HTTP %d", f.StatusCode)
		}
		return err
	}
	var r struct {
		VA []struct {
			Number string `json:"va_number"`
		} `json:"va_numbers"`
		DokuVA struct {
			Number string `json:"virtualAccountNo"`
		} `json:"virtualAccountData"`
		DokuLink string `json:"webRedirectUrl"`
	}
	if err := json.Unmarshal(created, &r); err != nil {
		return err
	}
	if p.name == "doku" {
		// Its simulators are web pages only, so a person has to pay.
		fmt.Fprintln(os.Stderr, "PAY NOW:", method, strings.TrimSpace(r.DokuVA.Number)+r.DokuLink)
		return nil
	}
	// The QRIS simulator answers "merchant not found" for this account.
	if len(r.VA) == 0 || len(r.VA[0].Number) < 6 {
		return errNoSimulator
	}
	number := r.VA[0].Number
	form := url.Values{"company_code": {number[:5]}, "customer_number": {number[5:]}, "customer_name": {"x"}, "currency_code": {"IDR"}, "total_amount": {fmt.Sprintf("%d.00", amount)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://simulator.sandbox.midtrans.com/bca/va/payment", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	page, err := io.ReadAll(res.Body)
	if err == nil && !simulatorPaid(page) {
		err = fmt.Errorf("the simulator refused the payment, HTTP %d", res.StatusCode)
	}
	return err
}

// simulatorPaid reads the result page. A refused payment says "unsuccessful".
func simulatorPaid(page []byte) bool {
	return strings.Contains(string(page), `<strong class="success">successful</strong>`)
}

// loser sends calls through a proxy that throws the answers away.
type loser struct {
	host, proxyURL string
	records        chan dropproxy.Record
	server         *http.Server
}

func newLoser(host string) (*loser, error) {
	target, err := url.Parse(host)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	l := &loser{host: host, proxyURL: "http://" + listener.Addr().String(), records: make(chan dropproxy.Record, 1)}
	l.server = &http.Server{Handler: dropproxy.New(target, func(r dropproxy.Record) { l.records <- r }), ReadHeaderTimeout: 10 * time.Second}
	go l.server.Serve(listener) //nolint:errcheck // it always ends with ErrServerClosed
	return l, nil
}

// send returns what the caller saw and what the provider answered. The call
// must use proxyURL as its host.
func (l *loser) send(ctx context.Context, client *http.Client, c call, secrets []string, gap time.Duration) (fixture, dropped, error) {
	if c.snap != nil {
		// The proxy would throw the token away too.
		c.snap.tokenURL = strings.Replace(c.snap.tokenURL, l.proxyURL, l.host, 1)
	}
	f, err := send(ctx, client, c, secrets, gap)
	if err != nil {
		return f, dropped{}, err
	}
	f.URL = strings.ReplaceAll(f.URL, l.proxyURL, l.host)
	f.Error = strings.ReplaceAll(f.Error, l.proxyURL, l.host)
	if f.StatusCode != 0 {
		return f, dropped{}, fmt.Errorf("the response was not lost, HTTP %d", f.StatusCode)
	}
	// The proxy records before it cuts the connection, so a missing record means
	// that the provider had not answered yet.
	select {
	case r := <-l.records:
		d := dropped{At: r.At, StatusCode: r.StatusCode, raw: []byte(r.Body)}
		d.Response, err = redact(d.raw, secrets)
		return f, d, err
	default:
		return f, dropped{}, fmt.Errorf("the provider gave no answer to lose: %s", f.Error)
	}
}

func lost(ctx context.Context, client *http.Client, p provider, secrets []string, method string, pay payFunc, in inbox, w waits) (lostFixture, error) {
	var out lostFixture
	proxy, err := newLoser(p.host)
	if err != nil {
		return out, err
	}
	defer proxy.server.Close()

	// find runs every lookup once and returns the statuses of the first.
	find := func(f *lostFlow, phase string) ([]string, error) {
		var first []string
		for i, l := range p.find {
			answer, err := ask(ctx, client, l.build(p.host, secrets, f.reference), secrets, w.gap)
			if err != nil {
				return nil, err
			}
			s := search{Phase: phase, Lookup: l.name, Statuses: statuses(answer.raw), Answer: answer}
			if !f.Create.SentAt.IsZero() {
				s.SecondsAfterCreate = answer.SentAt.Sub(f.Create.SentAt).Seconds()
			}
			s.SamePayment = f.id != "" && strings.Contains(string(answer.raw), f.id)
			if i == 0 {
				first = s.Statuses
			}
			f.Lookups = append(f.Lookups, s)
		}
		return first, nil
	}

	create := func(f *lostFlow, expire bool) error {
		f.reference = "f1-" + method + "-" + rand.Text()
		if _, err := find(f, "before_create"); err != nil {
			return err
		}
		c := p.build(proxy.proxyURL, secrets, method, f.reference)
		if expire {
			p.expireSoon(c.body)
		}
		if in != nil && p.notifyHeader != "" {
			c.headers = map[string]string{p.notifyHeader: in.address(p.name)}
		}
		var err error
		if f.Create, f.Dropped, err = proxy.send(ctx, client, c, secrets, w.gap); err != nil {
			return err
		}
		f.id, _ = payment(fixture{raw: f.Dropped.raw})
		if f.id == "" {
			return fmt.Errorf("the provider made no payment, HTTP %d", f.Dropped.StatusCode)
		}
		if p.statusByExternalID {
			f.id = f.Create.ExternalID
		}
		_, err = find(f, "created")
		return err
	}

	expires := !slices.Contains(p.fixedExpiry, method)
	if expires {
		if err := create(&out.Expired, true); err != nil {
			return out, err
		}
	}
	if err := create(&out.Paid, false); err != nil {
		return out, err
	}

	switch err := pay(ctx, client, p, secrets, method, out.Paid.id, out.Paid.Dropped.raw); {
	case errors.Is(err, errNoSimulator):
		out.Paid.NotPaid = err.Error()
	case err != nil:
		return out, err
	default:
		if err := untilChanged(&out.Paid, "paid", find, w); err != nil {
			return out, err
		}
	}

	if in != nil {
		if err := awaitWebhooks(ctx, client, in, p, secrets, &out.Paid, out.Paid.NotPaid == "", w); err != nil {
			return out, err
		}
	}

	if !expires {
		return out, nil
	}
	time.Sleep(time.Until(out.Expired.Create.SentAt.Add(w.expiry)))
	if err := untilChanged(&out.Expired, "expired", find, w); err != nil || in == nil {
		return out, err
	}
	return out, awaitWebhooks(ctx, client, in, p, secrets, &out.Expired, true, w)
}

// untilChanged repeats the lookups, because a provider may need time to change
// the status. It keeps every answer.
func untilChanged(f *lostFlow, phase string, find func(*lostFlow, string) ([]string, error), w waits) error {
	for range w.tries {
		now, err := find(f, phase)
		if err != nil {
			return err
		}
		if len(now) > 0 && now[0] != "REQUIRES_ACTION" && now[0] != "PENDING" && now[0] != "pending" {
			return nil
		}
		time.Sleep(w.poll)
	}
	return nil // the fixture shows that the status never changed
}

// statuses reads the payments in a lookup answer. No payment gives none.
func statuses(raw []byte) []string {
	var r struct {
		Midtrans string `json:"transaction_status"`
		Data     []struct {
			Status string `json:"status"`
		} `json:"data"`
		Doku struct {
			Status string `json:"status"`
		} `json:"transaction"`
	}
	// A body that is not an object holds no payment.
	_ = json.Unmarshal(raw, &r)
	out := []string{}
	if one := r.Midtrans + r.Doku.Status; one != "" {
		out = append(out, one)
	}
	for _, d := range r.Data {
		out = append(out, d.Status)
	}
	return out
}
