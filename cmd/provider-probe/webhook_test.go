package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The signature was made with: printf 'ref-120010000.00key-1' | shasum -a 512
const signedWebhook = `{"transaction_status":"settlement","transaction_id":"id-1","status_code":"200","order_id":"ref-1","gross_amount":"10000.00","signature_key":"c907491ad819c1d600fc8ac727fa0eeff59700d311822239f47d20fc902b182766161a132de6613cdfb9c963da12fae21d4d14e898fc7f07052cf5d36d2a1cb5"}`

func TestMidtransWebhookSignature(t *testing.T) {
	check := func(body string) bool { return midtransWebhook("key-1", nil, []byte(body)) }
	if !check(signedWebhook) {
		t.Error("a genuine webhook was refused")
	}
	for _, change := range [][2]string{{"ref-1", "ref-2"}, {`"200"`, `"201"`}, {"10000.00", "90000.00"}} {
		if check(strings.Replace(signedWebhook, change[0], change[1], 1)) {
			t.Errorf("a webhook with %s was accepted", change[1])
		}
	}
	// The signature leaves this field out, so the check cannot see the change.
	if !check(strings.Replace(signedWebhook, "settlement", "expire", 1)) {
		t.Error("the status is signed after all, update the report")
	}
	if midtransWebhook("key-2", nil, []byte(signedWebhook)) || check("{") {
		t.Error("a webhook with a wrong key or a broken body was accepted")
	}
}

func TestXenditWebhookToken(t *testing.T) {
	headers := map[string][]string{"x-callback-token": {"token-1"}}
	if !xenditWebhook("token-1", headers, []byte("{}")) {
		t.Error("a genuine webhook was refused")
	}
	if xenditWebhook("token-1", map[string][]string{"x-callback-token": {"token-2"}}, []byte("{}")) || xenditWebhook("token-1", nil, []byte("{}")) {
		t.Error("a wrong or missing token was accepted")
	}
}

