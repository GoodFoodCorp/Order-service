package messaging

import (
	"encoding/json"
	"os"
	"testing"
)

// Consumer side of the payment-service -> order-service event contract.
//
// testdata/payment-events.contract.json is a copy of contracts/payment-events/
// at the root of the workspace; payment-service builds the same messages
// (internal/adapter/postgres/event_contract_test.go). Here the message of the
// contract is fed to the real parser that confirms orders.
func TestContract_PaymentSucceededConfirmsTheOrder(t *testing.T) {
	raw, err := os.ReadFile("testdata/payment-events.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Messages []struct {
			Name       string          `json:"name"`
			RoutingKey string          `json:"routingKey"`
			Body       json.RawMessage `json:"body"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Messages) != 1 || c.Messages[0].Name != "payment succeeded" {
		t.Fatalf("contract and consumer test have diverged: %+v", c.Messages)
	}
	m := c.Messages[0]

	if m.RoutingKey != EventPaymentSucceeded {
		t.Errorf("the queue is bound to %q, the contract publishes %q", EventPaymentSucceeded, m.RoutingKey)
	}
	orderID, err := parsePaymentSucceeded(m.Body)
	if err != nil || orderID != "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Errorf("parsePaymentSucceeded = %q, %v", orderID, err)
	}
}
