package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	refundAmount = 3000
	// Two refunds leave 4000 of the payment, so this one must be refused.
	excessAmount = 5000
)

// A retry is sent after the first refund is final, because Xendit refuses it
// before that.
var refundScenarios = []scenario{
	{Name: "sequential", Copies: 2, Rounds: 1},
	{Name: "sequential-key", Copies: 2, IdempotencyKey: true, Rounds: 1},
	{Name: "concurrent", Copies: 5, Concurrent: true, Rounds: 3},
}

type refundFixture struct {
	Scenario scenario `json:"scenario"`
	// ReturnedPerRound is the money that went back for one reference. The rest
	// of the fixture is the round that returned the most.
	ReturnedPerRound []int     `json:"returned_per_round"`
	Paid             int       `json:"paid"`
	RefundAmount     int       `json:"refund_amount"`
	Returned         int       `json:"returned"`
	Refunds          []fixture `json:"refunds"`
	// Lists holds the provider's own list after each refund became final.
	Lists []fixture `json:"lists"`
	// Excess asks for more than what is left, with a new reference.
	Excess *fixture `json:"excess,omitempty"`
}

type refundEntry struct {
	Reference string `json:"reference_id"`
	Status    string `json:"status"`
	Amount    int    `json:"amount"`
}

func readRefunds(raw []byte) ([]refundEntry, error) {
	var list []refundEntry
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	var wrapped struct {
		Data []refundEntry `json:"data"`
	}
	err := json.Unmarshal(raw, &wrapped)
	return wrapped.Data, err
}

// returned adds up what went back for one reference.
func returned(list []refundEntry, reference string) int {
	sum := 0
	for _, r := range list {
		if r.Reference == reference && r.Status == "SUCCEEDED" {
			sum += r.Amount
		}
	}
	return sum
}

func xenditRefund(host, key, paymentID, reference string, amount int) call {
	return call{url: host + "/v3/refunds", headers: xenditVersion, user: key, body: map[string]any{
		"reference_id": reference,
		"payment_id":   paymentID,
		"amount":       amount,
		"reason":       "REQUESTED_BY_CUSTOMER",
	}}
}

