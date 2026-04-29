package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// dropped tells whether a request ends without an answer.
func dropped(send func()) (yes bool) {
	defer func() {
		if r := recover(); r == http.ErrAbortHandler {
			yes = true
		} else if r != nil {
			panic(r)
		}
	}()
	send()
	return false
}

// Every request has its provider and its name, and no fault of another one.
func TestFaultsFindTheirRequest(t *testing.T) {
	m, d := open(t, 0), openDoku(t, 0)
	// DANA at Midtrans needs these. The requests here never get to it.
	m.snap = d.snap
	for request, want := range map[string]string{
		"POST /v2/charge": "midtrans create", "GET /v2/a/status": "midtrans find", "POST /v2/a/refund": "midtrans refund",
		"POST /v1.0/access-token/b2b": "midtrans token", "POST /v1.0/debit/payment-host-to-host": "midtrans create", "POST /v1.0/debit/status": "midtrans find",
		"POST /authorization/v1/access-token/b2b": "doku token", "POST " + pathVA: "doku create", "POST " + pathWallet: "doku create", "POST " + pathRefund: "doku refund",
		"POST " + pathDebit: "doku find", "GET /orders/v1/status/a": "doku find", "POST " + pathOVO: "doku create",
		"POST " + pathQRIS + "qr-mpm-generate": "doku create", "POST " + pathQRIS + "qr-mpm-query": "doku find",
	} {
		var hit []string
		for _, provider := range []string{"midtrans", "doku"} {
			for _, on := range []string{"create", "find", "refund", "token"} {
				f := &faults{active: []*fault{{Kind: "fail", Provider: provider, On: on, Code: 599}}}
				m.faults, d.faults = f, f
				h := m.routes()
				if strings.HasPrefix(want, "doku") {
					h = d.routes()
				}
				method, path, _ := strings.Cut(request, " ")
				r, w := httptest.NewRequest(method, path, strings.NewReader("{}")), httptest.NewRecorder()
				r.SetBasicAuth(fakeKey, "")
				if h.ServeHTTP(w, r); w.Code == 599 {
					hit = append(hit, provider+" "+on)
				}
			}
		}
		if !slices.Equal(hit, []string{want}) {
			t.Errorf("%s has the faults of %q, want %q", request, hit, want)
		}
	}
}

func TestFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := openDoku(t, 0)
		// drop waits, because a request that fails is not done.
		s.faults.active = []*fault{{Kind: "drop", Times: 1}, {Kind: "fail", Code: 503, Times: 2}}
		for range 2 {
			r, w := httptest.NewRequest("POST", pathVA, nil), httptest.NewRecorder()
			if s.handler.ServeHTTP(w, r); w.Code != 503 {
				t.Errorf("HTTP %d, want 503", w.Code)
			}
		}
		if len(s.byReference) != 0 || len(s.used) != 0 || len(s.faults.active) != 1 {
			t.Errorf("after two failures: %v, %v, %v", s.byReference, s.used, s.faults.active)
		}
		if !dropped(func() { s.snapPost(pathVA, "va", va("va", time.Hour)) }) {
			t.Error("the third request got an answer")
		}
		w := httptest.NewRecorder()
		s.faults.active = []*fault{{Kind: "drop"}}
		if !dropped(func() { s.handler.ServeHTTP(w, httptest.NewRequest("POST", pathVA, strings.NewReader("{}"))) }) || w.Body.Len() > 0 {
			t.Errorf("a lost answer: %s", w.Body)
		}
		s.faults.active = nil
		if code, _ := s.order("va"); code != 200 {
			t.Errorf("the lost payment: HTTP %d", code)
		}
	})
}

// A slow provider makes the payment later, also if the merchant gave up.
func TestSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := open(t, 0)
		s.faults.active = []*fault{{Kind: "slow", On: "create", Delay: 30 * time.Second}}
		var body bytes.Buffer
		body.WriteString(`{"payment_type":"qris","transaction_details":{"order_id":"a","gross_amount":10000}}`)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, "POST", "/v2/charge", &body)
		r.SetBasicAuth(fakeKey, "")
		start := time.Now()
		go s.routes().ServeHTTP(httptest.NewRecorder(), r)
		time.Sleep(30*time.Second - 1)
		if _, got := s.status("a"); got["status_code"] != "404" {
			t.Errorf("before the payment is made: %v", got)
		}
		time.Sleep(1)
		synctest.Wait()
		if _, got := s.status("a"); got["status_code"] != "201" || time.Since(start) != 30*time.Second {
			t.Errorf("after %v: %v", time.Since(start), got)
		}

		// OVO at DOKU waits for the customer, and must not stop with the merchant.
		d := openDoku(t, 5*time.Second)
		d.faults.active = []*fault{{Kind: "slow", On: "create", Delay: 30 * time.Second}}
		ctx, cancel = context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		if _, got := d.payOVO(ctx, "o", "081211111111", 10000, nil); got["ovo_payment"].(object)["status"] != "SUCCESS" {
			t.Errorf("OVO: %v", got)
		}
	})
}

func TestTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := openDoku(t, time.Second)
		d.faults.active = []*fault{{Kind: "twice", Provider: "midtrans"}, {Kind: "twice", Provider: "doku", Times: 1}}
		d.snapPost(pathVA, "va", va("va", time.Hour))
		d.snapPost(pathWallet, "w", byWallet(dana, "w", time.Hour))
		time.Sleep(time.Second)
		d.last(3) // only one of the two comes twice
		if d.tokens != 3 {
			t.Errorf("%d tokens for three webhooks", d.tokens)
		}

		m := open(t, time.Second)
		m.faults.active = []*fault{{Kind: "twice"}}
		m.send("POST", "/v2/charge", order("qris", "a", nil))
		time.Sleep(time.Second)
		synctest.Wait()
		if got := m.got(); !slices.Equal(got, []string{"pending", "pending", "settlement", "settlement"}) {
			t.Errorf("webhooks: %v", got)
		}
	})
}

// A lost answer closes a real connection, and the payment is there.
func TestDrop(t *testing.T) {
	f := &faults{active: []*fault{{Kind: "drop", On: "create", Times: 1}}}
	m := open(t, 0)
	m.faults = f
	srv := httptest.NewUnstartedServer(m.routes())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	send := func(method, path, body string) (*http.Response, error) {
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.GetBody = nil // like our adapters, so that nothing is sent twice
		req.SetBasicAuth(fakeKey, "")
		res, err := srv.Client().Do(req)
		if err == nil {
			res.Body.Close()
		}
		return res, err
	}
	const qrisOrder = `{"payment_type":"qris","transaction_details":{"order_id":"a","gross_amount":10000}}`
	if res, err := send("POST", "/v2/charge", qrisOrder); err == nil {
		t.Errorf("the lost answer: HTTP %d", res.StatusCode)
	}
	if code, got := m.status("a"); code != 200 || got["status_code"] != "201" {
		t.Errorf("the lost payment: HTTP %d %v", code, got)
	}
	if res, err := send("GET", "/v2/a/status", ""); err != nil || res.ProtoMajor != 2 {
		t.Errorf("the next request: %v %v", res, err)
	}
}

func TestFaultCommand(t *testing.T) {
	f := &faults{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	run := func(line string) (string, error) {
		var out bytes.Buffer
		err := faultCommand(strings.Fields(line), srv.URL, &out)
		return out.String(), err
	}
	for _, tt := range []struct{ line, want string }{
		{"", "no faults\n"},
		{"-provider doku -on create -times 2 slow 1m30s", "slow 1m30s, provider doku, on create, 2 left\n"},
		{"fail 503", "slow 1m30s, provider doku, on create, 2 left\nfail 503, provider all, on all\n"},
		{"off", "no faults\n"},
		{"-on refund drop", "drop, provider all, on refund\n"},
		{"-provider midtrans twice", "drop, provider all, on refund\ntwice, provider midtrans\n"},
		{"", "drop, provider all, on refund\ntwice, provider midtrans\n"},
	} {
		if got, err := run(tt.line); err != nil || got != tt.want {
			t.Errorf("%q: %q, %v", tt.line, got, err)
		}
	}
	for _, line := range []string{
		"slow", "slow fast", "slow 0s", "slow -1s", "fail", "fail 200", "fail 600", "fail x", "drop 1", "stop", "on", "-on create", "-on create off",
		"-provider xendit drop", "-on webhook drop", "-on create twice", "-times -1 drop", "-times x drop", "drop -times 1",
	} {
		if got, err := run(line); err == nil {
			t.Errorf("%q worked: %q", line, got)
		}
	}
	if len(f.active) != 2 {
		t.Errorf("a wrong command changed the faults: %v", f.active)
	}
	srv.Close()
	if _, err := run(""); err == nil {
		t.Error("the command worked without a simulator")
	}
}

// Both providers use the faults that the command changes.
func TestFaultsOfBothProviders(t *testing.T) {
	env := func(name string) string {
		return map[string]string{"MIDTRANS_SECRET_KEY": fakeKey, "MIDTRANS_SIGNATURE_KEY": "signature-key"}[name] + dokuEnv()(name)
	}
	h, err := routes(env, 0, &faults{active: []*fault{{Kind: "fail", Code: 503}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"https://" + hostMidtrans + "/v2/a/status", "https://" + hostDoku + "/orders/v1/status/a"} {
		r, w := httptest.NewRequest("GET", url, nil), httptest.NewRecorder()
		r.SetBasicAuth(fakeKey, "")
		if h.ServeHTTP(w, r); w.Code != 503 {
			t.Errorf("%s: HTTP %d", url, w.Code)
		}
	}
}
