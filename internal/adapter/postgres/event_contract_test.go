package postgres

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"goodfood/order-service/internal/domain"
)

// Producer side of the order-service -> delivery-service event contract.
//
// testdata/order-events.contract.json is a copy of contracts/order-events/ at the
// root of the workspace; delivery-service parses the same messages
// (src/modules/delivery/messaging/order-events.contract.spec.ts). Here the event is built by the domain
// from an order and serialised by the outbox code that feeds the broker, then
// compared to the contract: every field with its JSON type, the exact value of the
// fields listed in "exact", and the routing key equal to the event type. Extra
// fields are allowed.

type eventContract struct {
	Messages []struct {
		Name       string          `json:"name"`
		RoutingKey string          `json:"routingKey"`
		Exact      []string        `json:"exact"`
		Body       json.RawMessage `json:"body"`
	} `json:"messages"`
}

func loadEventContract(t *testing.T, file string) eventContract {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var c eventContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}
	return c
}

// shapeProblems lists what `got` lacks compared to `want`: a missing key or a
// value of another JSON type. Extra keys are ignored.
func shapeProblems(path string, want, got any) []string {
	if w, ok := want.(map[string]any); ok {
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an object, got %T", path, got)}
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
	}
	if reflect.TypeOf(want) != reflect.TypeOf(got) {
		return []string{fmt.Sprintf("%s: expected %T, got %T", path, want, got)}
	}
	return nil
}

// exactProblems checks the "$.a.b" paths listed in "exact": same value as in the contract.
func exactProblems(paths []string, want, got any) []string {
	var out []string
	pick := func(v any, path string) (any, bool) {
		for _, k := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			if v, ok = m[k]; !ok {
				return nil, false
			}
		}
		return v, true
	}
	for _, p := range paths {
		w, _ := pick(want, p)
		g, ok := pick(got, p)
		switch {
		case !ok:
			out = append(out, p+": missing")
		case !reflect.DeepEqual(w, g):
			out = append(out, fmt.Sprintf("%s: expected %v, got %v", p, w, g))
		}
	}
	return out
}

func ptr(f float64) *float64 { return &f }

func orderFixture(status domain.OrderStatus, f domain.Fulfillment) *domain.Order {
	o := &domain.Order{
		ID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", CustomerID: "cccccccc-cccc-cccc-cccc-cccccccccccc",
		RestaurantID: "11111111-1111-1111-1111-111111111111", Status: status, Fulfillment: f,
		DeliveryAddress: "10 rue de Rivoli, Paris", TotalAmountCents: 2797, TipCents: 100,
		PlacedAt: time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC),
	}
	if f == domain.FulfillmentPickup {
		o.ID, o.DeliveryAddress, o.TotalAmountCents, o.TipCents = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", "", 2598, 0
	}
	return o
}

func TestEventContract_PublishedMessagesHold(t *testing.T) {
	c := loadEventContract(t, "testdata/order-events.contract.json")

	inPrep := orderFixture(domain.StatusInPreparation, domain.FulfillmentDelivery)
	inPrep.DropoffLat, inPrep.DropoffLng = ptr(48.8782228), ptr(2.3638221)
	ready := orderFixture(domain.StatusReadyForPickup, domain.FulfillmentDelivery)
	ready.DropoffLat, ready.DropoffLng = ptr(48.8782228), ptr(2.3638221)
	cancelled := orderFixture(domain.StatusCancelled, domain.FulfillmentDelivery)
	cancelled.Cancellation = domain.Cancellation{By: domain.CancelledByRestaurant, Reason: domain.ReasonItemUnavailable}

	built := map[string]*domain.Order{
		"delivery order confirmed":          orderFixture(domain.StatusConfirmed, domain.FulfillmentDelivery),
		"delivery order in preparation":     inPrep,
		"delivery order ready":              ready,
		"pickup order ready":                orderFixture(domain.StatusReadyForPickup, domain.FulfillmentPickup),
		"order cancelled by the restaurant": cancelled,
	}

	for _, m := range c.Messages {
		t.Run(m.Name, func(t *testing.T) {
			o := built[m.Name]
			if o == nil {
				t.Fatalf("no fixture for %q: add it to this test", m.Name)
			}
			ev := domain.NewOrderEvent(o)
			body, err := marshalEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			_ = json.Unmarshal(m.Body, &want)
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			problems := append(shapeProblems("$", want, got), exactProblems(m.Exact, want, got)...)
			if ev.Type != m.RoutingKey {
				problems = append(problems, fmt.Sprintf("routing key %q, contract says %q", ev.Type, m.RoutingKey))
			}
			if len(problems) > 0 {
				t.Errorf("message breaks the contract:\n  %s\nbody: %s", strings.Join(problems, "\n  "), body)
			}
		})
	}
	if len(built) != len(c.Messages) {
		t.Errorf("%d fixtures for %d messages of the contract", len(built), len(c.Messages))
	}
}
