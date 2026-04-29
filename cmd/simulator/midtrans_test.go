package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// What the sandbox answered, and its webhooks. "*" is an ID and "time" is a
// time.
//
//go:embed testdata/midtrans.json
var recorded []byte

type object = map[string]any

// shop is a merchant with a simulator. It keeps the webhooks that arrive.
type shop struct {
	*midtrans
	t *testing.T

	mu       sync.Mutex
	webhooks []object
	arrived  []time.Time
	// reply is what the shop answers to a webhook.
	reply func() (int, error)
}

func open(t *testing.T, payAfter time.Duration) *shop {
	t.Helper()
	m, err := newMidtrans(func(name string) string {
		return map[string]string{"MIDTRANS_SECRET_KEY": fakeKey, "MIDTRANS_SIGNATURE_KEY": "signature-key", "MIDTRANS_WEBHOOK_URL": "http://shop.invalid/webhooks"}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &shop{midtrans: m, t: t, reply: func() (int, error) { return 200, nil }}
	m.payAfter, m.client.Transport = payAfter, s
	return s
}

// RoundTrip takes the place of the network.
func (s *shop) RoundTrip(r *http.Request) (*http.Response, error) {
	var body object
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.t.Error(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webhooks, s.arrived = append(s.webhooks, body), append(s.arrived, time.Now())
	code, err := s.reply()
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(""))}, err
}

func (s *shop) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, w := range s.webhooks {
		out = append(out, w["transaction_status"].(string))
	}
	return out
}

func (s *shop) send(method, path string, in any, headers ...string) (int, object) {
	s.t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		s.t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.SetBasicAuth(fakeKey, "")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	var out object
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		s.t.Fatal(err)
	}
	return w.Code, out
}

func (s *shop) status(id string) (int, object) { return s.send("GET", "/v2/"+id+"/status", nil) }

func order(method, id string, more object) object {
	out := object{"payment_type": method, "transaction_details": object{"order_id": id, "gross_amount": 10000}}
	if method == "bank_transfer" {
		out["bank_transfer"] = object{"bank": "bca"}
	}
	for k, v := range more {
		out[k] = v
	}
	return out
}

var oneMinute = object{"custom_expiry": object{"expiry_duration": 1, "unit": "minute"}}

var layouts = map[string]string{"time": time.DateTime, "time digits": "20060102150405", "time UTC": "2006-01-02T15:04:05Z", "time +07:00": "2006-01-02T15:04:05+07:00"}

// differs compares an answer with a recorded one. Both must have the same
// fields, types and values, except for IDs and times.
func differs(path string, want, got any) []string {
	switch want := want.(type) {
	case object:
		got, ok := got.(object)
		if !ok {
			return []string{path + " is no object"}
		}
		var out []string
		for k := range got {
			if _, ok := want[k]; !ok {
				out = append(out, path+"."+k+" was not recorded")
			}
		}
		for k, v := range want {
			if g, ok := got[k]; !ok {
				out = append(out, path+"."+k+" is missing")
			} else {
				out = append(out, differs(path+"."+k, v, g)...)
			}
		}
		return out
	case []any:
		got, ok := got.([]any)
		if !ok || len(got) != len(want) {
			return []string{path + " is another list"}
		}
		var out []string
		for i := range want {
			out = append(out, differs(path, want[i], got[i])...)
		}
		return out
	case string:
		s, ok := got.(string)
		if want == "*" && ok && s != "" {
			return nil
		}
		if at, err := time.Parse(layouts[want], s); layouts[want] != "" && err == nil && at.Year() > 1 {
			return nil
		}
		if _, ok := got.(float64); ok && want == "number" {
			return nil
		}
	}
	if !reflect.DeepEqual(want, got) {
		return []string{fmt.Sprintf("%s = %v, recorded %v", path, got, want)}
	}
	return nil
}

