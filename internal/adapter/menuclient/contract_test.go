package menuclient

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

// Consumer side of the order-service -> menu-service contract.
//
// testdata/order-menu.contract.json is a copy of contracts/order-menu/ at the
// root of the workspace; menu-service verifies the same file against its real
// handlers (internal/adapter/http/contract_test.go). Here, a stub plays menu-service
// from the contract: it answers only the exact requests the contract lists, so a
// client that changes what it sends (path, query, header, body) fails this test
// instead of failing in production.

const contractServiceKey = "contract-service-key"

type contractFile struct {
	IDs          map[string]string     `json:"ids"`
	Interactions []contractInteraction `json:"interactions"`
}

type contractInteraction struct {
	Name    string `json:"name"`
	Request struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Query   map[string]string `json:"query"`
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
	raw, err := os.ReadFile("testdata/order-menu.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c contractFile
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}
	return c
}

// contractStub answers from the contract and fails the test on any request it does not list.
func contractStub(t *testing.T, c contractFile, only ...string) *httptest.Server {
	t.Helper()
	allowed := map[string]bool{}
	for _, n := range only {
		allowed[n] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		for _, in := range c.Interactions {
			if len(allowed) > 0 && !allowed[in.Name] {
				continue
			}
			if !contractMatches(in, r, body) {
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
	return srv
}

func contractMatches(in contractInteraction, r *http.Request, body []byte) bool {
	if r.Method != in.Request.Method || r.URL.Path != in.Request.Path {
		return false
	}
	q := r.URL.Query()
	if len(q) != len(in.Request.Query) {
		return false
	}
	for k, v := range in.Request.Query {
		if q.Get(k) != v {
			return false
		}
	}
	for k, v := range in.Request.Headers {
		if r.Header.Get(k) != strings.ReplaceAll(v, "${SERVICE_KEY}", contractServiceKey) {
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

func contractOrderLine(id string) domain.OrderItem {
	return domain.OrderItem{MenuItemID: id, MenuItemName: "client-side name", Quantity: 2, UnitPriceCents: 1}
}

func TestContract_DishIsPricedFromTheCatalog(t *testing.T) {
	c := loadContract(t)
	srv := contractStub(t, c, "restaurant dishes")
	client := New(srv.URL, contractServiceKey, nil)

	got, err := client.PriceItems(context.Background(), c.IDs["restaurant"], []domain.OrderItem{contractOrderLine(c.IDs["dish"])})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MenuItemName != "Burger Deluxe" || got[0].UnitPriceCents != 1299 || got[0].Quantity != 2 {
		t.Errorf("priced = %+v, want the catalog name and price with the client's quantity", got)
	}
}

func TestContract_FormuleIsPricedFromTheMenuPlans(t *testing.T) {
	c := loadContract(t)
	srv := contractStub(t, c, "restaurant dishes", "restaurant formules")
	client := New(srv.URL, contractServiceKey, nil)

	got, err := client.PriceItems(context.Background(), c.IDs["restaurant"], []domain.OrderItem{contractOrderLine(c.IDs["formule"])})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].MenuItemName != "Formule Burger" || got[0].UnitPriceCents != 1899 {
		t.Errorf("priced = %+v", got)
	}
}

func TestContract_RecipesAreDecoded(t *testing.T) {
	c := loadContract(t)
	srv := contractStub(t, c, "recipes of dishes")
	client := New(srv.URL, contractServiceKey, nil)

	got, err := client.Lookup(context.Background(), c.IDs["restaurant"], []string{c.IDs["dish"]})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]domain.StockLine{c.IDs["dish"]: {{StockItemID: c.IDs["stockItem"], Quantity: 0.25}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recipes = %+v, want %+v", got, want)
	}
}

func TestContract_WrongServiceKeyIsAnError(t *testing.T) {
	c := loadContract(t)
	srv := contractStub(t, c, "recipes with a wrong service key")
	client := New(srv.URL, "wrong-key", nil)

	_, err := client.Lookup(context.Background(), c.IDs["restaurant"], []string{c.IDs["dish"]})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("err = %v, want a 401 error", err)
	}
}

func TestContract_InvalidRestaurantIsAnErrorWithTheProviderMessage(t *testing.T) {
	c := loadContract(t)
	srv := contractStub(t, c, "recipes of an invalid restaurant id")
	client := New(srv.URL, contractServiceKey, nil)

	_, err := client.Lookup(context.Background(), "not-a-uuid", []string{c.IDs["dish"]})
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "restaurantId must be a valid UUID") {
		t.Errorf("err = %v, want the 400 and the provider's message", err)
	}
}

// Every interaction of the contract is exercised above: adding one without a
// consumer test would leave a promise nobody checks.
func TestContract_EveryInteractionHasAConsumerTest(t *testing.T) {
	covered := map[string]bool{
		"restaurant dishes": true, "restaurant formules": true, "recipes of dishes": true,
		"recipes with a wrong service key": true, "recipes of an invalid restaurant id": true,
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
