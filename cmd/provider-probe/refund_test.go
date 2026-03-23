package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func xenditAt(host string) provider {
	p, _ := findProvider("xendit")
	p.host = host
	return p
}

// The fake provider refuses a refund while another one is pending, as Xendit
// does. A refund becomes final when the list is read a second time.
func TestRefundAddsUpWhatWentBack(t *testing.T) {
	for _, tt := range []struct {
		scenario  int
		useKey    bool // the provider honours the idempotency key
		returned  int
		lists     int
		hasExcess bool
	}{
		{0, false, 6000, 2, true},
		{1, true, 3000, 2, true},
		{2, false, 3000, 1, false},
	} {
		var mu sync.Mutex
		var list []refundEntry
		keys, reads := map[string]bool{}, 0
		host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet {
				if reads++; reads%2 == 0 {
					for i := range list {
						list[i].Status = "SUCCEEDED"
					}
				}
				json.NewEncoder(w).Encode(map[string]any{"data": list})
				return
			}
			key := r.Header.Get("Idempotency-Key")
			if tt.useKey && key != "" && keys[key] {
				return
			}
			for _, e := range list {
				if e.Status == "PENDING" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			keys[key] = true
			var e refundEntry
			json.NewDecoder(r.Body).Decode(&e)
			e.Status = "PENDING"
			list = append(list, e)
		})
		s := refundScenarios[tt.scenario]
		w := waits{gap: time.Millisecond, poll: time.Millisecond, tries: 5}
		got, err := refund(context.Background(), client, xenditAt(host), []string{"key-1"}, "qris", "py-1", s, w)
		if err != nil {
			t.Fatal(err)
		}
		if got.Returned != tt.returned || len(got.Refunds) != s.Copies || len(got.Lists) != tt.lists || (got.Excess != nil) != tt.hasExcess {
			t.Errorf("%s: returned %d, %d refunds, %d lists, excess %t", s.Name, got.Returned, len(got.Refunds), len(got.Lists), got.Excess != nil)
		}
	}
}

func TestReturnedIgnoresOtherRefunds(t *testing.T) {
	for _, format := range []string{`%s`, `{"data":%s}`} {
		list, err := readRefunds(fmt.Appendf(nil, format, `[{"reference_id":"a","status":"SUCCEEDED","amount":3000},
			{"reference_id":"a","status":"FAILED","amount":3000},{"reference_id":"b","status":"SUCCEEDED","amount":5000}]`))
		if err != nil || returned(list, "a") != 3000 {
			t.Errorf("returned = %d, %v", returned(list, "a"), err)
		}
	}
}

func TestReadRefundsFromDoku(t *testing.T) {
	list, err := readRefunds([]byte(`{"refundHistory":[
		{"partnerRefundNo":"a","refundStatus":"00","refundAmount":{"value":"500.00","currency":"IDR"}},
		{"partnerRefundNo":"a","refundStatus":"06","refundAmount":{"value":"500.00","currency":"IDR"}}]}`))
	if err != nil || len(list) != 2 || returned(list, "a") != 500 {
		t.Errorf("list %+v, %v", list, err)
	}
	if list, err := readRefunds([]byte(`{"responseCode":"2005500"}`)); err != nil || len(list) != 0 {
		t.Errorf("a payment without refunds gave %+v, %v", list, err)
	}
}

