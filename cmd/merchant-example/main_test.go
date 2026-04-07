package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

func TestShop(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	hook, err := standardwebhooks.NewWebhookRaw([]byte("a secret for this test only"))
	if err != nil {
		t.Fatal(err)
	}
	shop := newShop(hook)
	const body = `{"type":"payment.paid","data":{"payment_id":"p1","order_reference":"INV-1","amount_idr":48500}}`
	post := func(body, signed string, at time.Time) int {
		signature, err := hook.Sign("p1.paid", at, []byte(signed))
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/notifications", strings.NewReader(body))
		r.Header.Set("webhook-id", "p1.paid")
		r.Header.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
		r.Header.Set("webhook-signature", signature)
		w := httptest.NewRecorder()
		shop.ServeHTTP(w, r)
		return w.Code
	}

	if code := post(strings.Replace(body, "48500", "1", 1), body, time.Now()); code != 401 {
		t.Errorf("a changed amount got %d", code)
	}
	if code := post(body, body, time.Now().Add(-time.Hour)); code != 401 {
		t.Errorf("an old notification got %d", code)
	}
	large := strings.Repeat(" ", maxBody+1)
	if code := post(large, large, time.Now()); code != 413 {
		t.Errorf("a large body got %d", code)
	}
	if strings.Contains(log.String(), "order paid") {
		t.Fatal("a refused notification paid the order")
	}
	for range 3 {
		if code := post(body, body, time.Now()); code != 200 {
			t.Errorf("a correct notification got %d", code)
		}
	}
	if n := strings.Count(log.String(), "order paid"); n != 1 {
		t.Errorf("the order was paid %d times", n)
	}
}
