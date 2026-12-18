package paymentclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"goodfood/order-service/internal/domain"
)

// Consumer side of the order-service -> payment-service contract.
//
// testdata/order-payment.contract.json is a copy of contracts/order-payment/ at
// the root of the workspace; payment-service replays the same file against its
// real handlers (internal/adapter/http/contract_test.go). Here a stub plays
// payment-service from the contract: it answers only the exact requests the
// contract lists, so a client that changes what it sends fails this test
// instead of failing in production.

const contractKey = "contract-service-key"

type contractFile struct {
	IDs          map[string]string     `json:"ids"`
	Interactions []contractInteraction `json:"interactions"`
}

type contractInteraction struct {
	Name    string `json:"name"`
	Request struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"request"`
	Response struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	} `json:"response"`
}

func loadContract(t *testing.T) contractFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/order-payment.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c contractFile
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}
	return c
}

// contractClient returns a client wired to a stub that answers only the named
// interactions, and fails the test on any request outside the contract.
func contractClient(t *testing.T, c contractFile, key string, only ...string) *Client {
	t.Helper()
	allowed := map[string]bool{}
	for _, n := range only {
		allowed[n] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, in := range c.Interactions {
			if !allowed[in.Name] || !contractMatches(in, r, body) {
				continue
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(in.Response.Status)
			_, _ = w.Write(in.Response.Body)
			return
		}
		t.Errorf("request not in the contract: %s %s (body %s)", r.Method, r.URL.RequestURI(), strings.TrimSpace(string(body)))
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, key, nil)
}

func contractMatches(in contractInteraction, r *http.Request, body []byte) bool {
	if r.Method != in.Request.Method || r.URL.Path != in.Request.Path {
		return false
	}
	for k, v := range in.Request.Headers {
		if r.Header.Get(k) != strings.ReplaceAll(v, "${SERVICE_KEY}", contractKey) {
			return false
		}
	}
	if len(in.Request.Body) == 0 {
		return len(bytes.TrimSpace(body)) == 0
	}
	var want, got any
	if json.Unmarshal(in.Request.Body, &want) != nil || json.Unmarshal(body, &got) != nil {
		return false
	}
	return reflect.DeepEqual(want, got)
}

func TestContract_CreateIntentReadsTheProviderAnswer(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "create a payment intent")

	got, err := client.CreateIntent(context.Background(), domain.PaymentIntentRequest{
		OrderID: c.IDs["orderNew"], CustomerID: c.IDs["customer"], AmountCents: 2598, Currency: "eur",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &domain.PaymentIntent{ID: "pi_example", ClientSecret: "pi_example_secret_example", Status: "PENDING", AmountCents: 2598, Currency: "eur"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("intent = %+v, want %+v", got, want)
	}
}

func TestContract_PaidPaymentIsRecognisedAsSucceeded(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "read an awaiting payment")

	got, err := client.GetPayment(context.Background(), c.IDs["orderAwaiting"])
	if err != nil {
		t.Fatal(err)
	}
	// ConfirmOrder only trusts a payment whose status is exactly this constant.
	if got.Status != domain.PaymentStatusSucceeded {
		t.Errorf("status = %q, want %q", got.Status, domain.PaymentStatusSucceeded)
	}
	if got.OrderID != c.IDs["orderAwaiting"] || got.CustomerID != c.IDs["customer"] || got.AmountCents != 2598 || got.Currency != "eur" {
		t.Errorf("payment = %+v", got)
	}
}

func TestContract_UnknownOrderIsANotFoundDomainError(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "read the payment of an unknown order")

	_, err := client.GetPayment(context.Background(), c.IDs["orderUnknown"])
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.ErrCodeNotFound {
		t.Errorf("err = %v, want a NOT_FOUND domain error", err)
	}
}

func TestContract_RefundSucceedsOnA2xx(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "refund a paid order")
	if err := client.Refund(context.Background(), c.IDs["orderPaid"]); err != nil {
		t.Errorf("Refund: %v", err)
	}
}

func TestContract_RefundOfUnknownOrderIsNotFound(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "refund the payment of an unknown order")

	err := client.Refund(context.Background(), c.IDs["orderUnknown"])
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.ErrCodeNotFound {
		t.Errorf("err = %v, want a NOT_FOUND domain error", err)
	}
}

func TestContract_ProviderValidationMessageReachesTheCaller(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "intent with a non-positive amount")

	_, err := client.CreateIntent(context.Background(), domain.PaymentIntentRequest{
		OrderID: c.IDs["orderNew"], CustomerID: c.IDs["customer"], AmountCents: 0, Currency: "eur",
	})
	if err == nil || !strings.Contains(err.Error(), "amount must be greater than zero") {
		t.Errorf("err = %v, want the provider's message", err)
	}
}

func TestContract_WrongServiceKeyIsRefused(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, "wrong-key", "a wrong service key")

	_, err := client.GetPayment(context.Background(), c.IDs["orderAwaiting"])
	if err == nil || !strings.Contains(err.Error(), "invalid or missing service key") {
		t.Errorf("err = %v, want the provider's 401 message", err)
	}
}

// Every interaction of the contract is exercised above: adding one without a
// consumer test would leave a promise nobody checks.
func TestContract_EveryInteractionHasAConsumerTest(t *testing.T) {
	covered := map[string]bool{
		"create a payment intent":                true,
		"read an awaiting payment":               true,
		"read the payment of an unknown order":   true,
		"refund a paid order":                    true,
		"refund the payment of an unknown order": true,
		"intent with a non-positive amount":      true,
		"a wrong service key":                    true,
	}
	for _, in := range loadContract(t).Interactions {
		if !covered[in.Name] {
			t.Errorf("interaction %q has no consumer test", in.Name)
		}
		delete(covered, in.Name)
	}
	for name := range covered {
		t.Errorf("consumer test for %q, which is no longer in the contract", name)
	}
}
