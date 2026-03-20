package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// cancelFixture follows two payments. The unpaid one is cancelled before
// somebody tries to pay it, the paid one afterwards.
type cancelFixture struct {
	Unpaid cancelFlow `json:"unpaid"`
	Paid   cancelFlow `json:"paid"`
}

type cancelFlow struct {
	Steps []cancelStep `json:"steps"`
	// Webhooks is filled when an inbox is set, see inboxFromEnv.
	Webhooks []webhook `json:"webhooks,omitempty"`

	lost lostFlow // names the payment for the webhook search
}

type cancelStep struct {
	Name string `json:"name"`
	// Status is what the provider calls the payment in this answer.
	Status string  `json:"status,omitempty"`
	Answer fixture `json:"answer,omitzero"`
	// Dropped is the answer that never reached us.
	Dropped *dropped `json:"dropped,omitempty"`
	// Error says why a customer could not pay.
	Error string `json:"error,omitempty"`
}

func cancelPayment(ctx context.Context, client *http.Client, p provider, secrets []string, method string, paid bool, pay payFunc, in inbox, w waits) (cancelFlow, error) {
	var out cancelFlow
	reference := "f1-" + method + "-" + rand.Text()
	create := p.build(p.host, secrets, method, reference)
	if in != nil && p.notifyHeader != "" {
		create.headers = map[string]string{p.notifyHeader: in.address(p.name)}
	}
	step := func(name string, c call) (string, fixture, error) {
		f, err := send(ctx, client, c, secrets, w.gap)
		_, status := payment(f)
		out.Steps = append(out.Steps, cancelStep{Name: name, Status: status, Answer: f})
		return status, f, err
	}

	_, made, err := step("create", create)
	if err != nil {
		return out, err
	}
	id, _ := payment(made)
	if id == "" {
		return out, fmt.Errorf("no payment, HTTP %d: %s", made.StatusCode, made.Response)
	}
	out.lost = lostFlow{Create: made, reference: reference, id: id}
	key := id
	if p.statusByReference {
		key = reference
	}
	payStep := func() error {
		s := cancelStep{Name: "pay"}
		err := pay(ctx, client, p, secrets, method, id, made.raw)
		if err != nil {
			s.Error = err.Error()
		}
		out.Steps = append(out.Steps, s)
		return err
	}
	// settled reads the status until the payment is no longer open.
	settled := func(name string) error {
		for range w.tries {
			status, _, err := step(name, p.status(p.host, secrets, key))
			if err != nil || !openStatus(status) {
				return err
			}
			time.Sleep(w.poll)
		}
		return nil // the fixture shows that the status never changed
	}

	if paid {
		if payStep() != nil {
			return out, nil // the fixture shows why nothing was paid
		}
		if err := settled("status_after_pay"); err != nil {
			return out, err
		}
		if _, _, err := step("cancel", p.cancel(p.host, secrets, key)); err != nil {
			return out, err
		}
		_, _, err := step("status_after_cancel", p.status(p.host, secrets, key))
		return out, err
	}

	proxy, err := newLoser(p.host)
	if err != nil {
		return out, err
	}
	defer proxy.server.Close()
	f, d, err := proxy.send(ctx, client, p.cancel(proxy.proxyURL, secrets, key), secrets, w.gap)
	if err != nil {
		return out, err
	}
	out.Steps = append(out.Steps, cancelStep{Name: "cancel_lost", Answer: f, Dropped: &d})
	if _, _, err := step("status_after_cancel", p.status(p.host, secrets, key)); err != nil {
		return out, err
	}
	if _, _, err := step("cancel_again", p.cancel(p.host, secrets, key)); err != nil {
		return out, err
	}
	_ = payStep()         // the fixture shows whether it was refused
	time.Sleep(4 * w.gap) // a simulated payment settles in the background
	if _, _, err := step("status_after_pay", p.status(p.host, secrets, key)); err != nil {
		return out, err
	}
	_, _, err = step("create_again", create)
	return out, err
}

func openStatus(status string) bool {
	return status == "" || status == "REQUIRES_ACTION" || strings.EqualFold(status, "pending")
}

func runCancel(client *http.Client, p provider, secrets, methods []string) {
	if p.cancel == nil {
		log.Fatalf("cancel does not support %s yet", p.name)
	}
	in, err := inboxFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	ctx, w := context.Background(), waits{gap: requestGap, poll: 2 * time.Second, tries: 5}
	results := make([]cancelFixture, len(methods))
	for i, m := range methods {
		for _, paid := range []bool{false, true} {
			f, err := cancelPayment(ctx, client, p, secrets, m, paid, payInSandbox, in, w)
			if err != nil {
				log.Fatal(m, ": ", err)
			}
			if paid {
				results[i].Paid = f
			} else {
				results[i].Unpaid = f
			}
		}
	}
	if in != nil {
		time.Sleep(30 * time.Second) // webhooks took up to 8 s in earlier runs
	}
	for i, m := range methods {
		r := &results[i]
		for name, f := range map[string]*cancelFlow{"unpaid": &r.Unpaid, "paid": &r.Paid} {
			if in != nil {
				if err := awaitWebhooks(ctx, client, in, p, secrets, &f.lost, false, waits{hookTries: 1}); err != nil {
					log.Fatal(err)
				}
				f.Webhooks = f.lost.Webhooks
			}
			for _, s := range f.Steps {
				seen := string(s.Answer.Response)
				if s.Dropped != nil {
					seen = "dropped " + string(s.Dropped.Response)
				}
				fmt.Printf("%s %s %s %s %d %s %s %.300s\n", p.name, m, name, s.Name, s.Answer.StatusCode, s.Status, s.Error, seen)
			}
			for _, h := range f.Webhooks {
				fmt.Printf("%s %s %s webhook %s after %.0fs signature=%s\n", p.name, m, name, h.Status, h.SecondsAfterCreate, h.SignatureCheck)
			}
		}
		if err := save(filepath.Join(fixtureDir, p.name, "cancel-"+m+".json"), r); err != nil {
			log.Fatal(err)
		}
	}
}
