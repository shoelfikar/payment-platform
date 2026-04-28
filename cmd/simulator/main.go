// Command simulator answers as Midtrans, for tests of failures and of load. It
// moves no money, and it does not show that our adapter works with Midtrans:
// only the sandbox does.
//
// Its answers have the form of our recordings of the sandbox. A rule without a
// recording names its page in the docs. It shares no code with the adapter, so
// that it can find a mistake there.
package main

import (
	"cmp"
	"crypto/tls"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/shoelfikar/payment-platform/internal/selfsigned"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: simulator <file for its certificate>")
	}
	// How long a customer takes to pay, such as 3s. With 0, nobody pays.
	payAfter, err := time.ParseDuration(cmp.Or(os.Getenv("PAY_AFTER"), "0s"))
	if err != nil {
		log.Fatal("PAY_AFTER: ", err)
	}
	m, err := newMidtrans(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	m.payAfter = payAfter
	cert, ca, err := selfsigned.New("api.sandbox.midtrans.com", "merchants.sbx.midtrans.com")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[1], ca, 0o644); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{
		Addr: ":443", Handler: m.routes(), ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	log.Println("the simulator is ready")
	log.Fatal(srv.ListenAndServeTLS("", ""))
}
