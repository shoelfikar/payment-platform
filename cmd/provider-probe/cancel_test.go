package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCancelPaymentBeforeAndAfterPaying(t *testing.T) {
	for _, tt := range []struct {
		paid bool
		want string
	}{
		{false, "create=pending cancel_lost= status_after_cancel=cancel cancel_again= pay= status_after_pay=cancel create_again=pending"},
		{true, "create=pending pay= status_after_pay=settlement cancel= status_after_cancel=settlement"},
	} {
		var mu sync.Mutex
		status := ""
		host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasSuffix(r.URL.Path, "/cancel"):
				if r.Method != http.MethodPost {
					t.Errorf("cancel used %s", r.Method)
				}
				if status != "pending" {
					fmt.Fprint(w, `{"status_code":"412"}`)
					return
				}
				status = "cancel"
			case r.Method == http.MethodPost:
				status = "pending"
			}
			fmt.Fprintf(w, `{"transaction_id":"id-1","transaction_status":%q}`, status)
		})
		pay := func(context.Context, *http.Client, provider, []string, string, string, []byte) error {
			mu.Lock()
			defer mu.Unlock()
			if status != "pending" {
				return errors.New("refused")
			}
			status = "settlement"
			return nil
		}
		p := provider{
			host:              host,
			statusByReference: true,
			build:             func(host string, _ []string, _, _ string) call { return call{url: host, body: map[string]any{}} },
			status:            func(host string, _ []string, id string) call { return call{url: host + "/" + id} },
			cancel: func(host string, _ []string, id string) call {
				return call{url: host + "/" + id + "/cancel", body: map[string]any{}}
			},
		}
		got, err := cancelPayment(context.Background(), client, p, nil, "va", tt.paid, pay, nil, waits{gap: time.Millisecond, poll: time.Millisecond, tries: 2})
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		for _, s := range got.Steps {
			steps = append(steps, s.Name+"="+s.Status)
			if s.Name == "pay" && (s.Error == "") != tt.paid {
				t.Errorf("paid=%t: pay error %q", tt.paid, s.Error)
			}
		}
		if strings.Join(steps, " ") != tt.want {
			t.Errorf("paid=%t: steps = %s", tt.paid, strings.Join(steps, " "))
		}
		saved, err := json.Marshal(got)
		if err != nil || strings.Contains(string(saved), "id-1") {
			t.Errorf("fixture %s, %v", saved, err)
		}
	}
}
