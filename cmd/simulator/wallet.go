package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const dana, shopeepay = "EMONEY_DANA_SNAP", "EMONEY_SHOPEE_PAY_SNAP"

// wallet has the names of a wallet in the answers of DOKU.
type wallet struct{ id, name, channel, webhook string }

var wallets = map[string]*wallet{
	dana:      {"DANA", "DANA Snap Direct Debit", "EMONEY_DANA", "EMONEY_AGGREGATOR_DANA_SNAP_JUMPAPP"},
	shopeepay: {"SHOPEE_PAY", "Shopee Pay", "EMONEY_SHOPEE_PAY", shopeepay},
}

// createWallet makes a payment by DANA or ShopeePay at DOKU. The docs have
// another path for ShopeePay, which answered 404, and urlParam as an object,
// which answered 500.
//
// The simulator has no limit of Rp10,000,000 for DANA. The sandbox answers 401
// above it, and still keeps the payment as PENDING.
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/dana.md
func (d *doku) createWallet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reference string `json:"partnerReferenceNo"`
		Point     string `json:"pointOfInitiation"`
		Until     string `json:"validUpTo"`
		URLs      any    `json:"urlParam"`
		Amount    money  `json:"amount"`
		Info      struct {
			Channel string `json:"channel"`
			Title   string `json:"orderTitle"`
		} `json:"additionalInfo"`
	}
	if !d.open(w, r, "54", &in) {
		return
	}
	// The docs name no default.
	expires, err := time.Now().Add(time.Hour), error(nil)
	if in.Until != "" {
		expires, err = time.Parse(time.RFC3339, in.Until)
	}
	p := &dokuPayment{
		channel: in.Info.Channel, reference: in.Reference, externalID: r.Header.Get("X-EXTERNAL-ID"), amount: amountOf(in.Amount),
		title: in.Info.Title, service: "54", response: "2005400",
	}
	code, message := "", ""
	switch _, list := in.URLs.([]any); {
	case in.URLs == nil:
		code, message = "4005402", "Invalid Mandatory Field urlParam"
	case !list:
		code, message = "5005400", "General Error"
	case in.Point == "":
		code, message = "4005402", "Invalid Mandatory Field {pointOfInitiation}"
	case p.title == "":
		code, message = "4005402", "Invalid Mandatory Field additionalInfo.orderTitle"
	case p.reference == "" || len(p.reference) > 64:
		code, message = "4005402", "Invalid Mandatory Field partnerReferenceNo"
	case wallets[p.channel] == nil:
		code, message = "4005401", "Invalid Field Format additionalInfo.channel"
	case p.amount <= 0:
		code, message = "4005401", "Invalid Field Format amount"
	case err != nil || !expires.After(time.Now()):
		code, message = "4005401", "Invalid Field Format validUpTo"
	}
	if code != "" {
		snapAnswer(w, code, message, nil)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byReference[p.reference] != nil {
		snapAnswer(w, "4095401", "Duplicate partnerReferenceNo", nil)
		return
	}
	if p.amount >= 20_000_000 {
		// DOKU still keeps it.
		p.status, p.response, p.created = "FAILED", "", time.Now()
		d.byReference[p.reference], d.byID[p.externalID] = p, p
		snapAnswer(w, "4035415", "Transaction Not Permitted. High risk transaction", nil)
		return
	}
	d.begin(p, expires)
	out := map[string]any{"referenceNo": p.id, "webRedirectUrl": "https://wallet.invalid/" + wallets[p.channel].id + "?token=" + p.id}
	if p.channel == shopeepay {
		out["additionalInfo"] = map[string]any{"channel": p.channel, "orderTitle": p.title, "serviceType": "H2H"}
	}
	snapAnswer(w, "2005400", "Successful", out)
}

// when is the time of the payment, or of the create if nobody paid.
func (p *dokuPayment) when() time.Time {
	if p.settled.IsZero() {
		return p.created
	}
	return p.settled
}

func (p *dokuPayment) refunded() (sum int64) {
	for _, r := range p.refunds {
		sum += r.amount
	}
	return sum
}

// float writes an amount like DOKU does for a wallet, such as 10000.0.
func float(amount int64) json.Number { return json.Number(fmt.Sprintf("%d.0", amount)) }