func TestAwaitWebhooksKeepsOurPaymentOnly(t *testing.T) {
	t.Setenv("TEST_WEBHOOK_KEY", "key-1")
	calls := 0
	host, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			fmt.Fprint(w, signedWebhook)
			return
		}
		if calls++; calls == 1 {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"uuid":"a","created_at":"2026-12-27 07:00:09","content":"ref-1"},{"uuid":"b","content":"ref-9"}]}`)
	})
	f := lostFlow{reference: "ref-1", id: "id-1", Create: fixture{SentAt: time.Date(2026, 12, 27, 7, 0, 2, 0, time.UTC)}}
	err := awaitWebhooks(context.Background(), client, siteInbox{base: host, id: "x"}, provider{webhookKey: "TEST_WEBHOOK_KEY", verify: midtransWebhook}, nil, &f, true, waits{hookPoll: time.Millisecond, hookTries: 3})
	if err != nil || len(f.Webhooks) != 1 {
		t.Fatalf("webhooks = %+v, %v", f.Webhooks, err)
	}
	h := f.Webhooks[0]
	if h.SignatureCheck != "passed" || !h.SamePayment || h.Status != "settlement" || h.SecondsAfterCreate != 7 || *h.ChangedBytesAccepted == 0 || *h.ChangedBytesAccepted >= h.Bytes {
		t.Errorf("webhook = %+v", h)
	}
	if strings.Contains(string(h.Body), "id-1") || !strings.Contains(string(h.Body), `"signature_key":"[REDACTED]"`) {
		t.Errorf("body is not redacted: %s", h.Body)
	}
}

func TestInboxFromEnv(t *testing.T) {
	const id = "0a1b2c3d-0000-4000-8000-000000000000"
	for address, want := range map[string]string{
		"https://webhook.site/" + id:           id,
		"https://webhook.site/#!/view/" + id:   id,
		"https://webhook.site.evil.test/" + id: "",
	} {
		t.Setenv("WEBHOOK_SITE_URL", address)
		in, err := inboxFromEnv()
		site, _ := in.(siteInbox)
		if (err == nil) != (want != "") || site.id != want {
			t.Errorf("%s gives %v, %v", address, in, err)
		}
	}
}

func TestInboxWaitsWhenLimited(t *testing.T) {
	calls := 0
	host, client := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, "ok")
	})
	if raw, err := (siteInbox{base: host}).get(context.Background(), client, "/"); err != nil || string(raw) != "ok" {
		t.Errorf("got %q, %v", raw, err)
	}
}

func TestReadWebhookWithoutAPass(t *testing.T) {
	p := provider{webhookKey: "TEST_WEBHOOK_KEY", verify: midtransWebhook}
	for key, want := range map[string]string{"": "no_key", "key-2": "failed"} {
		t.Setenv("TEST_WEBHOOK_KEY", key)
		h, err := readWebhook(p, nil, lostFlow{}, received{raw: []byte(signedWebhook)})
		if err != nil || h.SignatureCheck != want || h.ChangedBytesAccepted != nil {
			t.Errorf("key %q: %+v, %v", key, h, err)
		}
	}
}

func TestOwnInboxComesFirst(t *testing.T) {
	t.Setenv("WEBHOOK_SITE_URL", "https://webhook.site/0a1b2c3d-0000-4000-8000-000000000000")
	t.Setenv("WEBHOOK_URL", "https://hooks.example.test/")
	t.Setenv("WEBHOOK_PATH_SECRET", "")
	if _, err := inboxFromEnv(); err == nil {
		t.Error("accepted without a secret path")
	}
	t.Setenv("WEBHOOK_PATH_SECRET", "secret-1")
	in, err := inboxFromEnv()
	if err != nil || in.address("midtrans") != "https://hooks.example.test/secret-1/midtrans" {
		t.Errorf("inbox = %v, %v", in, err)
	}
}

func TestOwnInboxReadsExactBytes(t *testing.T) {
	in := ownInbox{list: func(_ context.Context, text string) ([]byte, error) {
		// {"a":1} followed by CRLF
		return []byte(`{"id":"1","provider":"xendit","received_at":"2026-12-27T07:00:09.5Z","headers":{"x-callback-token":["` + text + `"]},"body":"eyJhIjoxfQ0K"}` + "\n"), nil
	}}
	got, err := in.find(context.Background(), nil, "token-1")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	r := got[0]
	if string(r.raw) != "{\"a\":1}\r\n" || r.provider != "xendit" || r.at.Nanosecond() != 5e8 || !xenditWebhook("token-1", r.headers, r.raw) {
		t.Errorf("received = %+v", r)
	}
}

func TestDokuWebhookSignature(t *testing.T) {
	t.Setenv("WEBHOOK_PATH_SECRET", "path")
	body := `{"trxId":"ref-1","paidAmount":{"value":"10000.00"}}`
	const at = "2026-12-27T19:44:15+07:00"
	// The expected value comes from openssl, not from snapSignature:
	// printf 'POST:/path/doku:token-1:<sha256 of body>:<at>' | openssl dgst -sha512 -hmac key -binary | base64
	const signature = "FtkiDL/7xlijdIDmgNB0oGJVFk8Wi9UIjyLFJwIi/s5nCJvRwyRxPxbl8cDn3cA6Igz/7WsAxP06PTPzohs2Uw=="
	for name, c := range map[string]struct {
		key, token, at, body string
		want                 bool
	}{
		"valid":       {"key", "Bearer token-1", at, body, true},
		"other key":   {"other", "Bearer token-1", at, body, false},
		"other token": {"key", "Bearer token-2", at, body, false},
		"no token":    {"key", "", at, body, false},
		"other time":  {"key", "Bearer token-1", "2026-12-27T19:44:16+07:00", body, false},
		"other body":  {"key", "Bearer token-1", at, strings.Replace(body, "10000", "10001", 1), false},
	} {
		headers := map[string][]string{"authorization": {c.token}, "x-timestamp": {c.at}, "x-signature": {signature}}
		if got := dokuWebhook(c.key, headers, []byte(c.body)); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
	}
	if dokuWebhook("key", nil, []byte(body)) {
		t.Error("accepted without headers")
	}
}

func TestVerifyNeedsAWebhook(t *testing.T) {
	t.Setenv("TEST_WEBHOOK_KEY", "token-1")
	p := provider{name: "xendit", webhookKey: "TEST_WEBHOOK_KEY", verify: xenditWebhook}
	hook := func(provider, token string) received {
		return received{provider: provider, headers: map[string][]string{"x-callback-token": {token}}, raw: []byte(`{}`)}
	}
	for name, tt := range map[string]struct {
		list []received
		ok   bool
	}{
		"empty inbox":      {nil, false},
		"another provider": {[]received{hook("doku", "token-1")}, false},
		"wrong token":      {[]received{hook("xendit", "token-1"), hook("xendit", "x")}, false},
		"right token":      {[]received{hook("xendit", "token-1"), hook("doku", "x")}, true},
	} {
		if err := verifyAll(p, nil, tt.list); (err == nil) != tt.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
