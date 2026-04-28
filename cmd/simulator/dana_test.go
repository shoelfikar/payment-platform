package main

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// The docs have an example with a key, and what it signs.
// https://docs.midtrans.com/reference/signature-generation
func TestSignatureOfTheDocs(t *testing.T) {
	const (
		key             = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAlWbtlh3eM+bW3n5AFj42wddC4L7tQqbLiCFbTv8K67yng9iwK5mEn+UMXiRhvB2JVWFafCPPxFamsiVG3MjneGjC0BYgmpmw4qXnAnyO3nCdCuPtmZ3ljhKvSTPdWZxrcLi1Xa9V/+Pzb8hrjb5iwMn6SZFNeMmZYgFKiSeueo6TPln2PoTqXCzs1HtsM8eUVe8GAsjJe/3dYl992nyXOpG21GgNu8o5T3WOptPg6GdDTWkTWUu483yRbVVy04Pz4L8DDZTDv+WcsAViDn1rA/jB1Auj/UGKx2ovGcBH/a/hor5TbABbODU6cPTHT54K3sSZtvZNV4eFDB1f/4wdfwIDAQAB"
		bySHA256withRSA = "iv5YorKVVFOFS59l0HChDvPe+HeoE/jY5CfVgCg5i16nj5/DVnKg49ilkv8PyeU7y38apHhgO+cUrvkfUs5BhDD69yLn7xp8hzN9RcR0UDy5+nCrQ3GGCVSzZJvlEXN+TB0j4Q6pMsjrq4+YRoyDa4mTlsjJTU9aGjLRFBYgY4MyMQ5x11JyLnoFwbS8TJ5e/q4mUozrp49VyHe7OQSFnJNwvMSFrDyAIxoOK0IZQIlY29PaDIFcWoR+RJAY42H2FryjJcPpNfeercbkj9jsBLV3wmEKiNoN6lgFFLk5QicDnAAQzL45s92EYeCqDNuTTJOydaJbUqEo1d/ZPVNBtQ=="
	)
	s, err := newSnap("G1234325-SNAP", "fdppqbF5wq7vVegyvsV1CROMv646nJ7A", "BMRI", key)
	if err != nil {
		t.Fatal(err)
	}
	if !s.signedByMerchant("G1234325-SNAP", "2023-07-31T07:10:00+07:00", bySHA256withRSA) {
		t.Error("the signature for a token is refused")
	}
	if s.signedByMerchant("G1234325-SNAP", "2023-07-31T07:10:01+07:00", bySHA256withRSA) {
		t.Error("the signature passes for another time")
	}
	got := s.symmetric("/v1.0/debit/payment-host-to-host", "gp9HjjEj813Y9JGoqwOeOPWbnt4CupvIJbU1Mmu4a11MNDZ7Sg5u9a", "56fa5f4999ad8014de49d7898c1d1d53472569db8999de3c1b752a0dd181e98c", "2020-01-01T00:00:00+07:00")
	if want := "FSlidRHe4ow9qppNifGVQNcdv67lBjgCiP0BHylh+IKXo4fs2rHaGsFNUY0N8t0rPlZs4iAHAOCDklnCccwuJw=="; got != want {
		t.Errorf("the signature of a request is %s", got)
	}
}

