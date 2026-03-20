package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// The expected value was made with openssl dgst -sha512 -hmac.
func TestSnapSignature(t *testing.T) {
	got := snapSignature("secret-1", "/v1.0/debit", "token-1", []byte(`{"a":1}`), "2026-12-27T13:00:00+07:00")
	if want := "of2oS9x93vkfme/6DttL+i8FbaRHZFNLKQEpMQ4skWywbxTZUSjtkkle3HEvrFuUxtuQC5EPsx2/V+W5GxVVpg=="; got != want {
		t.Errorf("signature = %s, want %s", got, want)
	}
}

func TestSnapHeaders(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	answer := `{"accessToken":"token-1"}`
	url, client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		signature, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-SIGNATURE"))
		sum := sha256.Sum256([]byte("id-1|" + r.Header.Get("X-TIMESTAMP")))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], signature); err != nil {
			t.Error(err)
		}
		w.Write([]byte(answer))
	})
	s := snap{tokenURL: url, clientID: "id-1", secret: "secret-1", partnerID: "partner-1", channelID: "H2H", keyFile: file}
	h, err := s.headers(context.Background(), client, "/v1.0/debit", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if h["Authorization"] != "Bearer token-1" || h["X-PARTNER-ID"] != "partner-1" || h["CHANNEL-ID"] != "H2H" ||
		h["X-SIGNATURE"] != snapSignature("secret-1", "/v1.0/debit", "token-1", []byte("{}"), h["X-TIMESTAMP"]) {
		t.Errorf("unexpected headers: %v", h)
	}

	answer = `{"responseMessage":"Unauthorized"}`
	s.tokenURL = url + "/other" // the first token is kept
	if _, err := s.headers(context.Background(), client, "/", nil); err == nil {
		t.Error("a refused token was accepted")
	}
	if _, err := (snap{}).headers(context.Background(), client, "/", nil); err == nil {
		t.Error("empty credentials were accepted")
	}
}
