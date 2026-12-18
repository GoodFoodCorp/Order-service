package stockclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"goodfood/order-service/internal/domain"
)

// Consumer side of the order-service -> stock-service contract.
//
// testdata/order-stock.contract.json is a copy of contracts/order-stock/ at the
// root of the workspace; stock-service replays the same file against its real
// controller and handlers (tests/Stock.Api.Tests/OrderContractTests.cs). Here a
// stub plays stock-service from the contract: it answers only the exact requests
// the contract lists, so a client that changes what it sends (path, header, JSON
// field names) fails this test instead of failing in production.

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
	raw, err := os.ReadFile("testdata/order-stock.contract.json")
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

func contractLines(c contractFile, quantity float64) []domain.StockLine {
	return []domain.StockLine{{StockItemID: c.IDs["stockItem"], Quantity: quantity}}
}

func TestContract_CheckReadsAvailability(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "check enough stock")

	got, err := client.Check(context.Background(), c.IDs["restaurant"], contractLines(c, 2.5))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Available || len(got.Missing) != 0 {
		t.Errorf("availability = %+v, want available with nothing missing", got)
	}
}

func TestContract_CheckReadsMissingIngredients(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "check not enough stock")

	got, err := client.Check(context.Background(), c.IDs["restaurant"], contractLines(c, 50))
	if err != nil {
		t.Fatal(err)
	}
	want := []domain.MissingStock{{StockItemID: c.IDs["stockItem"], Name: "Steak", Unit: "kg", Required: 50, OnHand: 10}}
	if got.Available || !reflect.DeepEqual(got.Missing, want) {
		t.Errorf("availability = %+v, want unavailable with %+v", got, want)
	}
}

// Whatever the provider says about an accepted consumption, the confirmation of the
// order must not fail: the customer has paid. These are all the statuses it can answer.
func TestContract_ConsumeIsAcceptedWhateverTheStatus(t *testing.T) {
	c := loadContract(t)
	cases := map[string]float64{
		"consume the stock of an order":     2.5,
		"consume more than the stock holds": 50,
		"consume an order twice":            2.5,
		"consume an order cancelled before": 2.5,
	}
	orders := map[string]string{
		"consume the stock of an order":     c.IDs["orderNew"],
		"consume more than the stock holds": c.IDs["orderNew"],
		"consume an order twice":            c.IDs["orderConsumed"],
		"consume an order cancelled before": c.IDs["orderCancelled"],
	}
	for name, quantity := range cases {
		t.Run(name, func(t *testing.T) {
			client := contractClient(t, c, contractKey, name)
			if err := client.Consume(context.Background(), orders[name], c.IDs["restaurant"], contractLines(c, quantity)); err != nil {
				t.Errorf("Consume: %v", err)
			}
		})
	}
}

func TestContract_ConsumeOfAnUnknownStockItemIsAnErrorWithTheProviderMessage(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "consume an unknown stock item")

	err := client.Consume(context.Background(), c.IDs["orderNew"], c.IDs["restaurant"],
		[]domain.StockLine{{StockItemID: c.IDs["missingStockItem"], Quantity: 1}})
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "Stock item not found.") {
		t.Errorf("err = %v, want the 404 and the provider's message", err)
	}
}

func TestContract_ConsumeWithNoLineIsRefused(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "consume with no line")

	err := client.Consume(context.Background(), c.IDs["orderNew"], c.IDs["restaurant"], nil)
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "Lines must not be empty.") {
		t.Errorf("err = %v, want the 400 and the provider's message", err)
	}
}

func TestContract_RestoreSucceeds(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, contractKey, "restore the stock of a cancelled order")

	if err := client.Restore(context.Background(), c.IDs["orderConsumed"], c.IDs["restaurant"]); err != nil {
		t.Errorf("Restore: %v", err)
	}
}

func TestContract_WrongServiceKeyIsRefused(t *testing.T) {
	c := loadContract(t)
	client := contractClient(t, c, "wrong-key", "a wrong service key")

	_, err := client.Check(context.Background(), c.IDs["restaurant"], contractLines(c, 2.5))
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Invalid or missing service key") {
		t.Errorf("err = %v, want the 401 and the provider's message", err)
	}
}

// Every interaction of the contract is exercised above: adding one without a
// consumer test would leave a promise nobody checks.
func TestContract_EveryInteractionHasAConsumerTest(t *testing.T) {
	covered := map[string]bool{
		"check enough stock":                     true,
		"check not enough stock":                 true,
		"consume the stock of an order":          true,
		"consume more than the stock holds":      true,
		"consume an order twice":                 true,
		"consume an order cancelled before":      true,
		"consume an unknown stock item":          true,
		"restore the stock of a cancelled order": true,
		"consume with no line":                   true,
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