func TestDANA(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s := open(t, time.Minute)
		if s.snap, err = newSnap("client", "secret", "partner", base64.StdEncoding.EncodeToString(der)); err != nil {
			t.Fatal(err)
		}
		const at = "2026-04-28T17:00:00+07:00"
		sign := func(client string) string {
			sum := sha256.Sum256([]byte(client + "|" + at))
			signature, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
			if err != nil {
				t.Fatal(err)
			}
			return base64.StdEncoding.EncodeToString(signature)
		}
		signed := sign("client")
		ask := func(client, signature string) (int, object) {
			return s.send("POST", "/v1.0/access-token/b2b", object{"grantType": "client_credentials"}, "X-CLIENT-KEY", client, "X-TIMESTAMP", at, "X-SIGNATURE", signature)
		}
		for _, bad := range [][2]string{{"other", sign("other")}, {"other", signed}, {"client", "AAAA"}, {"client", ""}} {
			if code, got := ask(bad[0], bad[1]); code != 401 || got["responseCode"] != "4017300" {
				t.Errorf("a token for %q: HTTP %d %v", bad[0], code, got)
			}
		}
		_, got := ask("client", signed)
		// The docs show expiresIn as a string, but the sandbox sent a number.
		if got["responseCode"] != "2007300" || got["expiresIn"] != 900.0 {
			t.Fatalf("token: %v", got)
		}
		token := got["accessToken"].(string)

		// change replaces headers after the request is signed.
		post := func(path, externalID string, in object, change ...string) (int, object) {
			t.Helper()
			body, _ := json.Marshal(in)
			mac := hmac.New(sha512.New, []byte("secret"))
			fmt.Fprintf(mac, "POST:%s:%s:%x:%s", path, token, sha256.Sum256(body), at)
			headers := []string{"Authorization", "Bearer " + token, "X-TIMESTAMP", at, "X-SIGNATURE", base64.StdEncoding.EncodeToString(mac.Sum(nil)),
				"X-PARTNER-ID", "partner", "X-EXTERNAL-ID", externalID, "CHANNEL-ID", "12345"}
			return s.send("POST", path, in, append(headers, change...)...)
		}
		const create, search = "/v1.0/debit/payment-host-to-host", "/v1.0/debit/status"
		in := func(amount, until string) object {
			return object{"partnerReferenceNo": "ref", "chargeToken": token, "merchantId": "partner", "validUpTo": until,
				"payOptionDetails": []any{object{"payMethod": "DANA", "payOption": "DANA", "transAmount": object{"value": amount, "currency": "IDR"}}}}
		}
		hour := snapTime(time.Now().Add(time.Hour))
		for name, tt := range map[string]struct {
			in     object
			change []string
			want   string
		}{
			"another signature":   {in("10000.00", hour), []string{"X-SIGNATURE", "AAAA"}, "4015400"},
			"another time":        {in("10000.00", hour), []string{"X-TIMESTAMP", "2026-04-28T17:00:01+07:00"}, "4015400"},
			"another partner":     {in("10000.00", hour), []string{"X-PARTNER-ID", "other"}, "4015400"},
			"another token":       {in("10000.00", hour), []string{"Authorization", "Bearer other"}, "4015401"},
			"no external ID":      {in("10000.00", hour), []string{"X-EXTERNAL-ID", ""}, "4005402"},
			"no channel":          {in("10000.00", hour), []string{"CHANNEL-ID", "1234"}, "4005402"},
			"no cents":            {in("10000", hour), nil, "4005401"},
			"longer than one day": {in("10000.00", snapTime(time.Now().Add(25*time.Hour))), nil, "4005401"},
		} {
			if code, got := post(create, "ref", tt.in, tt.change...); got["responseCode"] != tt.want || fmt.Sprint(code) != tt.want[:3] {
				t.Errorf("%s: HTTP %d %v, want %s", name, code, got, tt.want)
			}
		}
		if code, got := post(search, "x1", object{"originalExternalId": "ref", "serviceCode": "54"}); code != 404 || got["responseCode"] != "4045501" {
			t.Errorf("a refused create is found: HTTP %d %v", code, got)
		}
		if code, got := post(search, "x1", object{"originalReferenceNo": "ref", "serviceCode": "54"}); code != 500 || got["responseCode"] != "5005501" {
			t.Errorf("an unknown ID: HTTP %d %v", code, got)
		}

		code, made := post(create, "ref", in("10000.00", hour))
		id, _ := made["referenceNo"].(string)
		if code != 200 || made["responseCode"] != "2005400" || id == "" || made["webRedirectUrl"] == "" {
			t.Fatalf("create: HTTP %d %v", code, made)
		}
		for _, want := range []string{"03", "00", "04"} {
			_, got := post(search, "x2", object{"originalExternalId": "ref", "serviceCode": "54"})
			if got["latestTransactionStatus"] != want || got["originalReferenceNo"] != id || (got["paidTime"] != nil) != (want != "03") {
				t.Errorf("want status %s: %v", want, got)
			}
			switch want {
			case "03":
				time.Sleep(61 * time.Second)
				if _, got := s.status("ref"); got["status_code"] != "404" {
					t.Errorf("DANA is found by its order: %v", got)
				}
			case "00":
				if _, got := s.send("POST", "/v2/"+id+"/refund", object{"refund_key": "r", "amount": 3000}); got["status_code"] != "200" || got["order_id"] != id || got["transaction_id"] != nil {
					t.Errorf("refund: %v", got)
				}
			}
		}
		if got := s.got(); got != nil {
			t.Errorf("DANA sent webhooks: %v", got)
		}
		time.Sleep(15 * time.Minute)
		if code, got := post(search, "x3", object{"originalExternalId": "ref", "serviceCode": "54"}); code != 401 || got["responseCode"] != "4015501" {
			t.Errorf("an old token: HTTP %d %v", code, got)
		}
	})
}