func (p *dokuPayment) orderWallet() map[string]any {
	names := wallets[p.channel]
	pay := map[string]any{"status": p.status}
	if p.response != "" {
		pay["response_code"], pay["response_message"] = p.response, "Successful"
	}
	if p.status != "FAILED" {
		pay["approval_code"] = p.id
	}
	out := map[string]any{
		"order":       map[string]any{"invoice_number": p.reference, "amount": float(p.amount)},
		"transaction": map[string]any{"status": p.status, "type": "SALE", "date": utc(p.when()), "original_request_id": p.externalID, "service_code": p.service},
		"acquirer":    map[string]any{"id": names.id, "name": names.name}, "channel": map[string]any{"id": names.channel},
		"additional_info": map[string]any{
			"order_title": p.title, "service_type": "H2H", "channel": p.channel,
			"origin": map[string]any{"product": "DIRECT_API", "system": "direct-debit-core-system", "api_format": "SNAP"},
		},
	}
	// ShopeePay has its own number, which a refund replaces.
	serial, user := any(p.id), ""
	switch {
	case p.status == "FAILED":
		serial = nil
	case len(p.refunds) > 0:
		serial = p.refunds[len(p.refunds)-1].id
	case !p.settled.IsZero():
		user = "doku-simulator"
	}
	if p.channel == shopeepay {
		pay["identifier"] = []any{named("PAYMENT_REFERENCE_ID", p.reference), named("TRANSACTION_SN", serial), named("USER_ID_HASH", user)}
	}

	if len(p.refunds) == 0 {
		pay["date"] = compact(p.when())
		if p.channel == dana {
			out["emoney_payment"], out["emoney_configuration"] = pay, map[string]any{"sub_merchant_id": "simulator"}
		} else {
			out["shopeepay_payment"], out["shopeepay_configuration"] = pay, map[string]any{"store_ext_id": "simulator", "merchant_ext_id": "simulator"}
		}
		return out
	}
	// The last refund replaces the payment. Its amount also replaces that of the
	// order, unless it paid back the rest.
	last := p.refunds[len(p.refunds)-1]
	typ, whole, amount := "PARTIAL_REFUND", "PARTIAL_REFUND", last.amount
	if p.refunded() == p.amount {
		typ, whole, amount = "REFUND", "FULL_REFUND", p.amount
	}
	out["order"] = map[string]any{"invoice_number": p.reference, "amount": float(amount)}
	out["transaction"] = map[string]any{"status": "SUCCESS", "type": typ, "date": utc(last.created), "original_request_id": p.externalID, "service_code": "58"}
	out["service"], out["emoney_payment"] = map[string]any{"id": "EMONEY"}, pay
	out["emoney_refund"] = map[string]any{"date": compact(last.created), "status": "SUCCESS", "identifier": []any{named("refund_id", last.id)}, "responseMessage": "Successful"}
	out["refund"] = map[string]any{"date": utc(last.created), "type": whole, "status": "SUCCESS", "amount": float(last.amount)}
	if p.channel == dana {
		out["emoney_configuration"] = map[string]any{"identifier": []any{named("SUB_MERCHANT_ID", "simulator")}}
	} else {
		out["emoney_configuration"] = map[string]any{
			"identifier": []any{named("MERCHANT_EXT_ID", "simulator"), named("STORE_EXT_ID", "simulator")}, "status": "ACTIVE", "created_date": compact(p.created),
		}
	}
	return out
}

// snapStatus are the codes of SNAP.
// https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/snap.md
func (p *dokuPayment) snapStatus() (code, name string) {
	switch {
	case len(p.refunds) > 0:
		return "04", "REFUNDED"
	case p.status == "SUCCESS":
		return "00", p.status
	case p.status == "PENDING":
		return "03", p.status
	}
	return "06", "FAILED"
}

