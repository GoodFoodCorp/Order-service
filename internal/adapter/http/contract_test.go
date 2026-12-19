package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"goodfood/order-service/internal/application"
	"goodfood/order-service/internal/domain"
)

// Provider side of the analytics-service -> order-service contract.
//
// testdata/analytics-order.contract.json is a copy of contracts/analytics-order/
// at the root of the workspace; analytics-service plays the same file against its
// client (tests/test_order_contract.py). Here each request of the contract is
// replayed against the real router, handler and use case (an in-memory
// repository instead of PostgreSQL). The response must keep the status, every
// field of the contract with its JSON type, the exact value of the fields listed
// in "exact", and the pagination header: present with its value, or absent when
// listed in "absentHeaders". Extra fields are allowed.

const contractServiceKey = "contract-service-key"

type providerContract struct {
	IDs          map[string]string     `json:"ids"`
	Interactions []providerInteraction `json:"interactions"`
}

type providerInteraction struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Request struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Query   map[string]string `json:"query"`
		Headers map[string]string `json:"headers"`
	} `json:"request"`
	Response struct {
		Status        int               `json:"status"`
		Exact         []string          `json:"exact"`
		Headers       map[string]string `json:"headers"`
		AbsentHeaders []string          `json:"absentHeaders"`
		Body          json.RawMessage   `json:"body"`
	} `json:"response"`
}

// contractOrders is an in-memory repository: the embedded interface makes any
// call other than ListByRestaurant panic loudly.
type contractOrders struct {
	domain.OrderRepository
	orders []domain.Order
}

func (r *contractOrders) ListByRestaurant(_ context.Context, restaurantID string, f domain.ListFilter) ([]domain.Order, error) {
	var mine []domain.Order
	for _, o := range r.orders {
		if o.RestaurantID == restaurantID {
			mine = append(mine, o)
		}
	}
	if f.Offset >= len(mine) {
		return []domain.Order{}, nil
	}
	mine = mine[f.Offset:]
	if len(mine) > f.Limit {
		mine = mine[:f.Limit]
	}
	return mine, nil
}

func contractRouter(t *testing.T, c providerContract, state string) http.Handler {
	t.Helper()
	repo := &contractOrders{}
	switch state {
	case "the restaurant has no order", "any":
	case "the restaurant has 201 orders":
		placed := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
		for i := 0; i < 201; i++ {
			repo.orders = append(repo.orders, domain.Order{
				ID:               fmt.Sprintf("aaaaaaaa-aaaa-aaaa-aaaa-%012d", i),
				RestaurantID:     c.IDs["restaurant"],
				CustomerID:       "customer-never-exposed",
				DeliveryAddress:  "address-never-exposed",
				Status:           domain.StatusDelivered,
				TotalAmountCents: 2598,
				PlacedAt:         placed,
				Items: []domain.OrderItem{{
					MenuItemID: "22222222-2222-2222-2222-222222222222", MenuItemName: "Burger", Quantity: 2, UnitPriceCents: 1299,
				}},
			})
		}
	default:
		t.Fatalf("unknown provider state %q: add it to contractRouter", state)
	}
	uc := application.NewUseCases(application.Deps{Orders: repo})
	return NewRouter(NewOrderHandler(uc), testJWT, contractServiceKey, zerolog.Nop(), nil)
}

