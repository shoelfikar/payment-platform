// Command merchant-example is a small shop that receives our notifications. It
// checks them with the public library of Standard Webhooks and not with our
// code, so it also shows whether another developer can.
package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

const maxBody = 1 << 20

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	hook, err := standardwebhooks.NewWebhook(os.Getenv("MERCHANT_WEBHOOK_SECRET"))
	if err != nil {
		log.Fatal("MERCHANT_WEBHOOK_SECRET is empty or broken")
	}
	mux := http.NewServeMux()
	mux.Handle("POST /notifications", newShop(hook))
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

type shop struct {
	hook *standardwebhooks.Webhook
	mu   sync.Mutex
	// shortcut: the IDs are lost on a restart. A real shop stores the ID in the
	// transaction that marks its order as paid.
	seen map[string]bool
}

func newShop(hook *standardwebhooks.Webhook) *shop {
	return &shop{hook: hook, seen: map[string]bool{}}
}

func (s *shop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		code := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			code = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(code)
		return
	}
	// The signature covers the bytes, so check them before reading the JSON.
	if err := s.hook.Verify(body, r.Header); err != nil {
		slog.WarnContext(r.Context(), "refused a notification", "err", err)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in struct {
		Type string `json:"type"`
		Data struct {
			PaymentID      string `json:"payment_id"`
			OrderReference string `json:"order_reference"`
			AmountIDR      int64  `json:"amount_idr"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id := r.Header.Get("webhook-id")
	s.mu.Lock()
	again := s.seen[id]
	s.seen[id] = true
	s.mu.Unlock()
	switch {
	case again:
		slog.InfoContext(r.Context(), "notification came again", "id", id)
	case in.Type == "payment.paid":
		slog.InfoContext(r.Context(), "order paid", "id", id, "payment_id", in.Data.PaymentID, "order_reference", in.Data.OrderReference, "amount_idr", in.Data.AmountIDR)
	}
}
