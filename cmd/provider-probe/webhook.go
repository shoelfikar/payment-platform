package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// inbox is where the webhooks of an experiment arrive.
type inbox interface {
	address(provider string) string
	find(ctx context.Context, client *http.Client, reference string) ([]received, error)
	// exact returns the bytes as they arrived.
	exact(ctx context.Context, client *http.Client, r received) ([]byte, error)
}

// ownInbox is cmd/webhook-inbox, which runs in Compose behind a tunnel.
type ownInbox struct {
	url  string
	list func(ctx context.Context, text string) ([]byte, error)
}

func (i ownInbox) address(provider string) string { return i.url + "/" + provider }

func (i ownInbox) find(ctx context.Context, _ *http.Client, reference string) ([]received, error) {
	raw, err := i.list(ctx, reference)
	if err != nil {
		return nil, err
	}
	var out []received
	for line := range bytes.Lines(raw) {
		var r struct {
			ID       string              `json:"id"`
			Provider string              `json:"provider"`
			At       time.Time           `json:"received_at"`
			Headers  map[string][]string `json:"headers"`
			Body     []byte              `json:"body"`
		}
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, err
		}
		out = append(out, received{id: r.ID, provider: r.Provider, at: r.At, headers: r.Headers, raw: r.Body})
	}
	return out, nil
}

func (i ownInbox) exact(_ context.Context, _ *http.Client, r received) ([]byte, error) {
	return r.raw, nil
}

// listInCompose reads over SSH, because the public address only takes webhooks.
func listInCompose(ctx context.Context, text string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "exec", "-T", "webhook-inbox", "/webhook-inbox", "list", text)
	if host := os.Getenv("DOCKER_SSH_HOST"); host != "" {
		cmd.Env = append(os.Environ(), "DOCKER_HOST=ssh://"+host)
	}
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

// siteInbox reads webhooks that webhook.site received for us. Anyone who knows
// the address can read them too, so it is for sandbox data only.
type siteInbox struct {
	base string
	id   string
}

var webhookSiteID = regexp.MustCompile(`^https://webhook\.site/(?:#!/)?(?:view/)?([0-9a-f-]{36})`)

// inboxFromEnv prefers our own receiver. It returns nil when there is none.
func inboxFromEnv() (inbox, error) {
	if base := os.Getenv("WEBHOOK_URL"); base != "" {
		secret := os.Getenv("WEBHOOK_PATH_SECRET")
		if !strings.HasPrefix(base, "https://") || secret == "" {
			return nil, errors.New("WEBHOOK_URL needs https:// and WEBHOOK_PATH_SECRET")
		}
		return ownInbox{url: strings.TrimRight(base, "/") + "/" + secret, list: listInCompose}, nil
	}
	address := os.Getenv("WEBHOOK_SITE_URL")
	if address == "" {
		return nil, nil
	}
	m := webhookSiteID.FindStringSubmatch(address)
	if m == nil {
		return nil, fmt.Errorf("WEBHOOK_SITE_URL is not a webhook.site address")
	}
	return siteInbox{base: "https://webhook.site", id: m[1]}, nil
}

func (i siteInbox) address(string) string { return i.base + "/" + i.id }

func (i siteInbox) exact(ctx context.Context, client *http.Client, r received) ([]byte, error) {
	return i.get(ctx, client, "/token/"+i.id+"/request/"+r.id+"/raw")
}

type webhook struct {
	ReceivedAt         time.Time       `json:"received_at"`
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
	id       string
	provider string // empty on webhook.site
	at       time.Time
	headers  map[string][]string
	raw      []byte
}

// find lists the webhooks that name the reference. The body is not yet the
// exact bytes, because webhook.site allows 10 requests per minute.
func (i siteInbox) find(ctx context.Context, client *http.Client, reference string) ([]received, error) {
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
		at, err := time.Parse(time.DateTime, r.At) // UTC without a zone
		if err != nil {
			return nil, err
		}
		out = append(out, received{id: r.ID, at: at, headers: r.Headers, raw: []byte(r.Content)})
	}
	return out, nil
}

// get waits when webhook.site asks for it.
func (i siteInbox) get(ctx context.Context, client *http.Client, path string) ([]byte, error) {
	for {
		raw, wait, err := i.once(ctx, client, path)
		if wait == 0 {
			return raw, err
		}
		time.Sleep(wait)
	}
}

func (i siteInbox) once(ctx context.Context, client *http.Client, path string) ([]byte, time.Duration, error) {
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

// dokuWebhook checks the SNAP signature. It covers our own path, the token that
// we gave to DOKU, the body and the time.
func dokuWebhook(secret string, headers map[string][]string, raw []byte) bool {
	first := func(name string) string { return strings.Join(headers[name], ",") }
	token, ok := strings.CutPrefix(first("authorization"), "Bearer ")
	path := "/" + os.Getenv("WEBHOOK_PATH_SECRET") + "/doku"
	want := snapSignature(secret, path, token, raw, first("x-timestamp"))
	return ok && subtle.ConstantTimeCompare([]byte(want), []byte(first("x-signature"))) == 1
}

func webhookStatus(raw []byte) string {
	var n struct {
		// DOKU sends no status for a VA, only for wallets.
		Doku     string `json:"latestTransactionStatus"`
		Midtrans string `json:"transaction_status"`
		Data     struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	// A body that is not an object has no status.
	_ = json.Unmarshal(raw, &n)
	return n.Doku + n.Midtrans + n.Data.Status
}

func readWebhook(p provider, secrets []string, f lostFlow, r received) (webhook, error) {
	key := os.Getenv(p.webhookKey)
	body, err := redact(r.raw, append([]string{key}, secrets...))
	if err != nil {
		return webhook{}, err
	}
	w := webhook{
		ReceivedAt: r.at,
		// webhook.site gives whole seconds, so this can be up to 1 second too low.
		SecondsAfterCreate: r.at.Sub(f.Create.SentAt).Seconds(),
		Status:             webhookStatus(r.raw),
		Body:               body,
		SamePayment:        strings.Contains(string(r.raw), f.id),
		SignatureCheck:     "failed",
		Bytes:              len(r.raw),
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
		if r.raw, err = in.exact(ctx, client, r); err != nil {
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
