package main

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// snap checks requests of SNAP, the API standard of Bank Indonesia.
// https://docs.midtrans.com/reference/signature-generation
type snap struct {
	clientID, secret, partnerID string
	// key is the public key of the merchant.
	key *rsa.PublicKey
	// doku is for what DOKU does in another way than Midtrans.
	doku bool

	mu     sync.Mutex
	tokens map[string]time.Time
}

const tokenLasts = 900 * time.Second

var fiveDigits = regexp.MustCompile(`^[0-9]{5}$`)

// newSnap returns nil if nothing is set. The key is PKIX in base64, which is a
// PEM file without its first and last line.
func newSnap(clientID, secret, partnerID, key string) (*snap, error) {
	if clientID+secret+partnerID+key == "" {
		return nil, nil
	}
	if clientID == "" || secret == "" || partnerID == "" {
		return nil, errors.New("BI-SNAP needs the client ID, the client secret, the partner ID and the public key")
	}
	der, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, fmt.Errorf("public key: %w", err)
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("public key: %w", err)
	}
	public, ok := parsed.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("the public key is not RSA")
	}
	return &snap{clientID: clientID, secret: secret, partnerID: partnerID, key: public, tokens: map[string]time.Time{}}, nil
}

// snapAnswer writes the fields after the code, which starts with the HTTP
// status.
func snapAnswer(w http.ResponseWriter, code, message string, fields map[string]any) {
	out := map[string]any{"responseCode": code, "responseMessage": message}
	for k, v := range fields {
		out[k] = v
	}
	status, _ := strconv.Atoi(code[:3])
	answer(w, status, out)
}

func (s *snap) signedByMerchant(clientID, timestamp, signature string) bool {
	raw, err := base64.StdEncoding.DecodeString(signature)
	sum := sha256.Sum256([]byte(clientID + "|" + timestamp))
	return err == nil && rsa.VerifyPKCS1v15(s.key, crypto.SHA256, sum[:], raw) == nil
}

func (s *snap) token(w http.ResponseWriter, r *http.Request) {
	id, at := r.Header.Get("X-CLIENT-KEY"), r.Header.Get("X-TIMESTAMP")
	if s.doku && id != s.clientID {
		snapAnswer(w, "4017300", "Unauthorized. Unknown Client", nil)
		return
	}
	if id != s.clientID || !s.signedByMerchant(id, at, r.Header.Get("X-SIGNATURE")) {
		snapAnswer(w, "4017300", "Unauthorized. Signature", nil)
		return
	}
	token := rand.Text()
	s.mu.Lock()
	s.tokens[token] = time.Now().Add(tokenLasts)
	s.mu.Unlock()
	out := map[string]any{"accessToken": token, "tokenType": "Bearer", "expiresIn": int(tokenLasts.Seconds())}
	if s.doku {
		out["additionalInfo"] = ""
	}
	snapAnswer(w, "2007300", "Successful", out)
}

func hexSum(body []byte) string { return fmt.Sprintf("%x", sha256.Sum256(body)) }

// symmetric is the signature of a request with its token.
func (s *snap) symmetric(path, token, bodySum, timestamp string) string {
	mac := hmac.New(sha512.New, []byte(s.secret))
	io.WriteString(mac, strings.Join([]string{"POST", path, token, bodySum, timestamp}, ":"))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// open checks a request and reads its body into in. If something is wrong, it
// answers the request and returns false. The service is the SNAP service code.
func (s *snap) open(w http.ResponseWriter, r *http.Request, service string, in any) bool {
	badToken, badSignature := "Invalid Token (B2B)", "Unauthorized. Signature"
	if s.doku {
		badToken, badSignature = "Access Token Invalid (B2B)", "Unauthorized . Signature Not Match"
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	ends := s.tokens[token]
	s.mu.Unlock()
	if !ok || !time.Now().Before(ends) {
		snapAnswer(w, "401"+service+"01", badToken, nil)
		return false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var body bytes.Buffer
	if err == nil {
		err = json.Compact(&body, raw)
	}
	if err == nil {
		err = json.Unmarshal(raw, in)
	}
	if err != nil {
		snapAnswer(w, "400"+service+"01", "Invalid Field Format", nil)
		return false
	}
	signed := body.Bytes()
	if s.doku {
		// DOKU signs what it read, so an & that came as \u0026 does not fit.
		signed = bytes.ReplaceAll(signed, []byte(`\u0026`), []byte("&"))
	}
	want := s.symmetric(r.URL.Path, token, hexSum(signed), r.Header.Get("X-TIMESTAMP"))
	if !hmac.Equal([]byte(want), []byte(r.Header.Get("X-SIGNATURE"))) || r.Header.Get("X-PARTNER-ID") != s.partnerID {
		snapAnswer(w, "401"+service+"00", badSignature, nil)
		return false
	}
	if s.doku && r.Header.Get("CHANNEL-ID") != "H2H" {
		snapAnswer(w, "400"+service+"01", "Invalid Field Format serviceType", nil)
		return false
	}
	if r.Header.Get("X-EXTERNAL-ID") == "" || !s.doku && !fiveDigits.MatchString(r.Header.Get("CHANNEL-ID")) {
		snapAnswer(w, "400"+service+"02", "Invalid Mandatory Field X-EXTERNAL-ID, CHANNEL-ID", nil)
		return false
	}
	return true
}
