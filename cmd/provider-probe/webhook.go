package main

import (
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// inbox reads webhooks that webhook.site received for us. Anyone who knows the
// address can read them too, so it is for sandbox data only.
type inbox struct {
	base string
	id   string
}

var webhookSiteID = regexp.MustCompile(`^https://webhook\.site/(?:#!/)?(?:view/)?([0-9a-f-]{36})`)

func inboxFromEnv() (*inbox, error) {
	address := os.Getenv("WEBHOOK_SITE_URL")
	if address == "" {
		return nil, nil
	}
	m := webhookSiteID.FindStringSubmatch(address)
	if m == nil {
		return nil, fmt.Errorf("WEBHOOK_SITE_URL is not a webhook.site address")
	}
	return &inbox{base: "https://webhook.site", id: m[1]}, nil
}

func (i inbox) address() string { return i.base + "/" + i.id }

type webhook struct {
	ReceivedAt         string          `json:"received_at"`
	SecondsAfterCreate float64         `json:"seconds_after_create"`
	Status             string          `json:"status"`
	Body               json.RawMessage `json:"body"`
	// SamePayment is true when the body holds the ID that the proxy saw.
	SamePayment bool `json:"same_payment"`
	// SignatureCheck is passed, failed or no_key.
	SignatureCheck string `json:"signature_check"`
	Bytes          int    `json:"bytes"`
	// ChangedBytesAccepted counts the bytes that can change without the check
	// noticing it. It is empty when the check did not pass.
	ChangedBytesAccepted *int `json:"changed_bytes_accepted,omitempty"`
}

type received struct {
	id      string
	at      string
	headers map[string][]string
	raw     []byte
}

// find lists the webhooks that name the reference. The body is not yet the
// exact bytes, because webhook.site allows 10 requests per minute.
func (i inbox) find(ctx context.Context, client *http.Client, reference string) ([]received, error) {
	raw, err := i.get(ctx, client, "/token/"+i.id+"/requests?sorting=oldest&per_page=100")
	if err != nil {
		return nil, err
	}
	var list struct {
		Data []struct {
			ID      string              `json:"uuid"`
			At      string              `json:"created_at"`
			Content string              `json:"content"`
			Headers map[string][]string `json:"headers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	var out []received
	for _, r := range list.Data {
		if !strings.Contains(r.Content, reference) {
			continue
		}
		out = append(out, received{r.ID, r.At, r.Headers, []byte(r.Content)})
	}
	return out, nil
}

// get waits when webhook.site asks for it.
func (i inbox) get(ctx context.Context, client *http.Client, path string) ([]byte, error) {
	for {
		raw, wait, err := i.once(ctx, client, path)
		if wait == 0 {
			return raw, err
		}
		time.Sleep(wait)
	}
}

func (i inbox) once(ctx context.Context, client *http.Client, path string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, i.base+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 120 {
			return nil, time.Duration(seconds) * time.Second, nil
		}
	}
	raw, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode != http.StatusOK {
		err = fmt.Errorf("webhook.site answered HTTP %d", res.StatusCode)
	}
	return raw, 0, err
}

// midtransWebhook checks signature_key, which covers three fields only. The key
// is the Signature Secret Key, not the server key.
// https://docs.midtrans.com/docs/https-notification-webhooks
func midtransWebhook(key string, _ map[string][]string, raw []byte) bool {
	var n struct {
		Order     string `json:"order_id"`
		Code      string `json:"status_code"`
		Amount    string `json:"gross_amount"`
		Signature string `json:"signature_key"`
	}
	if json.Unmarshal(raw, &n) != nil {
		return false
	}
	sum := sha512.Sum512([]byte(n.Order + n.Code + n.Amount + key))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(n.Signature)) == 1
}

// xenditWebhook checks a fixed token. Xendit does not sign the body.
func xenditWebhook(token string, headers map[string][]string, raw []byte) bool {
	got := headers["x-callback-token"]
	return len(got) == 1 && json.Valid(raw) && subtle.ConstantTimeCompare([]byte(token), []byte(got[0])) == 1
}

func webhookStatus(raw []byte) string {
	var n struct {
		Midtrans string `json:"transaction_status"`
		Data     struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	// A body that is not an object has no status.
	_ = json.Unmarshal(raw, &n)
	return n.Midtrans + n.Data.Status
}

func readWebhook(p provider, secrets []string, f lostFlow, r received) (webhook, error) {
	key := os.Getenv(p.webhookKey)
	body, err := redact(r.raw, append([]string{key}, secrets...))
	if err != nil {
		return webhook{}, err
	}
	w := webhook{
		ReceivedAt:     r.at,
		Status:         webhookStatus(r.raw),
		Body:           body,
		SamePayment:    strings.Contains(string(r.raw), f.id),
		SignatureCheck: "failed",
		Bytes:          len(r.raw),
	}
	// webhook.site gives UTC without a zone.
	if at, err := time.Parse(time.DateTime, r.at); err == nil {
		w.SecondsAfterCreate = at.Sub(f.Create.SentAt.Truncate(time.Second)).Seconds()
	}
	switch {
	case key == "":
		w.SignatureCheck = "no_key"
	case p.verify(key, r.headers, r.raw):
		w.SignatureCheck = "passed"
		accepted := 0
		for i := range r.raw {
			changed := append([]byte(nil), r.raw...)
			changed[i] ^= 1
			if p.verify(key, r.headers, changed) {
				accepted++
			}
		}
		w.ChangedBytesAccepted = &accepted
	}
	return w, nil
}

// awaitWebhooks waits for a webhook with a final status, or for any webhook
// when the payment stays open.
func awaitWebhooks(ctx context.Context, client *http.Client, in inbox, p provider, secrets []string, f *lostFlow, final bool, w waits) error {
	var list []received
	var err error
	for done, i := false, 0; !done && i < w.hookTries; i++ {
		time.Sleep(w.hookPoll)
		if list, err = in.find(ctx, client, f.reference); err != nil {
			return err
		}
		for _, r := range list {
			done = done || !final || !strings.EqualFold(webhookStatus(r.raw), "pending")
		}
	}
	for _, r := range list {
		if r.raw, err = in.get(ctx, client, "/token/"+in.id+"/request/"+r.id+"/raw"); err != nil {
			return err
		}
		hook, err := readWebhook(p, secrets, *f, r)
		if err != nil {
			return err
		}
		f.Webhooks = append(f.Webhooks, hook)
	}
	return nil // the fixture shows what arrived
}