func TestDokuPaymentIsRefundedByReference(t *testing.T) {
	var reference string
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"referenceNo":"doku-1"}`)
			return
		}
		fmt.Fprint(w, `{"transaction":{"status":"SUCCESS"}}`)
	})
	p := provider{
		name:              "doku",
		host:              host,
		statusByReference: true,
		build: func(host string, _ []string, _, ref string) call {
			reference = ref
			return call{url: host, body: map[string]any{}}
		},
		status: func(host string, _ []string, _ string) call { return call{url: host} },
	}
	id, err := paidPayment(context.Background(), client, p, nil, "dana", waits{tries: 1})
	if err != nil || id == "" || id != reference {
		t.Errorf("id = %q, want %q, %v", id, reference, err)
	}
}

func TestWalletRequestStaysAtXendit(t *testing.T) {
	target, body, err := walletRequest([]byte(`fetch('https://x.xendit.co/pay', { body: JSON.stringify({ 'connector_reference_id': 'ref-1' }) })`))
	if err != nil || target != "https://x.xendit.co/pay" || body != `{"connector_reference_id":"ref-1"}` {
		t.Errorf("target %q, body %q, %v", target, body, err)
	}
	for _, page := range []string{"", `fetch('https://xendit.co.evil.test/pay')`} {
		if _, _, err := walletRequest([]byte(page)); err == nil {
			t.Errorf("page %q was accepted", page)
		}
	}
}

func TestPaidPaymentWaitsForThePaymentID(t *testing.T) {
	answers := []string{
		`{"payment_request_id":"pr-1"}`,
		`{}`, // the simulated payment
		`{"status":"REQUIRES_ACTION"}`,
		`{"status":"SUCCEEDED"}`,
		`{"status":"SUCCEEDED","latest_payment_id":"py-1"}`,
	}
	next := make(chan string, len(answers))
	for _, a := range answers {
		next <- a
	}
	host, client := serve(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, <-next) })
	to := func(host string, _ []string, _ string) call { return call{url: host} }
	p := provider{
		host:   host,
		build:  func(host string, _ []string, _, _ string) call { return call{url: host, body: map[string]any{}} },
		status: to,
		pay:    to,
	}
	id, err := paidPayment(context.Background(), client, p, nil, "qris", waits{poll: time.Millisecond, tries: 5})
	if err != nil || id != "py-1" {
		t.Errorf("id = %q, %v", id, err)
	}
}

func TestLoseRefundFindsItInTheList(t *testing.T) {
	var mu sync.Mutex
	list, reads := []refundEntry{}, 0
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			// The first three reads are before, during and after.
			if reads++; reads > 3 {
				for i := range list {
					list[i].Status = "SUCCEEDED"
				}
			}
			json.NewEncoder(w).Encode(list)
			return
		}
		if len(list) > 0 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error_code":"REFUND_IN_PROGRESS"}`)
			return
		}
		var e refundEntry
		json.NewDecoder(r.Body).Decode(&e)
		e.Status = "PENDING"
		list = append(list, e)
		fmt.Fprint(w, `{"business_id":"secret-1","status":"PENDING"}`)
	})
	got, err := loseRefund(context.Background(), client, xenditAt(host), []string{"key-1"}, "qris", "py-1", waits{gap: time.Millisecond, poll: time.Millisecond, tries: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got.Refund.StatusCode != 0 || got.Refund.Error == "" || got.Dropped.StatusCode != http.StatusOK || got.Other.StatusCode != http.StatusBadRequest {
		t.Errorf("refund %+v, dropped %d, other %d", got.Refund, got.Dropped.StatusCode, got.Other.StatusCode)
	}
	if len(got.Lists) != 4 || got.Lists[0].Lost != "" || got.Lists[2].Lost != "PENDING" || got.Lists[3].Lost != "SUCCEEDED" || got.Lists[3].Other != "" || got.Returned != 3000 {
		t.Errorf("lists %+v, returned %d", got.Lists, got.Returned)
	}
	saved, err := json.Marshal(got)
	if err != nil || strings.Contains(string(saved), "secret-1") {
		t.Errorf("fixture %s, %v", saved, err)
	}
}

func TestLoseRefundStopsWhenTheListFails(t *testing.T) {
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Error("a refund was sent although the list does not work")
		}
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error_code":"REQUEST_FORBIDDEN_ERROR"}`)
	})
	if _, err := loseRefund(context.Background(), client, xenditAt(host), []string{"key-1"}, "qris", "py-1", waits{tries: 1}); err == nil {
		t.Error("a refused list was read as an empty one")
	}
}

// The list may show the refunds of a burst one after another.
func TestRefundWaitsForEveryAcceptedRefund(t *testing.T) {
	var mu sync.Mutex
	var list []refundEntry
	reads := 0
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			reads++
			json.NewEncoder(w).Encode(list[:min(reads, len(list))])
			return
		}
		var e refundEntry
		json.NewDecoder(r.Body).Decode(&e)
		e.Status = "SUCCEEDED"
		list = append(list, e)
		fmt.Fprintf(w, `{"refund_id":"rfd-%d"}`, len(list))
	})
	got, err := refund(context.Background(), client, xenditAt(host), []string{"key-1"}, "qris", "py-1", refundScenarios[2], waits{tries: 9})
	if err != nil || got.Returned != 15000 {
		t.Errorf("returned %d of 15000, %v", got.Returned, err)
	}
}

// A timed out refund may still return the money, so the round cannot be counted.
func TestRefundNeedsClearAnswers(t *testing.T) {
	for _, s := range []scenario{refundScenarios[0], refundScenarios[2]} {
		var mu sync.Mutex
		var list []refundEntry
		host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet {
				json.NewEncoder(w).Encode(list)
				return
			}
			if len(list) == 1 {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			var e refundEntry
			json.NewDecoder(r.Body).Decode(&e)
			e.Status = "SUCCEEDED"
			list = append(list, e)
			fmt.Fprint(w, `{"refund_id":"rfd-1"}`)
		})
		if got, err := refund(context.Background(), client, xenditAt(host), []string{"key-1"}, "qris", "py-1", s, waits{tries: 2}); err == nil {
			t.Errorf("%s: counted %d", s.Name, got.Returned)
		}
	}
}
