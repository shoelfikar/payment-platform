package main

import (
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// A customer who does nothing makes DOKU wait this long.
const ovoWaits = 70*time.Second + 500*time.Millisecond

// blockedPhone is a number of the sandbox that OVO refuses.
const blockedPhone = "081244444444"

var ovoPhone = regexp.MustCompile(`^[0-9]{9,15}$`)

type ovoPayment struct {
	reference, phone string
	amount           int64
	number           int
	done             chan struct{} // closed after the customer did something

	// These are empty until then.
	code, approval string
	trace          int
	at             time.Time
}

// payOVO answers after the customer did something in the app of OVO. The payment
// goes on if the merchant hangs up. DOKU sends no webhook for it.
// https://docs.doku.com/developers/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment.md
func (d *doku) payOVO(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Client struct {
			ID string `json:"id"`
		} `json:"client"`
		Order struct {
			Reference string `json:"invoice_number"`
			Amount    int64  `json:"amount"`
		} `json:"order"`
		OVO *struct {
			Phone string `json:"ovo_id"`
		} `json:"ovo_info"`
		Security *struct {
			Sum string `json:"check_sum"`
		} `json:"security"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in)
	status, problem := http.StatusBadRequest, ""
	switch {
	case err != nil:
		problem = "the body is not the JSON that we expect"
	case in.Order.Reference == "":
		problem = "order.invoice_number is required"
	case in.OVO == nil:
		problem = "ovo_info is required"
	case in.Security == nil:
		problem = "security is required"
	case !ovoPhone.MatchString(in.OVO.Phone):
		problem = "ovo_info.ovo_id is not valid"
	case in.Order.Amount <= 0:
		problem = "order.amount should greater than 0"
	case in.Client.ID != d.clientID:
		status, problem = http.StatusNotFound, "merchant is not found"
	case !hmac.Equal([]byte(d.checksum(in.Order.Amount, in.Order.Reference, in.OVO.Phone)), []byte(in.Security.Sum)):
		status, problem = http.StatusForbidden, "security.check_sum is not match"
	}
	order := map[string]any{"invoice_number": in.Order.Reference, "amount": in.Order.Amount}
	if problem != "" {
		out := map[string]any{"order": order, "error": map[string]string{"message": problem}}
		if in.OVO != nil {
			out["ovo_info"] = map[string]any{"ovo_id": in.OVO.Phone}
		}
		answer(w, status, out)
		return
	}

	d.mu.Lock()
	p, again := d.ovo[in.Order.Reference], true
	if p == nil {
		p, again = &ovoPayment{reference: in.Order.Reference, phone: in.OVO.Phone, amount: in.Order.Amount, number: len(d.ovo) + 1, done: make(chan struct{})}, false
		d.ovo[p.reference] = p
		d.ask(p)
	}
	d.mu.Unlock()
	// The same order does not wait a second time.
	if !again {
		select {
		case <-p.done:
		case <-r.Context().Done():
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	info := p.info()
	pay := p.fields()
	maps.Copy(pay, map[string]any{"ovo_points_used": 0, "ovo_points_balance": p.points(), "ovo_points_earned": 0})
	if p.at.IsZero() {
		pay["date"] = compact(time.Now())
		delete(pay, "cash_used")
		delete(pay, "cash_balance")
		delete(info, "ovo_account_name")
	}
	answer(w, http.StatusOK, map[string]any{
		"client": map[string]any{"id": d.clientID}, "order": map[string]any{"invoice_number": p.reference, "amount": p.amount},
		"ovo_info": info, "ovo_configuration": ovoMerchant, "ovo_payment": pay, "security": map[string]any{"check_sum": in.Security.Sum},
	})
}

// checksum takes the place of a signature.
func (d *doku) checksum(amount int64, reference, phone string) string {
	return hexSum([]byte(fmt.Sprint(amount) + d.clientID + reference + phone + d.secret))
}

// ask sends the payment to the phone. The caller has the lock.
func (d *doku) ask(p *ovoPayment) {
	wait, code := ovoWaits, "68"
	switch {
	// OVO knows numbers that start with 08, and refuses these at once.
	case p.phone == blockedPhone || !strings.HasPrefix(p.phone, "08"):
		wait, code = 0, "14"
	case p.amount > 10_000_000:
		wait, code = 0, "61"
	case d.payAfter > 0 && d.payAfter < ovoWaits:
		wait, code = d.payAfter, "00"
	}
	time.AfterFunc(wait, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		p.code, p.at = code, time.Now()
		if code == "00" {
			p.trace, p.approval = 100_000+p.number, digits(6)
		}
		close(p.done)
	})
}

var ovoMerchant = map[string]any{"merchant_id": "simulator", "store_code": "simulator", "mid": "simulator", "tid": "simulator"}

func (p *ovoPayment) info() map[string]any {
	out := map[string]any{"ovo_id": p.phone, "ovo_account_name": "Simulator"}
	if p.code == "14" || p.code == "61" {
		delete(out, "ovo_account_name")
	}
	return out
}

func (p *ovoPayment) points() int {
	if p.code == "00" {
		return 10_000_000
	}
	return 0
}

// fields is what the create and a search both say about the payment.
func (p *ovoPayment) fields() map[string]any {
	out := map[string]any{"status": "FAILED", "date": compact(p.at), "batch_number": 1, "reference_number": p.number, "response_code": p.code, "cash_used": 0, "cash_balance": 0}
	switch p.code {
	case "":
		out["status"] = "TIMEOUT"
	case "00":
		out["status"], out["trace_number"], out["approval_code"] = "SUCCESS", p.trace, p.approval
		out["cash_used"], out["cash_balance"] = p.amount, 10_000_000-p.amount
	case "14", "61":
		out["trace_number"] = 0
	}
	return out
}

// order is the answer to a search.
func (p *ovoPayment) order() map[string]any {
	pay := p.fields()
	id := ""
	if trace, ok := pay["trace_number"]; ok {
		id = fmt.Sprint(trace)
	}
	if p.code == "00" {
		maps.Copy(pay, map[string]any{"ovo_points_used": 0, "ovo_points_balance": p.points(), "ovo_points_earned": 0})
	}
	return map[string]any{
		"order":       map[string]any{"invoice_number": p.reference, "amount": p.amount},
		"transaction": map[string]any{"status": pay["status"], "date": utc(p.at), "original_request_id": id},
		"service":     map[string]any{"id": "EMONEY"}, "acquirer": map[string]any{"id": "OVO", "name": "OVO"}, "channel": map[string]any{"id": "EMONEY_OVO"},
		"ovo_payment": pay, "ovo_configuration": ovoMerchant, "ovo_info": p.info(),
	}
}
