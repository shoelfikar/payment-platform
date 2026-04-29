// Command simulator answers as Midtrans and DOKU, for tests of failures and of
// load. It moves no money, and it does not show that our adapters work with
// them: only the sandboxes do.
//
// Its answers have the form of our recordings of the sandboxes. A rule without a
// recording names its page in the docs. It shares no code with the adapters, so
// that it can find a mistake there.
package main

import (
	"cmp"
	"crypto/tls"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/shoelfikar/payment-platform/internal/selfsigned"
)

const hostMidtrans, hostMidtransSNAP, hostDoku = "api.sandbox.midtrans.com", "merchants.sbx.midtrans.com", "api-sandbox.doku.com"

// routes has the providers that have credentials.
func routes(env func(string) string, payAfter time.Duration) (http.Handler, error) {
	mux := http.NewServeMux()
	none := true
	if env("MIDTRANS_SECRET_KEY") != "" {
		m, err := newMidtrans(env)
		if err != nil {
			return nil, err
		}
		m.payAfter, none = payAfter, false
		mux.Handle(hostMidtrans+"/", m.routes())
		mux.Handle(hostMidtransSNAP+"/", m.routes())
	}
	if env("DOKU_CLIENT_ID") != "" {
		d, err := newDoku(env)
		if err != nil {
			return nil, err
		}
		d.payAfter, none = payAfter, false
		mux.Handle(hostDoku+"/", d.routes())
	}
	if none {
		return nil, errors.New("set MIDTRANS_SECRET_KEY or DOKU_CLIENT_ID")
	}
	return mux, nil
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: simulator <file for its certificate>")
	}
	// How long a customer takes to pay, such as 3s. With 0, nobody pays.
	payAfter, err := time.ParseDuration(cmp.Or(os.Getenv("PAY_AFTER"), "0s"))
	if err != nil {
		log.Fatal("PAY_AFTER: ", err)
	}
	handler, err := routes(os.Getenv, payAfter)
	if err != nil {
		log.Fatal(err)
	}
	cert, ca, err := selfsigned.New(hostMidtrans, hostMidtransSNAP, hostDoku)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[1], ca, 0o644); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{
		Addr: ":443", Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	log.Println("the simulator is ready")
	log.Fatal(srv.ListenAndServeTLS("", ""))
}