// refund sends one refund reference several times against a paid payment.
func refund(ctx context.Context, client *http.Client, host, key, paymentID string, s scenario, w waits) (refundFixture, error) {
	out := refundFixture{Scenario: s, Paid: amount, RefundAmount: refundAmount}
	secrets := []string{key}
	reference := "f1-refund-" + rand.Text()
	c := xenditRefund(host, key, paymentID, reference, refundAmount)
	if s.IdempotencyKey {
		c.headers = maps.Clone(c.headers)
		c.headers["Idempotency-Key"] = rand.Text()
	}
	// settle waits until no refund is pending.
	settle := func() error {
		var list []refundEntry
		for range w.tries {
			f, err := send(ctx, client, call{url: host + "/v3/refunds?payment_id=" + paymentID, headers: xenditVersion, user: key}, secrets, w.gap)
			if err != nil {
				return err
			}
			if list, err = readRefunds(f.raw); err != nil {
				return fmt.Errorf("refund list, HTTP %d: %w", f.StatusCode, err)
			}
			pending := len(list) == 0
			for _, r := range list {
				pending = pending || r.Status == "PENDING"
			}
			if !pending {
				out.Lists = append(out.Lists, f)
				out.Returned = returned(list, reference)
				return nil
			}
			time.Sleep(w.poll)
		}
		return fmt.Errorf("a refund is still pending: %+v", list)
	}

	if s.Concurrent {
		time.Sleep(time.Duration(s.Copies-1) * w.gap)
		out.Refunds = make([]fixture, s.Copies)
		errs := make([]error, s.Copies)
		var wg sync.WaitGroup
		for i := range s.Copies {
			wg.Go(func() { out.Refunds[i], errs[i] = send(ctx, client, c, secrets, w.gap) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return out, err
		}
		return out, settle()
	}
	for range s.Copies {
		f, err := send(ctx, client, c, secrets, w.gap)
		if err != nil {
			return out, err
		}
		out.Refunds = append(out.Refunds, f)
		if len(out.Refunds) == 1 && f.StatusCode != http.StatusOK {
			return out, fmt.Errorf("the first refund was refused, HTTP %d: %s", f.StatusCode, f.Response)
		}
		if err := settle(); err != nil {
			return out, err
		}
	}
	f, err := send(ctx, client, xenditRefund(host, key, paymentID, "f1-refund-"+rand.Text(), excessAmount), secrets, w.gap)
	out.Excess = &f
	return out, err
}

// lostRefund follows a refund whose answer never arrived.
type lostRefund struct {
	Paid         int     `json:"paid"`
	RefundAmount int     `json:"refund_amount"`
	Refund       fixture `json:"refund"`
	Dropped      dropped `json:"dropped"`
	// Other is a refund with its own reference, sent right after the lost one.
	Other fixture      `json:"other"`
	Lists []refundList `json:"lists"`
	// Returned is the money that went back for the lost reference.
	Returned int `json:"returned"`
}

type refundList struct {
	// Phase is before, during, after or final.
	Phase              string  `json:"phase"`
	SecondsAfterRefund float64 `json:"seconds_after_refund"`
	// Lost and Other are statuses. Empty means not in the list.
	Lost   string  `json:"lost"`
	Other  string  `json:"other"`
	Answer fixture `json:"answer"`
}

func loseRefund(ctx context.Context, client *http.Client, host, key, paymentID string, w waits) (lostRefund, error) {
	out := lostRefund{Paid: amount, RefundAmount: refundAmount}
	secrets := []string{key}
	proxy, err := newLoser(host)
	if err != nil {
		return out, err
	}
	defer proxy.server.Close()
	reference, other := "f1-refund-"+rand.Text(), "f1-refund-"+rand.Text()

	read := func(phase string, gap time.Duration) (refundList, []refundEntry, error) {
		l := refundList{Phase: phase}
		var err error
		if l.Answer, err = send(ctx, client, call{url: host + "/v3/refunds?payment_id=" + paymentID, headers: xenditVersion, user: key}, secrets, gap); err != nil {
			return l, nil, err
		}
		list, err := readRefunds(l.Answer.raw)
		if err != nil {
			return l, nil, fmt.Errorf("refund list, HTTP %d: %w", l.Answer.StatusCode, err)
		}
		for _, r := range list {
			switch r.Reference {
			case reference:
				l.Lost = r.Status
			case other:
				l.Other = r.Status
			}
		}
		return l, list, nil
	}

	before, _, err := read("before", w.gap)
	if err != nil {
		return out, err
	}
	// This list is read while the provider still works on the refund.
	var during refundList
	var duringErr error
	var wg sync.WaitGroup
	time.Sleep(w.gap)
	wg.Go(func() { during, _, duringErr = read("during", w.gap/8) })
	out.Refund, out.Dropped, err = proxy.send(ctx, client, xenditRefund(proxy.proxyURL, key, paymentID, reference, refundAmount), secrets, 0)
	wg.Wait()
	if err := errors.Join(err, duringErr); err != nil {
		return out, err
	}
	if out.Dropped.StatusCode != http.StatusOK {
		return out, fmt.Errorf("the lost refund was refused, HTTP %d: %s", out.Dropped.StatusCode, out.Dropped.Response)
	}
	// No gap here, because a refund is pending for about a second.
	if out.Other, err = send(ctx, client, xenditRefund(host, key, paymentID, other, refundAmount), secrets, 0); err != nil {
		return out, err
	}
	after, _, err := read("after", 0)
	if err != nil {
		return out, err
	}
	out.Lists = []refundList{before, during, after}
	for range w.tries {
		time.Sleep(w.poll)
		l, list, err := read("final", w.gap)
		if err != nil {
			return out, err
		}
		if l.Lost != "" && l.Lost != "PENDING" && l.Other != "PENDING" {
			out.Lists, out.Returned = append(out.Lists, l), returned(list, reference)
			for i := range out.Lists {
				out.Lists[i].SecondsAfterRefund = out.Lists[i].Answer.SentAt.Sub(out.Refund.SentAt).Seconds()
			}
			return out, nil
		}
	}
	return out, errors.New("the lost refund never became final")
}

// paidPayment creates and pays a payment, and returns the ID that refunds need.
func paidPayment(ctx context.Context, client *http.Client, p provider, secrets []string, method string, w waits) (string, error) {
	created, err := send(ctx, client, p.build(p.host, secrets, method, "f1-"+method+"-"+rand.Text()), secrets, w.gap)
	if err != nil {
		return "", err
	}
	id, _ := payment(created)
	if id == "" {
		return "", fmt.Errorf("no payment, HTTP %d", created.StatusCode)
	}
	if err := payInSandbox(ctx, client, p, secrets, method, id, created.raw); err != nil {
		return "", err
	}
	for range w.tries {
		f, err := send(ctx, client, p.status(p.host, secrets, id), secrets, w.gap)
		if err != nil {
			return "", err
		}
		var r struct {
			Status  string `json:"status"`
			Payment string `json:"latest_payment_id"`
		}
		if err := json.Unmarshal(f.raw, &r); err != nil {
			return "", err
		}
		// A QRIS payment can succeed a moment before its payment ID appears.
		if r.Status == "SUCCEEDED" && r.Payment != "" {
			return r.Payment, nil
		}
		time.Sleep(w.poll)
	}
	return "", errors.New("the payment never succeeded")
}

var (
	walletCallback  = regexp.MustCompile(`fetch\('(https://[^']+)'`)
	walletReference = regexp.MustCompile(`'connector_reference_id': '([^']+)'`)
)

// payWallet does what the button on Xendit's test wallet page does.
func payWallet(ctx context.Context, client *http.Client, created []byte) error {
	var r struct {
		Actions []struct {
			Value string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(created, &r); err != nil {
		return err
	}
	for _, a := range r.Actions {
		if !strings.HasPrefix(a.Value, "https://") {
			continue
		}
		page, err := fetch(ctx, client, http.MethodGet, a.Value, "")
		if err != nil {
			return err
		}
		target, body, err := walletRequest(page)
		if err != nil {
			return err
		}
		answer, err := fetch(ctx, client, http.MethodPost, target, body)
		if err == nil && !strings.Contains(string(answer), `"SUCC`) {
			err = errors.New("the test wallet refused the payment")
		}
		return err
	}
	return errors.New("no wallet page")
}

func walletRequest(page []byte) (target, body string, err error) {
	m := walletCallback.FindSubmatch(page)
	if m == nil {
		return "", "", errors.New("no payment button on the wallet page")
	}
	target = string(m[1])
	u, err := url.Parse(target)
	if err != nil {
		return "", "", err
	}
	if !strings.HasSuffix(u.Host, ".xendit.co") {
		return "", "", fmt.Errorf("the wallet page points to %s", u.Host)
	}
	if ref := walletReference.FindSubmatch(page); ref != nil {
		raw, err := json.Marshal(map[string]string{"connector_reference_id": string(ref[1])})
		return target, string(raw), err
	}
	return target, "", nil
}

func fetch(ctx context.Context, client *http.Client, method, target, body string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode != http.StatusOK {
		err = fmt.Errorf("HTTP %d from the wallet page", res.StatusCode)
	}
	return raw, err
}
