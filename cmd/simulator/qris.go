package main

import (
	"net/http"
	"time"
)

// QRIS at DOKU is from the docs, because we have no merchant ID for it. Only the
// refusal of another merchant is recorded. The docs have no form of a webhook,
// so there is none.
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/qris.md

func (d *doku) createQRIS(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reference string `json:"partnerReferenceNo"`
		Amount    money  `json:"amount"`
		Merchant  string `json:"merchantId"`
		Terminal  string `json:"terminalId"`
		Until     string `json:"validityPeriod"`
		Info      struct {
			PostalCode string `json:"postalCode"`
			FeeType    string `json:"feeType"`
		} `json:"additionalInfo"`
	}
	if !d.open(w, r, "47", &in) {
		return
	}
	expires, err := time.Now().Add(30*24*time.Hour), error(nil)
	if in.Until != "" {
		expires, err = time.Parse(time.RFC3339, in.Until)
	}
	p := &dokuPayment{channel: qris, reference: in.Reference, externalID: r.Header.Get("X-EXTERNAL-ID"), amount: amountOf(in.Amount)}
	code, message := "", ""
	switch {
	case d.merchantID == "" || in.Merchant != d.merchantID:
		code, message = "4044708", "Invalid Merchant"
	case p.reference == "" || len(p.reference) > 64 || in.Terminal != d.terminalID || !fiveDigits.MatchString(in.Info.PostalCode) || in.Info.FeeType != "1":
		code, message = "4004702", "Invalid Mandatory Field partnerReferenceNo, terminalId, additionalInfo"
	case p.amount <= 0:
		code, message = "4004701", "Invalid Field Format amount"
	case err != nil || !expires.After(time.Now()):
		code, message = "4004701", "Invalid Field Format validityPeriod"
	}
	if code != "" {
		snapAnswer(w, code, message, nil)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byReference[p.reference] != nil {
		snapAnswer(w, "4094701", "Duplicate partnerReferenceNo", nil)
		return
	}
	d.begin(p, expires)
	snapAnswer(w, "2004700", "Successful", map[string]any{
		"referenceNo": p.id, "partnerReferenceNo": p.reference, "qrContent": "simulator-qris-" + p.id, "terminalId": in.Terminal,
		"additionalInfo": map[string]any{"validityPeriod": snapTime(p.expires), "postalCode": in.Info.PostalCode, "feeType": in.Info.FeeType},
	})
}

// statusQRIS needs the ID that DOKU gave. The page of QRIS lists no codes, so
// these are from the search of SNAP, and 06 after the end is a guess.
func (d *doku) statusQRIS(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID        string `json:"originalReferenceNo"`
		Reference string `json:"originalPartnerReferenceNo"`
		Service   string `json:"serviceCode"`
		Merchant  string `json:"merchantId"`
	}
	if !d.open(w, r, "51", &in) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.byReference[in.Reference]
	switch {
	case d.merchantID == "" || in.Merchant != d.merchantID:
		snapAnswer(w, "4045108", "Invalid Merchant", nil)
		return
	case in.Service != "47":
		snapAnswer(w, "4005101", "Invalid Field Format serviceCode", nil)
		return
	case p == nil || p.channel != qris || p.id != in.ID:
		snapAnswer(w, "4045101", "Transaction Not Found", nil)
		return
	}
	code, name := p.snapStatus()
	out := map[string]any{
		"originalReferenceNo": p.id, "originalPartnerReferenceNo": p.reference, "serviceCode": "47",
		"latestTransactionStatus": code, "transactionStatusDesc": name, "amount": money{rupiah(p.amount), "IDR"},
	}
	if !p.settled.IsZero() {
		out["paidTime"] = snapTime(p.settled)
		out["feeAmount"] = money{"0.00", "IDR"}
		out["additionalInfo"] = map[string]any{"approvalCode": p.id[:6], "issuerName": "simulator", "terminalId": d.terminalID}
	}
	snapAnswer(w, "2005100", "Successful", out)
}
