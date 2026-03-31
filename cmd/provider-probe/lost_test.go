package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLostFollowsPaymentWithoutItsResponse(t *testing.T) {
	const expiry = 60 * time.Millisecond
	var mu sync.Mutex
	type order struct {
		id, status string
		made       time.Time
		expires    bool
	}
	orders := map[string]*order{}
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			var body struct {
				Ref    string `json:"ref"`
				Expire bool   `json:"expire"`
			}
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &body)
			o := &order{fmt.Sprintf("id-%d", len(orders)+1), "pending", time.Now(), body.Expire}
			orders[body.Ref] = o
			fmt.Fprintf(w, `{"transaction_id":%q,"echo":"key-1"}`, o.id)
			return
		}
		o := orders[strings.TrimPrefix(r.URL.Path, "/")]
		if o == nil {
			fmt.Fprint(w, `{"status_code":"404"}`)
			return
		}
		if o.expires && time.Since(o.made) > expiry {
			o.status = "expire"
		}
		fmt.Fprintf(w, `{"transaction_id":%q,"transaction_status":%q}`, o.id, o.status)
	})
	p := provider{
		host: host,
		build: func(host string, _ []string, _, reference string) call {
			return call{url: host, user: "key-1", body: map[string]any{"ref": reference}}
		},
		find: []lookup{{"status", func(host string, _ []string, reference string) call {
			return call{url: host + "/" + reference}
		}}},
		expireSoon: func(body map[string]any) { body["expire"] = true },
	}
	pay := func(_ context.Context, _ *http.Client, _ provider, _ []string, _, id string, _ []byte) error {
		mu.Lock()
		defer mu.Unlock()
		for _, o := range orders {
			if o.id == id {
				o.status = "settlement"
			}
		}
		return nil
	}
	w := waits{gap: time.Millisecond, expiry: expiry + 10*time.Millisecond, poll: time.Millisecond, tries: 3}
	l, err := lost(context.Background(), client, p, []string{"key-1"}, "va", pay, nil, w)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		flow lostFlow
		last string
	}{"paid": {l.Paid, "settlement"}, "expired": {l.Expired, "expire"}} {
		if tt.flow.Create.Error == "" || tt.flow.Create.StatusCode != 0 {
			t.Errorf("%s: the response arrived: %+v", name, tt.flow.Create)
		}
		var got []string
		for _, s := range tt.flow.Lookups {
			got = append(got, fmt.Sprintf("%s%v%t", s.Phase, s.Statuses, s.SamePayment))
		}
		want := []string{"before_create[]false", "created[pending]true", name + "[" + tt.last + "]true"}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: lookups = %v, want %v", name, got, want)
		}
	}
	saved, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"key-1", `"id-1"`, "Basic "} {
		if strings.Contains(string(saved), bad) {
			t.Errorf("fixture contains %q", bad)
		}
	}

	p.fixedExpiry = []string{"va"}
	if l, err = lost(context.Background(), client, p, []string{"key-1"}, "va", pay, nil, w); err != nil {
		t.Fatal(err)
	}
	if saved, err = json.Marshal(l); err != nil {
		t.Fatal(err)
	}
	if len(l.Paid.Lookups) != 3 || strings.Contains(string(saved), `"expired"`) {
		t.Errorf("a method with a fixed expiry gives %s", saved)
	}
}

func TestStatusesReadsBothProviders(t *testing.T) {
	for body, want := range map[string]string{
		`{"status_code":"404"}`:                          "[]",
		`{"transaction_status":"pending"}`:               "[pending]",
		`{"data":[]}`:                                    "[]",
		`{"data":[{"status":"PENDING"},{"status":"X"}]}`: "[PENDING X]",
		`{"transaction":{"status":"PENDING"}}`:           "[PENDING]",
		"<html>":                                         "[]",
	} {
		if got := fmt.Sprint(statuses([]byte(body))); got != want {
			t.Errorf("statuses(%s) = %s, want %s", body, got, want)
		}
	}
}

func TestSimulatorPaid(t *testing.T) {
	if !simulatorPaid([]byte(`<p>Simulated payment is <strong class="success">successful</strong>.</p>`)) {
		t.Error("a paid page was refused")
	}
	if simulatorPaid([]byte(`<p>Transaction is <strong>unsuccessful</strong>.</p>`)) {
		t.Error("an unpaid page was accepted")
	}
}

func TestLostStopsWhenALookupFails(t *testing.T) {
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Error("a payment was made although the lookup does not work")
		}
		w.WriteHeader(http.StatusForbidden)
	})
	p := provider{
		host:        host,
		build:       func(host string, _ []string, _, _ string) call { return call{url: host, body: map[string]any{}} },
		find:        []lookup{{"status", func(host string, _ []string, _ string) call { return call{url: host} }}},
		fixedExpiry: []string{"va"},
	}
	if l, err := lost(context.Background(), client, p, nil, "va", nil, nil, waits{}); err == nil {
		t.Errorf("recorded as not found: %+v", l.Paid.Lookups)
	}
}

func TestLoserReturnsWhenTheProviderIsTooSlow(t *testing.T) {
	host, _ := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	l, err := newLoser(host)
	if err != nil {
		t.Fatal(err)
	}
	defer l.server.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := l.send(context.Background(), &http.Client{Timeout: 50 * time.Millisecond}, call{url: l.proxyURL, body: map[string]any{}}, nil, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a timeout was recorded as a lost response")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("send never returned")
	}
}