// debitStatus is the search of SNAP. It only finds a payment by our reference.
func (d *doku) debitStatus(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reference string `json:"originalPartnerReferenceNo"`
		Service   string `json:"serviceCode"`
	}
	if !d.open(w, r, "55", &in) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.byReference[in.Reference]
	switch {
	case in.Service != "55":
		snapAnswer(w, "4005501", "Invalid Field Format serviceCode", nil)
		return
	case p == nil || wallets[p.channel] == nil:
		snapAnswer(w, "4045501", "Transaction Not Found", nil)
		return
	}
	code, name := p.snapStatus()
	out := map[string]any{
		"originalPartnerReferenceNo": p.reference, "originalExternalId": p.externalID, "serviceCode": "55", "latestTransactionStatus": code, "transactionStatusDesc": name,
		// DOKU also fills this for a payment that nobody paid.
		"paidTime": snapTime(p.when()), "transAmount": money{rupiah(p.amount), "IDR"},
		"additionalInfo": map[string]any{"acquirer": map[string]any{"id": wallets[p.channel].id}},
	}
	if p.status != "FAILED" {
		out["originalReferenceNo"] = p.id
	}
	if p.response != "" {
		out["originalResponseCode"], out["originalResponseMessage"] = p.response, "Successful"
	}
	if len(p.refunds) > 0 {
		list := []any{}
		for _, r := range p.refunds {
			list = append(list, map[string]any{
				"refundNo": r.id, "partnerReferenceNo": p.reference, "refundAmount": money{rupiah(r.amount), "IDR"}, "refundStatus": "00",
				"refundDate": snapTime(r.created), "partnerRefundNo": r.reference,
			})
		}
		out["refundHistory"] = list
	}
	snapAnswer(w, "2005500", "Successful", out)
}

// refund pays money back to a wallet.
// https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/dana.md
func (d *doku) refund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Reference string `json:"originalPartnerReferenceNo"`
		Refund    string `json:"partnerRefundNo"`
		Amount    money  `json:"refundAmount"`
		Info      struct {
			Channel string `json:"channel"`
		} `json:"additionalInfo"`
	}
	if !d.open(w, r, "58", &in) {
		return
	}
	amount := amountOf(in.Amount)
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.byReference[in.Reference]
	known := false
	if p != nil {
		for _, old := range p.refunds {
			known = known || old.reference == in.Refund
		}
	}
	switch {
	case wallets[in.Info.Channel] == nil:
		snapAnswer(w, "4005801", "Invalid Field Format additionalInfo.channel", nil)
		return
	case in.Refund == "" || amount <= 0:
		snapAnswer(w, "4005802", "Invalid Mandatory Field partnerRefundNo, refundAmount", nil)
		return
	case p == nil || p.channel != in.Info.Channel || p.settled.IsZero():
		snapAnswer(w, "4045801", "Transaction Not Found", nil)
		return
	case known:
		snapAnswer(w, "4095815", "Transaction Not Permitted. refundNo Already Exist", nil)
		return
	case p.refunded()+amount > p.amount:
		snapAnswer(w, "4035815", "Transaction Not Permitted. Total Refund Exceed Original Transaction Amount", nil)
		return
	}
	made := dokuRefund{rand.Text()[:19], in.Refund, amount, time.Now()}
	out := map[string]any{"originalReferenceNo": p.id, "partnerRefundNo": made.reference, "refundAmount": in.Amount, "refundTime": snapTime(made.created)}
	if p.channel == dana {
		out["originalPartnerReferenceNo"] = rand.Text() // not our reference
	} else {
		made.id = digits(18)
		out["additionalInfo"] = map[string]any{"transactionType": 15, "createTime": snapTime(made.created), "latestTransactionStatus": "00"}
	}
	out["refundNo"] = made.id
	p.refunds = append(p.refunds, made)
	d.notify(p.webhook())
	snapAnswer(w, "2005800", "Successful", out)
}

// webhook has the same status for a payment and for its refund.
func (p *dokuPayment) webhook() map[string]any {
	info := map[string]any{
		"accountType": "WALLET", "origin": map[string]any{"system": "direct-debit-core-system", "product": "DIRECT_API", "apiFormat": "SNAP"},
		"channel": p.channel, "channelId": wallets[p.channel].webhook, "paymentType": "SALE",
	}
	out := map[string]any{
		"originalPartnerReferenceNo": p.reference, "originalExternalId": p.externalID, "originalReferenceNo": p.id,
		"latestTransactionStatus": "00", "transactionStatusDesc": "Success", "amount": money{rupiah(p.amount), "IDR"}, "additionalInfo": info,
	}
	if p.status == "FAILED" {
		out["latestTransactionStatus"], out["transactionStatusDesc"] = "06", "Failed"
		delete(out, "originalReferenceNo")
	}
	if len(p.refunds) == 0 {
		info["orderTitle"] = p.title
		return out
	}
	last := p.refunds[len(p.refunds)-1]
	info["refundNo"], info["partnerRefundNo"], info["refundAmount"] = last.id, last.reference, money{rupiah(last.amount), "IDR"}
	return out
}
