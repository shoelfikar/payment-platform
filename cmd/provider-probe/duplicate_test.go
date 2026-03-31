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

// DOKU knows a payment by the X-EXTERNAL-ID, and by our reference it shows the
// last one only.
func TestDuplicateFollowsTheExternalID(t *testing.T) {
	var mu sync.Mutex
	var made []string
	url, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := r.Header.Get("X-EXTERNAL-ID")
		if r.Method == http.MethodPost && slices.Contains(made, id) {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"responseMessage":"Conflict"}`)
			return
		}
		if r.Method == http.MethodPost {
			made = append(made, id)
			fmt.Fprintf(w, `{"virtualAccountData":{"virtualAccountNo":"   %d"}}`, len(made))
			return
		}
		if id = strings.TrimPrefix(r.URL.Path, "/status/"); strings.HasPrefix(id, "f1-") {
			id = made[len(made)-1]
		}
		fmt.Fprintf(w, `{"transaction":{"status":"PENDING","original_request_id":%q}}`, id)
	})
	snapTokens.byURL[url] = "token-1"
	p := provider{
		host: url,
		build: func(host string, _ []string, _, reference string) call {
			return call{url: host, body: map[string]any{"ref": reference}, snap: &snap{tokenURL: host, clientID: "id", secret: "s", partnerID: "p"}}
		},
		status:             func(host string, _ []string, id string) call { return call{url: host + "/status/" + id} },
		statusByReference:  true,
		statusByExternalID: true,
	}
	for _, c := range []struct {
		sameID bool
		want   string
	}{{false, "map[payment-1:PENDING payment-2:PENDING] payment-2"}, {true, "map[payment-1:PENDING] payment-1"}} {
		d, err := duplicate(context.Background(), client, p, nil, "va", scenario{Copies: 2, IdempotencyKey: c.sameID}, time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(d.FinalStatus, " ", d.FoundByReference); got != c.want {
			t.Errorf("same ID %t: %s, want %s", c.sameID, got, c.want)
		}
	}
}

// A request without a clear answer must not look like a refused duplicate.
func TestDuplicateNeedsClearAnswers(t *testing.T) {
	const paid = `{"transaction_id":"id-1","transaction_status":"pending"}`
	for name, tt := range map[string]struct {
		createCode int
		create     string
		statusCode int
		status     string
	}{
		"create 500":         {500, `{}`, 200, paid},
		"create 401":         {401, `{}`, 200, paid},
		"create 429":         {429, `{}`, 200, paid},
		"create 500 in body": {200, `{"status_code":"500"}`, 200, paid},
		"every create 400":   {400, `{}`, 200, paid},
		"status 503":         {201, paid, 503, `{}`},
		"status 403":         {201, paid, 403, `{}`},
	} {
		url, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
			code, body := tt.createCode, tt.create
			if r.Method == http.MethodGet {
				code, body = tt.statusCode, tt.status
			}
			w.WriteHeader(code)
			fmt.Fprint(w, body)
		})
		p := provider{
			host:   url,
			build:  func(host string, _ []string, _, _ string) call { return call{url: host, body: map[string]any{}} },
			status: func(host string, _ []string, _ string) call { return call{url: host} },
		}
		if d, err := duplicate(context.Background(), client, p, nil, "va", scenario{Copies: 2}, 0); err == nil {
			t.Errorf("%s: recorded as payments %q", name, d.CreatedPayments)
		}
	}
}