func TestContract_AnalyticsInteractionsHold(t *testing.T) {
	raw, err := os.ReadFile("testdata/analytics-order.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c providerContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}

	for _, in := range c.Interactions {
		t.Run(in.Name, func(t *testing.T) {
			router := contractRouter(t, c, in.State)

			q := url.Values{}
			for k, v := range in.Request.Query {
				q.Set(k, v)
			}
			req := httptest.NewRequest(in.Request.Method, in.Request.Path+"?"+q.Encode(), nil)
			for k, v := range in.Request.Headers {
				req.Header.Set(k, strings.ReplaceAll(v, "${SERVICE_KEY}", contractServiceKey))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != in.Response.Status {
				t.Fatalf("status = %d, contract says %d; body: %.300s", rec.Code, in.Response.Status, rec.Body)
			}
			var want, got any
			if err := json.Unmarshal(in.Response.Body, &want); err != nil {
				t.Fatalf("contract body: %v", err)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("response is not JSON: %.300q", rec.Body.String())
			}
			problems := shapeProblems("$", want, got)
			problems = append(problems, exactProblems(in.Response.Exact, want, got)...)
			for k, v := range in.Response.Headers {
				if h := rec.Header().Get(k); h != v {
					problems = append(problems, fmt.Sprintf("header %s: expected %q, got %q", k, v, h))
				}
			}
			for _, k := range in.Response.AbsentHeaders {
				if _, present := rec.Header()[k]; present {
					problems = append(problems, fmt.Sprintf("header %s: must be absent on this page, got %q", k, rec.Header().Get(k)))
				}
			}
			if strings.Contains(rec.Body.String(), "never-exposed") {
				problems = append(problems, "the response leaks a customer id or an address")
			}
			if len(problems) > 0 {
				t.Errorf("response breaks the contract:\n  %s", strings.Join(problems, "\n  "))
			}
		})
	}
}

// exactProblems checks the fields listed in "exact" (paths like "$[0].status"):
// same value as in the contract, not only the same type.
func exactProblems(paths []string, want, got any) []string {
	var out []string
	for _, p := range paths {
		w, wok := lookup(want, p)
		g, gok := lookup(got, p)
		switch {
		case !wok:
			out = append(out, fmt.Sprintf("%s: listed as exact but absent from the contract body", p))
		case !gok:
			out = append(out, fmt.Sprintf("%s: missing", p))
		case !reflect.DeepEqual(w, g):
			out = append(out, fmt.Sprintf("%s: expected %v, got %v", p, w, g))
		}
	}
	return out
}

// lookup follows "$[0].a.b" style paths.
func lookup(v any, path string) (any, bool) {
	rest := strings.TrimPrefix(path, "$")
	for rest != "" {
		switch {
		case strings.HasPrefix(rest, "["):
			end := strings.Index(rest, "]")
			var idx int
			if end < 0 {
				return nil, false
			}
			if _, err := fmt.Sscanf(rest[1:end], "%d", &idx); err != nil {
				return nil, false
			}
			arr, ok := v.([]any)
			if !ok || idx >= len(arr) {
				return nil, false
			}
			v, rest = arr[idx], rest[end+1:]
		case strings.HasPrefix(rest, "."):
			rest = rest[1:]
			end := strings.IndexAny(rest, ".[")
			if end < 0 {
				end = len(rest)
			}
			m, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			next, present := m[rest[:end]]
			if !present {
				return nil, false
			}
			v, rest = next, rest[end:]
		default:
			return nil, false
		}
	}
	return v, true
}

// shapeProblems lists what `got` lacks compared to `want`: a missing key or a
// value of another JSON type. Arrays are compared element by element against
// the first example; extra keys are ignored.
func shapeProblems(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an object, got %s", path, jsonType(got))}
		}
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []string
		for _, k := range keys {
			gv, present := g[k]
			if !present {
				out = append(out, fmt.Sprintf("%s.%s: missing", path, k))
				continue
			}
			out = append(out, shapeProblems(path+"."+k, w[k], gv)...)
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an array, got %s", path, jsonType(got))}
		}
		if len(w) == 0 {
			return nil
		}
		if len(g) == 0 {
			return []string{fmt.Sprintf("%s: empty array, the contract expects at least one element", path)}
		}
		var out []string
		for i, el := range g {
			out = append(out, shapeProblems(fmt.Sprintf("%s[%d]", path, i), w[0], el)...)
			if len(out) > 10 {
				break
			}
		}
		return out
	default:
		if reflect.TypeOf(want) != reflect.TypeOf(got) {
			return []string{fmt.Sprintf("%s: expected %s, got %s", path, jsonType(want), jsonType(got))}
		}
		return nil
	}
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// The checkers themselves must catch a broken response, or the contract proves nothing.
func TestContract_CheckersDetectBreakingChanges(t *testing.T) {
	want := []any{map[string]any{"status": "DELIVERED", "total_amount_cents": 2598.0}}
	cases := map[string]struct {
		got     any
		problem string
	}{
		"field renamed": {[]any{map[string]any{"state": "DELIVERED", "total_amount_cents": 2598.0}}, "status: missing"},
		"type changed":  {[]any{map[string]any{"status": "DELIVERED", "total_amount_cents": "25.98"}}, "expected number"},
		"not an array":  {map[string]any{}, "expected an array"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if p := strings.Join(shapeProblems("$", want, c.got), "\n"); !strings.Contains(p, c.problem) {
				t.Errorf("problems = %q, want one containing %q", p, c.problem)
			}
		})
	}
	t.Run("status vocabulary changed", func(t *testing.T) {
		got := []any{map[string]any{"status": "delivered", "total_amount_cents": 2598.0}}
		if p := exactProblems([]string{"$[0].status"}, want, got); len(p) != 1 || !strings.Contains(p[0], "expected DELIVERED, got delivered") {
			t.Errorf("problems = %v", p)
		}
	})
	t.Run("extra fields are allowed", func(t *testing.T) {
		got := []any{map[string]any{"status": "DELIVERED", "total_amount_cents": 2598.0, "customer_id": "x"}}
		if p := append(shapeProblems("$", want, got), exactProblems([]string{"$[0].status"}, want, got)...); len(p) != 0 {
			t.Errorf("problems = %v", p)
		}
	})
}
