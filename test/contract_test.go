package test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// notification-service sends what the contract in gateway-service promises. Its
// own test compares the file with what it sends.
func TestNotificationIsInContract(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../services/gateway-service/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../services/notification-service/testdata/payment-paid.json")
	if err != nil {
		t.Fatal(err)
	}
	var body any
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatal(err)
	}
	schema := doc.Webhooks["payment.paid"].Post.RequestBody.Value.Content.Get("application/json").Schema.Value
	// The contract allows more fields, because later versions may add some. The
	// ones we send now must be in it.
	strict := openapi3.AdditionalProperties{Has: new(false)}
	schema.AdditionalProperties, schema.Properties["data"].Value.AdditionalProperties = strict, strict
	if err := schema.VisitJSON(body, openapi3.EnableJSONSchema2020()); err != nil {
		t.Error(err)
	}
}
