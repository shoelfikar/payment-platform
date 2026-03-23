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
	"strconv"
	"strings"
	"sync"
	"time"
)

// refundAPI is how one provider sends and lists refunds.
type refundAPI struct {
	// excess is more than what is left after the refunds of one scenario.
	amount, excess int
	scenarios      []scenario
	// onePayment uses one payment for everything, because a person has to pay it.
	onePayment bool
	create     func(host string, secrets []string, method, paymentID, reference string, amount int) call
	list       func(host string, secrets []string, paymentID string) call
}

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

// DOKU also reads the X-EXTERNAL-ID, so its burst runs with and without it.
var dokuRefundScenarios = append(refundScenarios[:len(refundScenarios):len(refundScenarios)],
	scenario{Name: "concurrent-key", Copies: 5, Concurrent: true, IdempotencyKey: true, Rounds: 3})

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
		Doku []struct {
			Reference string `json:"partnerRefundNo"`
			Status    string `json:"refundStatus"`
			Amount    struct {
				Value string `json:"value"`
			} `json:"refundAmount"`
		} `json:"refundHistory"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, err
	}
	for _, d := range wrapped.Doku {
		value, err := strconv.ParseFloat(d.Amount.Value, 64)
		if err != nil {
			return nil, err
		}
		// SNAP calls a finished refund 00. Another code stays as it is.
		if d.Status == "00" {
			d.Status = "SUCCEEDED"
		}
		wrapped.Data = append(wrapped.Data, refundEntry{d.Reference, d.Status, int(value)})
	}
	return wrapped.Data, nil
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

// accepted counts the refunds that the provider made, by its own IDs. A repeated
// request may get the refund of the first one.
func accepted(answers []fixture) int {
	ids := map[string]bool{}
	for _, f := range answers {
		var r struct {
			Xendit string `json:"refund_id"`
			Doku   string `json:"refundNo"`
		}
		// A refusal without an object names no refund.
		_ = json.Unmarshal(f.raw, &r)
		if id := r.Xendit + r.Doku; id != "" && f.StatusCode/100 == 2 {
			ids[id] = true
		}
	}
	return len(ids)
}

func xenditRefund(host string, secrets []string, _, paymentID, reference string, amount int) call {
	return call{url: host + "/v3/refunds", headers: xenditVersion, user: secrets[0], body: map[string]any{
		"reference_id": reference,
		"payment_id":   paymentID,
		"amount":       amount,
		"reason":       "REQUESTED_BY_CUSTOMER",
	}}
}

func xenditRefunds(host string, secrets []string, paymentID string) call {
	return call{url: host + "/v3/refunds?payment_id=" + paymentID, headers: xenditVersion, user: secrets[0]}
}

// https://developers.doku.com/accept-payments/direct-api/snap/integration-guide/e-wallet/dana
func dokuRefund(host string, secrets []string, method, paymentID, reference string, amount int) call {
	return call{url: host + "/direct-debit/core/v1/debit/refund", snap: dokuSnap(host, secrets), body: map[string]any{
		"originalPartnerReferenceNo": paymentID,
		"partnerRefundNo":            reference,
		"refundAmount":               map[string]any{"value": fmt.Sprintf("%d.00", amount), "currency": "IDR"},
		"reason":                     "Requested by customer",
		"additionalInfo":             map[string]any{"channel": dokuWallets[method]},
	}}
}

// dokuRefunds uses the SNAP status API, because the other one shows only the
// last refund and not our reference.
func dokuRefunds(host string, secrets []string, paymentID string) call {
	return call{url: host + "/orders/v1.0/debit/status", snap: dokuSnap(host, secrets), body: map[string]any{
		"originalPartnerReferenceNo": paymentID,
		"serviceCode":                "55",
	}}
}

// refund sends one refund reference several times against a paid payment.
func refund(ctx context.Context, client *http.Client, p provider, secrets []string, method, paymentID string, s scenario, w waits) (refundFixture, error) {
	out := refundFixture{Scenario: s, Paid: amount, RefundAmount: p.refunds.amount}
	reference := "f1-refund-" + rand.Text()
	c := p.refunds.create(p.host, secrets, method, paymentID, reference, p.refunds.amount)
	if s.IdempotencyKey && c.snap != nil {
		c.snap.externalID = rand.Text()
	} else if s.IdempotencyKey {
		c.headers = maps.Clone(c.headers)
		c.headers["Idempotency-Key"] = rand.Text()
	}
	// settle waits until every accepted refund is in the list and none is pending.
	settle := func() error {
		for _, f := range out.Refunds {
			if err := noAnswer(f); err != nil {
				return err
			}
		}
		want := max(1, accepted(out.Refunds))
		var list []refundEntry
		for range w.tries {
			f, err := ask(ctx, client, p.refunds.list(p.host, secrets, paymentID), secrets, w.gap)
			if err != nil {
				return err
			}
			if list, err = readRefunds(f.raw); err != nil {
				return fmt.Errorf("refund list, HTTP %d: %w", f.StatusCode, err)
			}
			listed, pending := 0, false
			for _, r := range list {
				if r.Reference == reference {
					listed++
				}
				pending = pending || r.Status == "PENDING"
			}
			if listed >= want && !pending {
				out.Lists = append(out.Lists, f)
				out.Returned = returned(list, reference)
				return nil
			}
			time.Sleep(w.poll)
		}
		return fmt.Errorf("a refund is pending or missing, %d accepted: %+v", want, list)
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
	f, err := send(ctx, client, p.refunds.create(p.host, secrets, method, paymentID, "f1-refund-"+rand.Text(), p.refunds.excess), secrets, w.gap)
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

func loseRefund(ctx context.Context, client *http.Client, p provider, secrets []string, method, paymentID string, w waits) (lostRefund, error) {
	out := lostRefund{Paid: amount, RefundAmount: p.refunds.amount}
	proxy, err := newLoser(p.host)
	if err != nil {
		return out, err
	}
	defer proxy.server.Close()
	reference, other := "f1-refund-"+rand.Text(), "f1-refund-"+rand.Text()

	read := func(phase string, gap time.Duration) (refundList, []refundEntry, error) {
		l := refundList{Phase: phase}
		var err error
		if l.Answer, err = ask(ctx, client, p.refunds.list(p.host, secrets, paymentID), secrets, gap); err != nil {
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
	out.Refund, out.Dropped, err = proxy.send(ctx, client, p.refunds.create(proxy.proxyURL, secrets, method, paymentID, reference, p.refunds.amount), secrets, 0)
	wg.Wait()
	if err := errors.Join(err, duringErr); err != nil {
		return out, err
	}
	if out.Dropped.StatusCode != http.StatusOK {
		return out, fmt.Errorf("the lost refund was refused, HTTP %d: %s", out.Dropped.StatusCode, out.Dropped.Response)
	}
	// No gap here, because a refund is pending for about a second.
	if out.Other, err = send(ctx, client, p.refunds.create(p.host, secrets, method, paymentID, other, p.refunds.amount), secrets, 0); err != nil {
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
	reference := "f1-" + method + "-" + rand.Text()
	created, err := send(ctx, client, p.build(p.host, secrets, method, reference), secrets, w.gap)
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
	if p.statusByReference {
		id = reference
	}
	for range w.tries {
		f, err := send(ctx, client, p.status(p.host, secrets, id), secrets, w.gap)
		if err != nil {
			return "", err
		}
		var r struct {
			Status  string `json:"status"`
			Payment string `json:"latest_payment_id"`
			Doku    struct {
				Status string `json:"status"`
			} `json:"transaction"`
		}
		if err := json.Unmarshal(f.raw, &r); err != nil {
			return "", err
		}
		// A QRIS payment can succeed a moment before its payment ID appears.
		if r.Status == "SUCCEEDED" && r.Payment != "" {
			return r.Payment, nil
		}
		// DOKU refunds by our own reference.
		if r.Doku.Status == "SUCCESS" {
			return reference, nil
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
