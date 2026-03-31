package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// scenario sends one reference several times. A burst has more copies than a
// retry, because two copies rarely overlap at the provider.
type scenario struct {
	Name       string `json:"name"`
	Copies     int    `json:"copies"`
	Concurrent bool   `json:"concurrent"`
	// IdempotencyKey repeats the Idempotency-Key, or the X-EXTERNAL-ID in SNAP.
	IdempotencyKey bool `json:"idempotency_key"`
	// Rounds repeats a scenario whose result depends on timing.
	Rounds int `json:"rounds"`
}

var scenarios = []scenario{
	{Name: "sequential", Copies: 2, Rounds: 1},
	{Name: "concurrent", Copies: 5, Concurrent: true, Rounds: 1},
	{Name: "sequential-key", Copies: 2, IdempotencyKey: true, Rounds: 1},
	{Name: "concurrent-key", Copies: 5, Concurrent: true, IdempotencyKey: true, Rounds: 5},
}

// duplicateFixture calls the payments payment-1, payment-2 and so on, because
// some provider IDs are hidden.
type duplicateFixture struct {
	Scenario scenario `json:"scenario"`
	// PaymentsPerRound counts the payments of every round. The rest of the
	// fixture is the round that made the most.
	PaymentsPerRound []int `json:"payments_per_round"`
	// CreatedPayments holds the payment that each create answered with. It is
	// empty when the provider refused.
	CreatedPayments []string `json:"created_payments"`
	// FinalStatus holds what the provider says about each payment afterwards.
	FinalStatus map[string]string `json:"final_status"`
	// FoundByReference is the payment that a lookup by our reference returns.
	FoundByReference string    `json:"found_by_reference,omitempty"`
	Creates          []fixture `json:"creates"`
	Pays             []fixture `json:"pays,omitempty"`
	Statuses         []fixture `json:"statuses"`
}

// payment reads the provider's own ID and the status.
func payment(f fixture) (id, status string) {
	var r struct {
		Xendit         string `json:"payment_request_id"`
		XenditStatus   string `json:"status"`
		Midtrans       string `json:"transaction_id"`
		MidtransStatus string `json:"transaction_status"`
		// DOKU names the payment in the create answer. Its status answer has our
		// X-EXTERNAL-ID instead.
		Wallet string `json:"referenceNo"`
		VA     struct {
			Number string `json:"virtualAccountNo"`
		} `json:"virtualAccountData"`
		Doku struct {
			ID     string `json:"original_request_id"`
			Status string `json:"status"`
		} `json:"transaction"`
	}
	// A body that is not an object names no payment.
	_ = json.Unmarshal(f.raw, &r)
	return r.Xendit + r.Midtrans + r.Wallet + strings.TrimSpace(r.VA.Number) + r.Doku.ID, r.XenditStatus + r.MidtransStatus + r.Doku.Status
}

type sendFunc func(ctx context.Context, client *http.Client, c call, secrets []string, gap time.Duration) (fixture, error)

// worst runs every round and returns the one that made the most payments.
func worst(ctx context.Context, client *http.Client, p provider, secrets []string, method string, s scenario, gap time.Duration) (duplicateFixture, error) {
	var out duplicateFixture
	var counts []int
	for range s.Rounds {
		d, err := duplicate(ctx, client, p, secrets, method, s, gap)
		if err != nil {
			return d, err
		}
		n := len(d.FinalStatus)
		if len(counts) == 0 || n > len(out.FinalStatus) {
			out = d
		}
		counts = append(counts, n)
		if n == s.Copies {
			break // every copy made a payment, so no round can be worse
		}
	}
	out.PaymentsPerRound = counts
	return out, nil
}

func duplicate(ctx context.Context, client *http.Client, p provider, secrets []string, method string, s scenario, gap time.Duration) (duplicateFixture, error) {
	d := duplicateFixture{Scenario: s, FinalStatus: map[string]string{}, Creates: make([]fixture, s.Copies)}
	reference := "f1-" + method + "-" + rand.Text()
	c := p.build(p.host, secrets, method, reference)
	if s.IdempotencyKey && c.snap != nil {
		c.snap.externalID = rand.Text()
	} else if s.IdempotencyKey {
		c.headers = maps.Clone(c.headers)
		if c.headers == nil {
			c.headers = map[string]string{}
		}
		c.headers["Idempotency-Key"] = rand.Text()
	}

	errs := make([]error, s.Copies)
	if s.Concurrent {
		// send waits one gap, so this keeps the burst under the limit.
		time.Sleep(time.Duration(s.Copies-1) * gap)
		var wg sync.WaitGroup
		for i := range s.Copies {
			wg.Go(func() { d.Creates[i], errs[i] = send(ctx, client, c, secrets, gap) })
		}
		wg.Wait()
	} else {
		for i := range s.Copies {
			d.Creates[i], errs[i] = send(ctx, client, c, secrets, gap)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return d, err
	}

	// ids holds the ID of the provider, keys what the status API wants.
	var ids, keys []string
	for _, f := range d.Creates {
		if err := noAnswer(f); err != nil {
			return d, err
		}
		id, _ := payment(f)
		name, label := id, ""
		if id != "" {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
				if p.statusByExternalID {
					id = f.ExternalID
				}
				keys = append(keys, id)
			}
			label = paymentLabel(slices.Index(ids, name))
		}
		d.CreatedPayments = append(d.CreatedPayments, label)
	}

	if len(ids) == 0 {
		return d, fmt.Errorf("no create made a payment, HTTP %d: %.300s", d.Creates[0].StatusCode, d.Creates[0].Response)
	}

	// follow calls the provider once per payment and hides the ID in the URL.
	follow := func(send sendFunc, build func(host string, secrets []string, id string) call) ([]fixture, error) {
		var out []fixture
		for i, id := range keys {
			f, err := send(ctx, client, build(p.host, secrets, id), secrets, gap)
			if err != nil {
				return out, err
			}
			f.URL = strings.ReplaceAll(f.URL, id, paymentLabel(i))
			out = append(out, f)
		}
		return out, nil
	}
	var err error
	if p.pay != nil {
		if slices.Contains(wallets, method) {
			err = payWallets(ctx, client, p, secrets, method, ids, d.Creates)
		} else {
			d.Pays, err = follow(send, p.pay)
		}
		if err != nil {
			return d, err
		}
		// The sandbox settles a simulated payment in the background.
		time.Sleep(4 * gap)
	}
	if d.Statuses, err = follow(ask, p.status); err != nil {
		return d, err
	}
	for i, f := range d.Statuses {
		_, d.FinalStatus[paymentLabel(i)] = payment(f)
	}
	if p.statusByReference {
		f, err := ask(ctx, client, p.status(p.host, secrets, reference), secrets, gap)
		if err != nil {
			return d, err
		}
		d.Statuses = append(d.Statuses, f)
		if id, _ := payment(f); slices.Contains(keys, id) {
			d.FoundByReference = paymentLabel(slices.Index(keys, id))
		}
	}
	return d, nil
}

var wallets = []string{"ovo", "dana", "shopeepay"}

// payWallets pays every payment once, as a customer who opens each link would.
func payWallets(ctx context.Context, client *http.Client, p provider, secrets []string, method string, ids []string, creates []fixture) error {
	for _, id := range ids {
		i := slices.IndexFunc(creates, func(f fixture) bool { got, _ := payment(f); return got == id })
		if err := payInSandbox(ctx, client, p, secrets, method, id, creates[i].raw); err != nil {
			return err
		}
	}
	return nil
}

func paymentLabel(i int) string { return fmt.Sprintf("payment-%d", i+1) }