// against returns a function that compares an answer with the recorded one of that
// name. At the end of the test, every one must have been compared.
func against(t *testing.T, recorded []byte) func(name string, code int, got object) {
	t.Helper()
	var all map[string]struct {
		HTTP int
		Body object
	}
	if err := json.Unmarshal(recorded, &all); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for name := range all {
			t.Errorf("%q was not compared", name)
		}
	})
	return func(name string, code int, got object) {
		t.Helper()
		want, ok := all[name]
		if !ok {
			t.Errorf("%q is not recorded", name)
		}
		delete(all, name)
		if code != want.HTTP {
			t.Errorf("%s: HTTP %d, recorded %d", name, code, want.HTTP)
		}
		for _, d := range differs("", want.Body, got) {
			t.Errorf("%s: %s", name, d)
		}
	}
}

func TestRecordings(t *testing.T) {
	check := against(t, recorded)
	synctest.Test(t, func(t *testing.T) {
		s := open(t, 0)
		code, got := s.status("nothing")
		check("status unknown", code, got)
		code, got = s.send("GET", "/v2/nothing/status", nil, "Authorization", "Basic b3RoZXI6")
		check("wrong key", code, got)
		code, got = s.send("POST", "/v2/charge", order("dana", "a", nil))
		check("create unsupported", code, got)
		for name, method := range map[string]string{"qris": "qris", "va": "bank_transfer"} {
			s := open(t, 0)
			code, got := s.send("POST", "/v2/charge", order(method, "a", oneMinute))
			check("create "+name, code, got)
			code, got = s.status("a")
			check("status "+name+" pending", code, got)
			if name == "qris" {
				code, got = s.send("POST", "/v2/a/refund", object{"refund_key": "r", "amount": 3000})
				check("refund unpaid", code, got)
			} else {
				code, got = s.send("POST", "/v2/charge", order(method, "a", nil))
				check("create again", code, got)
			}
			time.Sleep(61 * time.Second)
			code, got = s.status("a")
			check("status "+name+" expire", code, got)
			synctest.Wait()
			if got := s.got(); !slices.Equal(got, []string{"pending"}) {
				t.Errorf("webhooks after the payment ended: %v", got)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if got := s.got(); !slices.Equal(got, []string{"pending", "expire"}) {
				t.Fatalf("webhooks: %v", got)
			}
			check("webhook "+name+" pending", 0, s.webhooks[0])
			check("webhook "+name+" expire", 0, s.webhooks[1])
		}

		s = open(t, 0)
		s.faults.active = []*fault{{Kind: "slow", Delay: 3 * time.Second, Times: 1}}
		go s.send("POST", "/v2/charge", order("qris", "a", nil), "Idempotency-Key", "k")
		time.Sleep(time.Second)
		code, got = s.send("POST", "/v2/charge", order("qris", "a", nil), "Idempotency-Key", "k")
		check("create busy", code, got)
		if code, _ = s.send("POST", "/v2/charge", order("qris", "b", nil), "Idempotency-Key", "other"); code != 200 {
			t.Errorf("another key at the same time: HTTP %d", code)
		}
		time.Sleep(3 * time.Second)
		if code, got = s.send("POST", "/v2/charge", order("qris", "a", nil), "Idempotency-Key", "k"); code != 200 || got["order_id"] != "a" {
			t.Errorf("the same key after the answer: HTTP %d %v", code, got)
		}

		s = open(t, time.Second)
		s.send("POST", "/v2/charge", order("bank_transfer", "a", nil))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		code, got = s.status("a")
		check("status va settlement", code, got)
		check("webhook va settlement", 0, s.webhooks[1])
		if byID, _ := s.status(got["transaction_id"].(string)); byID != 200 {
			t.Errorf("a search by the ID of the payment: HTTP %d", byID)
		}
		for name, in := range map[string]struct {
			order  string
			amount int
		}{"refund va": {"a", 3000}, "refund too much": {"a", 99999999}, "refund nothing": {"a", 0}, "refund unknown": {"b", 1000}} {
			code, got = s.send("POST", "/v2/"+in.order+"/refund", object{"refund_key": "r", "amount": in.amount})
			check(name, code, got)
		}
	})
}

// https://docs.midtrans.com/reference/api-headers
func TestIdempotencyKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := open(t, 0)
		create := func(key, method string) object {
			_, out := s.send("POST", "/v2/charge", order(method, "a", nil), "Idempotency-Key", key)
			return out
		}
		first := create("k", "qris")
		time.Sleep(290 * time.Second) // the sandbox still knew it, and not after 310
		if got := create("k", "bank_transfer"); !reflect.DeepEqual(got, first) {
			t.Errorf("the same key gave another answer: %v", got)
		}
		if got := create("other", "qris"); got["status_code"] != "406" {
			t.Errorf("another key: %v", got)
		}
		time.Sleep(20 * time.Second)
		if got := create("k", "qris"); got["status_code"] != "406" {
			t.Errorf("a key after five minutes: %v", got)
		}
		long := strings.Repeat("k", 47)
		for _, want := range []string{"201", "406"} {
			if _, got := s.send("POST", "/v2/charge", order("qris", "b", nil), "Idempotency-Key", long); got["status_code"] != want {
				t.Errorf("a key that is too long: %v, want %s", got, want)
			}
		}
		synctest.Wait()
		if n := len(s.got()); n != 2 {
			t.Errorf("%d webhooks for two payments", n)
		}
		time.Sleep(24 * time.Hour) // ends every timer
	})
}

