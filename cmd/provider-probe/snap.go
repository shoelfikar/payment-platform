package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// snap holds credentials for SNAP, the Bank Indonesia API standard. It is not
// the Midtrans Snap payment page.
type snap struct {
	tokenURL  string
	clientID  string
	secret    string
	partnerID string
	channelID string
	keyFile   string
	// externalID is sent as X-EXTERNAL-ID. Empty means a new one per request.
	externalID string
}

// snapTokens keeps one token per address, so a run stays under the rate limit.
// shortcut: tokens are never renewed, so a run must end within 15 minutes.
var snapTokens = struct {
	sync.Mutex
	byURL map[string]string
}{byURL: map[string]string{}}

const snapTime = "2006-01-02T15:04:05-07:00"

var jakarta = time.FixedZone("WIB", 7*60*60)

func readKey(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s is not a PEM file", path)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s is not an RSA key", path)
	}
	return rsaKey, nil
}

func (s snap) token(ctx context.Context, client *http.Client, timestamp string) (string, error) {
	snapTokens.Lock()
	defer snapTokens.Unlock()
	if token := snapTokens.byURL[s.tokenURL]; token != "" {
		return token, nil
	}
	key, err := readKey(s.keyFile)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(s.clientID + "|" + timestamp))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, bytes.NewReader([]byte(`{"grantType":"client_credentials"}`)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TIMESTAMP", timestamp)
	req.Header.Set("X-CLIENT-KEY", s.clientID)
	req.Header.Set("X-SIGNATURE", base64.StdEncoding.EncodeToString(signature))
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var body struct {
		Token   string `json:"accessToken"`
		Message string `json:"responseMessage"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("token answer, HTTP %d: %w", res.StatusCode, err)
	}
	if body.Token == "" {
		return "", fmt.Errorf("no token, HTTP %d: %s", res.StatusCode, body.Message)
	}
	snapTokens.byURL[s.tokenURL] = body.Token
	return body.Token, nil
}

func snapSignature(secret, path, token string, body []byte, timestamp string) string {
	mac := hmac.New(sha512.New, []byte(secret))
	fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body), timestamp)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// headers signs one POST request. The body must be the exact bytes sent.
func (s snap) headers(ctx context.Context, client *http.Client, path string, body []byte) (map[string]string, error) {
	if s.clientID == "" || s.secret == "" || s.partnerID == "" {
		return nil, errors.New("SNAP client ID, client secret or partner ID is empty")
	}
	timestamp := time.Now().In(jakarta).Format(snapTime)
	token, err := s.token(ctx, client, timestamp)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Authorization": "Bearer " + token,
		"X-TIMESTAMP":   timestamp,
		"X-SIGNATURE":   snapSignature(s.secret, path, token, body, timestamp),
		"X-PARTNER-ID":  s.partnerID,
		"X-EXTERNAL-ID": cmp.Or(s.externalID, rand.Text()),
		"CHANNEL-ID":    s.channelID,
	}, nil
}
