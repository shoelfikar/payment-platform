package main

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type money struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

func snapTime(t time.Time) string { return t.In(jakarta).Format(time.RFC3339) }

// createDANA makes a payment by DANA. Our account in the sandbox has no access
// to it, so everything except the check of the request is from the docs.
// https://docs.midtrans.com/reference/direct-debit-api-gopay
func (m *midtrans) createDANA(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrderID string `json:"partnerReferenceNo"`
		Token   string `json:"chargeToken"`
		Until   string `json:"validUpTo"`
		Options []struct {
			Method string `json:"payMethod"`
			Amount money  `json:"transAmount"`
		} `json:"payOptionDetails"`
	}
	if !m.snap.open(w, r, "54", &in) {
		return
	}
	if in.OrderID == "" || "Bearer "+in.Token != r.Header.Get("Authorization") {
		snapAnswer(w, "4005402", "Invalid Mandatory Field chargeToken, partnerReferenceNo", nil)
		return
	}
	if len(in.Options) != 1 || in.Options[0].Method != "DANA" || in.Options[0].Amount.Currency != "IDR" {
		snapAnswer(w, "4005401", "Invalid Field Format payOptionDetails", nil)
		return
	}
	amount, err := strconv.ParseInt(strings.TrimSuffix(in.Options[0].Amount.Value, ".00"), 10, 64)
	if err != nil || amount <= 0 || !strings.HasSuffix(in.Options[0].Amount.Value, ".00") {
		snapAnswer(w, "4005401", "Invalid Field Format transAmount", nil)
		return
	}
	lasts := 15 * time.Minute
	if in.Until != "" {
		until, err := time.Parse(time.RFC3339, in.Until)
		if lasts = time.Until(until); err != nil || lasts < 20*time.Second || lasts > 24*time.Hour {
			snapAnswer(w, "4005401", "Invalid Field Format validUpTo", nil)
			return
		}
	}

	p := &payment{id: "A1" + rand.Text(), orderID: in.OrderID, method: "dana", amount: amount}
	p.link = "https://wallet.invalid/dana/" + p.id
	m.mu.Lock()
	defer m.mu.Unlock()
	// Only a search through BI-SNAP finds it by this ID.
	m.byExternalID[r.Header.Get("X-EXTERNAL-ID")] = p
	m.begin(p, lasts)
	snapAnswer(w, "2005400", "Successful", map[string]any{
		"referenceNo": p.id, "partnerReferenceNo": p.orderID, "webRedirectUrl": p.link, "appRedirectUrl": "",
		"additionalInfo": map[string]any{
			"paymentType": "DANA", "grossAmount": money{rupiah(amount), "IDR"}, "transactionTime": snapTime(p.created), "validUpTo": snapTime(p.expires),
		},
	})
}

// statusDANA finds a payment by DANA.
// https://docs.midtrans.com/reference/get-transaction-status-api
func (m *midtrans) statusDANA(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID         string `json:"originalReferenceNo"`
		ExternalID string `json:"originalExternalId"`
		Service    string `json:"serviceCode"`
	}
	if !m.snap.open(w, r, "55", &in) {
		return
	}
	if in.Service == "" || in.ID+in.ExternalID == "" {
		snapAnswer(w, "4005502", "Invalid Mandatory Field originalExternalId, originalReferenceNo, serviceCode", nil)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.byExternalID[in.ExternalID]
	if in.ID != "" {
		// The sandbox answers 500 for an ID that it does not have.
		if p = m.byID[in.ID]; p == nil || p.method != "dana" {
			snapAnswer(w, "5005501", "Internal Server Error", nil)
			return
		}
	}
	if p == nil {
		snapAnswer(w, "4045501", "Transaction Not Found", nil)
		return
	}
	out := map[string]any{
		"originalPartnerReferenceNo": p.orderID, "originalReferenceNo": p.id, "originalExternalId": in.ExternalID, "serviceCode": "54",
		"latestTransactionStatus": map[string]string{"pending": "03", "settlement": "00", "partial_refund": "04", "refund": "04", "expire": "08"}[p.status],
		"transAmount":             money{rupiah(p.amount), "IDR"},
		"additionalInfo":          map[string]any{"fraudStatus": "accept", "validUpTo": snapTime(p.expires)},
	}
	if !p.settled.IsZero() {
		out["paidTime"] = snapTime(p.settled)
	}
	snapAnswer(w, "2005500", "Request has been processed successfully", out)
}
