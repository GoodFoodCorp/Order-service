package franchiseclient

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

// Consumer side of the order-service -> franchise-service contract.
//
// testdata/order-franchise.contract.json is a copy of contracts/order-franchise/
// at the root of the workspace; franchise-service replays the same file against
// its real controllers and handlers (tests/Franchise.Api.Tests/OrderContractTests.cs).
// Here a stub plays franchise-service from the contract: it answers only the exact
// requests the contract lists, so a client that changes what it sends (path,
// header, body) fails this test instead of failing in production.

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
	raw, err := os.ReadFile("testdata/order-franchise.contract.json")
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
// interaction, and fails the test on any request outside the contract.
func contractClient(t *testing.T, c contractFile, key, interaction string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, in := range c.Interactions {
			if in.Name != interaction || !contractMatches(in, r, body) {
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

const contractAddress = "10 rue de Rivoli, Paris"

func TestContract_QuoteInTheZoneReadsFeesAndDropoff(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "quote an address in the delivery zone")

	got, err := client.Quote(context.Background(), c.IDs["restaurant"], contractAddress)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CanOrder || got.Refusal != "" {
		t.Errorf("quote = %+v, want an order that can be taken, with no refusal", got)
	}
	if got.DeliveryFeeCents != 299 || got.MinimumOrderCents != 0 || got.PrepTimeMinutes != 20 || got.EstimatedMinutes != 35 {
		t.Errorf("quote = %+v", got)
	}
	if got.DropoffLat == nil || got.DropoffLng == nil || *got.DropoffLat != 48.8782228 || *got.DropoffLng != 2.3638221 {
		t.Errorf("drop-off = %v, %v", got.DropoffLat, got.DropoffLng)
	}
}

// Every refusal the provider can give must reach the customer as its own message:
// an unknown code would fall back to the generic one.
func TestContract_EachRefusalHasItsOwnCustomerMessage(t *testing.T) {
	c := loadContract(t)
	refusals := map[string]string{
		"quote while the restaurant is closed":  "CLOSED",
		"quote while orders are paused":         "PAUSED",
		"quote an address out of the zone":      "OUTOFZONE",
		"quote an address that cannot be found": "UNKNOWNADDRESS",
		"quote an inactive restaurant":          "INACTIVE",
	}
	generic := domain.RestaurantQuote{Refusal: "SOMETHING_NEW"}.RefusalMessage()

	for name, code := range refusals {
		t.Run(name, func(t *testing.T) {
			client := contractClient(t, c, contractKey, name)
			got, err := client.Quote(context.Background(), c.IDs["restaurant"], contractAddress)
			if err != nil {
				t.Fatal(err)
			}
			if got.CanOrder || got.Refusal != code {
				t.Fatalf("quote = %+v, want a refusal %q", got, code)
			}
			if msg := got.RefusalMessage(); msg == generic {
				t.Errorf("refusal %q falls back to the generic message %q", code, msg)
			}
		})
	}
}

func TestContract_QuoteOfAnUnknownRestaurantIsNotFound(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "quote an unknown restaurant")

	_, err := client.Quote(context.Background(), c.IDs["restaurantUnknown"], contractAddress)
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.ErrCodeNotFound {
		t.Errorf("err = %v, want a NOT_FOUND domain error", err)
	}
}

func TestContract_QuoteWithAWrongServiceKeyIsAnError(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, "wrong-key", "quote with a wrong service key")

	_, err := client.Quote(context.Background(), c.IDs["restaurant"], contractAddress)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v, want a 401 error", err)
	}
}

func TestContract_DescribeGivesTheNameAndFullAddress(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "describe a restaurant")

	name, address, err := client.Describe(context.Background(), c.IDs["restaurant"])
	if err != nil {
		t.Fatal(err)
	}
	if name != "Good Food République" || address != "12 place de la République, Paris" {
		t.Errorf("name = %q, address = %q", name, address)
	}
}

func TestContract_DescribeOfAnUnknownRestaurantIsAnError(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "describe an unknown restaurant")

	if _, _, err := client.Describe(context.Background(), c.IDs["restaurantUnknown"]); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want a 404 error", err)
	}
}

// Every interaction of the contract is exercised above: adding one without a
// consumer test would leave a promise nobody checks.
func TestContract_EveryInteractionHasAConsumerTest(t *testing.T) {
	covered := map[string]bool{
		"quote an address in the delivery zone": true,
		"quote while the restaurant is closed":  true,
		"quote while orders are paused":         true,
		"quote an address out of the zone":      true,
		"quote an address that cannot be found": true,
		"quote an inactive restaurant":          true,
		"quote an unknown restaurant":           true,
		"quote with a wrong service key":        true,
		"describe a restaurant":                 true,
		"describe an unknown restaurant":        true,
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