// https://docs.midtrans.com/docs/https-notification-webhooks
func TestWebhooksComeAgain(t *testing.T) {
	for _, tt := range []struct {
		code  int
		err   error
		sends int
	}{{200, nil, 1}, {500, nil, 2}, {503, nil, 5}, {404, nil, 3}, {302, nil, 1}, {502, nil, 6}, {0, io.ErrUnexpectedEOF, 6}} {
		t.Run(fmt.Sprint(tt.code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := open(t, 0)
				s.reply = func() (int, error) { return tt.code, tt.err }
				s.notify(&payment{orderID: "ref-1", method: "bank_transfer", status: "settlement", amount: 10000}, "200", 0)
				time.Sleep(24 * time.Hour)
				synctest.Wait()
				if len(s.webhooks) != tt.sends {
					t.Fatalf("sent %d times, want %d", len(s.webhooks), tt.sends)
				}
				for i := 1; i < tt.sends; i++ {
					if gap := s.arrived[i].Sub(s.arrived[i-1]); gap < resendAfter[i-1]/4 || gap > resendAfter[i-1] {
						t.Errorf("send %d came after %s", i+1, gap)
					}
					if !reflect.DeepEqual(s.webhooks[i], s.webhooks[0]) {
						t.Error("the same webhook has another body")
					}
				}
				// python3: hashlib.sha512(b"ref-120010000.00signature-key")
				if got := s.webhooks[0]["signature_key"]; got != "a2ef138160a574b80b232513ea8f447916bca996b0946a40a4c82f011ef6a0e63dedc80f208119bd4fa59b8aaf635e409aecbf12fb1fdd289ee91e87d225b540" {
					t.Errorf("signature_key = %v", got)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		s := open(t, 0)
		s.reply = func() (int, error) {
			if len(s.webhooks) < 3 {
				return 503, nil
			}
			return 200, nil
		}
		s.notify(&payment{}, "200", 0)
		time.Sleep(24 * time.Hour)
		if n := len(s.got()); n != 3 {
			t.Errorf("sent %d times, but the third was taken", n)
		}
	})
}

// The rest is only from the docs, because our account cannot pay by these.
func TestWallets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := open(t, 0)
		phone := object{"ovo": object{"payer_phone_number": "081200000001"}}
		for k, v := range oneMinute {
			phone[k] = v // OVO ignores it
		}
		_, ovo := s.send("POST", "/v2/charge", order("ovo", "a", phone))
		if ovo["status_code"] != "201" || ovo["payer_phone_number"] != "081200000001" || ovo["actions"] != nil {
			t.Errorf("OVO: %v", ovo)
		}
		time.Sleep(64 * time.Second)
		_, before := s.status("a")
		time.Sleep(2 * time.Second)
		if _, after := s.status("a"); before["transaction_status"] != "pending" || after["transaction_status"] != "expire" {
			t.Errorf("OVO is %v after 64 s and %v after 66 s", before["transaction_status"], after["transaction_status"])
		}
		if _, got := s.send("POST", "/v2/charge", order("ovo", "no-phone", nil)); got["status_code"] != "400" {
			t.Errorf("OVO without a phone: %v", got)
		}

		s = open(t, 2*time.Minute) // too slow for OVO
		s.send("POST", "/v2/charge", order("ovo", "a", phone))
		time.Sleep(3 * time.Minute)
		if _, got := s.status("a"); got["transaction_status"] != "expire" {
			t.Errorf("OVO after a slow customer: %v", got)
		}

		s = open(t, time.Minute)
		_, made := s.send("POST", "/v2/charge", order("shopeepay", "a", nil))
		_, found := s.status("a")
		if made["transaction_status"] != "pending" || found["transaction_status"] != "PENDING" || found["status_code"] != "200" || !reflect.DeepEqual(made["actions"], found["actions"]) || found["actions"] == nil {
			t.Errorf("ShopeePay: %v\n%v", made, found)
		}
		time.Sleep(61 * time.Second)
		if _, found = s.status("a"); found["transaction_status"] != "settlement" || found["actions"] != nil {
			t.Errorf("paid ShopeePay: %v", found)
		}
		time.Sleep(time.Hour)
		if got := s.got(); !slices.Equal(got, []string{"pending", "settlement"}) {
			t.Errorf("webhooks: %v", got)
		}
	})
}

