package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake provider makes a new payment for every create, unless the request
// has an idempotency key. It refuses a second create when unique is set.
func fakeProvider(t *testing.T, unique bool) (provider, *http.Client) {
	var mu sync.Mutex
	made, keys, refs, paid := 0, map[string]string{}, map[string]bool{}, map[string]bool{}
	url, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		id := strings.TrimPrefix(r.URL.Path, "/pay/")
		switch {
		case strings.HasPrefix(r.URL.Path, "/pay/"):
			paid[id] = true
			fmt.Fprint(w, `{"status":"PENDING"}`)
		case r.Method == http.MethodGet:
			id = strings.TrimPrefix(r.URL.Path, "/status/")
			fmt.Fprintf(w, `{"transaction_id":%q,"transaction_status":"paid=%t"}`, id, paid[id])
		case unique && refs[string(body)]:
			fmt.Fprint(w, `{"status_code":"406"}`)
		default:
			refs[string(body)] = true
			key := r.Header.Get("Idempotency-Key")
			id := keys[key]
			if key == "" || id == "" {
				made++
				id = fmt.Sprintf("secret-id-%d", made)
				keys[key] = id
			}
			fmt.Fprintf(w, `{"transaction_id":%q}`, id)
		}
	})
	return provider{
		host: url,
		build: func(host string, _ []string, _, reference string) call {
			return call{url: host, body: map[string]any{"ref": reference}}
		},
		pay: func(host string, _ []string, id string) call {
			return call{url: host + "/pay/" + id, body: map[string]any{}}
		},
		status: func(host string, _ []string, id string) call { return call{url: host + "/status/" + id} },
	}, client
}

func TestDuplicateCountsPayments(t *testing.T) {
	for _, tt := range []struct {
		unique   bool
		scenario int
		payments int
		refused  int
	}{
		{false, 0, 2, 0},
		{false, 1, 5, 0},
		{false, 2, 1, 0},
		{false, 3, 1, 0},
		{true, 0, 1, 1},
		{true, 1, 1, 4},
	} {
		s := scenarios[tt.scenario]
		p, client := fakeProvider(t, tt.unique)
		d, err := duplicate(context.Background(), client, p, nil, "qris", s, time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		refused := 0
		for _, label := range d.CreatedPayments {
			if label == "" {
				refused++
			}
		}
		if len(d.Creates) != s.Copies || len(d.FinalStatus) != tt.payments || refused != tt.refused {
			t.Errorf("%s, unique %t: %d creates, status %v, %d refused", s.Name, tt.unique, len(d.Creates), d.FinalStatus, refused)
		}
		for label, status := range d.FinalStatus {
			if status != "paid=true" {
				t.Errorf("%s: %s is %s", s.Name, label, status)
			}
		}
		if slices.ContainsFunc(append(d.Pays, d.Statuses...), func(f fixture) bool { return strings.Contains(f.URL, "secret-id") }) {
			t.Errorf("%s: a URL shows the provider ID", s.Name)
		}
	}
}

func TestWorstKeepsTheRoundWithMostPayments(t *testing.T) {
	refusing, client := fakeProvider(t, true)
	s := scenario{Name: "x", Copies: 2, Rounds: 3}
	d, err := worst(context.Background(), client, refusing, nil, "qris", s, time.Millisecond)
	if err != nil || !slices.Equal(d.PaymentsPerRound, []int{1, 1, 1}) || len(d.Creates) != 2 {
		t.Errorf("rounds %v, %d creates, %v", d.PaymentsPerRound, len(d.Creates), err)
	}
	open, client := fakeProvider(t, false)
	open.statusByReference = true
	d, err = worst(context.Background(), client, open, nil, "qris", s, time.Millisecond)
	if err != nil || !slices.Equal(d.PaymentsPerRound, []int{2}) || len(d.FinalStatus) != 2 {
		t.Errorf("rounds %v, status %v, %v", d.PaymentsPerRound, d.FinalStatus, err)
	}
	if len(d.Statuses) != 3 || d.FoundByReference != "" {
		t.Errorf("%d lookups, found %q", len(d.Statuses), d.FoundByReference)
	}
}