// https://docs.midtrans.com/reference/refund-transaction
func TestRefunds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := open(t, time.Second)
		for _, method := range []string{"qris", "shopeepay"} {
			s.send("POST", "/v2/charge", order(method, method, nil))
		}
		time.Sleep(2 * time.Second)
		for i, tt := range []struct {
			order, key string
			amount     any
			want       string
			status     string
		}{
			{"qris", "r1", 3000, "200", "partial_refund"},
			{"qris", "r1", 3000, "406", "partial_refund"},
			{"qris", "r2", 7001, "414", "partial_refund"},
			{"qris", "r2", nil, "200", "refund"},
			{"qris", "r2", 7000, "406", "refund"},
			{"qris", "r3", 1, "414", "refund"},
			{"shopeepay", "r4", 9999, "414", "settlement"},
			{"shopeepay", "r4", 10000, "200", "refund"},
		} {
			_, got := s.send("POST", "/v2/"+tt.order+"/refund", object{"refund_key": tt.key, "amount": tt.amount, "reason": "why"})
			_, found := s.status(tt.order)
			if got["status_code"] != tt.want || found["transaction_status"] != tt.status || found["status_code"] != "200" {
				t.Errorf("%d: %v, and then the payment is %v", i, got, found)
			}
		}
		_, found := s.status("qris")
		var list []string
		for _, r := range found["refunds"].([]any) {
			r := r.(object)
			list = append(list, fmt.Sprint(r["refund_key"], " ", r["refund_amount"], " ", r["reason"]))
		}
		if !slices.Equal(list, []string{"r1 3000.00 why", "r2 7000.00 why"}) || found["refund_amount"] != "10000.00" {
			t.Errorf("refunds: %v, together %v", list, found["refund_amount"])
		}
		synctest.Wait()
		if n := len(s.got()); n != 7 {
			t.Errorf("%d webhooks, want 2 for each payment and 1 for each of 3 refunds", n)
		}
	})
}

func TestRealKeyIsRefused(t *testing.T) {
	for key, taken := range map[string]bool{fakeKey + "-1": true, "": false, "SB-Mid-server-abc": false, "Mid-server-abc": false} {
		_, err := newMidtrans(func(name string) string {
			return map[string]string{"MIDTRANS_SECRET_KEY": key, "MIDTRANS_SIGNATURE_KEY": "signature-key"}[name]
		})
		if (err == nil) != taken {
			t.Errorf("the key %q: %v", key, err)
		}
	}
}
