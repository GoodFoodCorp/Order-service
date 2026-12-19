package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/order-service/internal/application"
	"goodfood/order-service/internal/domain"
)

const (
	restoID    = "33333333-3333-4333-8333-333333333333"
	dishID     = "11111111-1111-4111-8111-111111111111"
	serviceKey = "svc-key"
)

// memRepo is an in-memory OrderRepository; any method not listed panics.
type memRepo struct {
	domain.OrderRepository
	orders map[string]*domain.Order
}

func (m *memRepo) Create(_ context.Context, o *domain.Order) error {
	cp := *o
	m.orders[o.ID] = &cp
	return nil
}

func (m *memRepo) GetByID(_ context.Context, id string) (*domain.Order, error) {
	o, ok := m.orders[id]
	if !ok {
		return nil, domain.NewNotFoundError("order not found")
	}
	cp := *o
	return &cp, nil
}

func (m *memRepo) GetByIdempotencyKey(context.Context, string, string) (*domain.Order, error) {
	return nil, domain.NewNotFoundError("order not found")
}

func (m *memRepo) ListByCustomer(_ context.Context, id string, _ domain.ListFilter) ([]domain.Order, error) {
	out := []domain.Order{}
	for _, o := range m.orders {
		if o.CustomerID == id {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (m *memRepo) ListByRestaurant(_ context.Context, id string, _ domain.ListFilter) ([]domain.Order, error) {
	out := []domain.Order{}
	for _, o := range m.orders {
		if o.RestaurantID == id {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (m *memRepo) ListAwaitingCourier(context.Context, int) ([]domain.Order, error) {
	out := []domain.Order{}
	for _, o := range m.orders {
		if o.IsClaimableByCourier() && o.CourierID == nil {
			out = append(out, *o)
		}
	}
	return out, nil
}

func (m *memRepo) UpdateStatus(_ context.Context, o *domain.Order, _ domain.OrderStatus, _ *domain.Event) error {
	m.orders[o.ID].Status = o.Status
	return nil
}

func (m *memRepo) CancelWithStockSync(_ context.Context, o *domain.Order, _ *domain.Event) error {
	m.orders[o.ID].Status = domain.StatusCancelled
	m.orders[o.ID].Cancellation = o.Cancellation
	return nil
}

func (m *memRepo) AssignCourier(_ context.Context, id, courier string) (bool, error) {
	m.orders[id].CourierID = &courier
	return true, nil
}

func (m *memRepo) UnassignCourier(_ context.Context, id, _ string) error {
	m.orders[id].CourierID = nil
	return nil
}

type fakeCatalog struct{}

func (fakeCatalog) PriceItems(_ context.Context, _ string, items []domain.OrderItem) ([]domain.OrderItem, error) {
	out := make([]domain.OrderItem, len(items))
	for i, it := range items {
		it.UnitPriceCents = 1000
		out[i] = it
	}
	return out, nil
}

type fakeRecipes struct{}

func (fakeRecipes) Lookup(context.Context, string, []string) (map[string][]domain.StockLine, error) {
	return map[string][]domain.StockLine{}, nil
}

type fakePayments struct{ domain.PaymentService }

func (fakePayments) CreateIntent(_ context.Context, r domain.PaymentIntentRequest) (*domain.PaymentIntent, error) {
	return &domain.PaymentIntent{ID: "pi_1", ClientSecret: "cs", AmountCents: r.AmountCents, Currency: r.Currency}, nil
}

type fakeReviews struct {
	domain.ReviewRepository
	review *domain.Review
}

func (f *fakeReviews) Create(_ context.Context, r *domain.Review) error { f.review = r; return nil }
func (f *fakeReviews) ByOrder(context.Context, string) (*domain.Review, error) {
	if f.review == nil {
		return nil, domain.ErrNoReview
	}
	return f.review, nil
}
func (f *fakeReviews) Summaries(_ context.Context, ids []string) ([]domain.ReviewSummary, error) {
	return []domain.ReviewSummary{{RestaurantID: ids[0], Count: 3, Average: 4.26, Stars: [5]int{0, 0, 1, 1, 1}}}, nil
}
func (f *fakeReviews) ListByRestaurant(context.Context, string, int, int) ([]domain.Review, error) {
	if f.review == nil {
		return nil, nil
	}
	return []domain.Review{*f.review}, nil
}
func (f *fakeReviews) Delete(context.Context, string) error { return nil }

type env struct {
	router http.Handler
	repo   *memRepo
}

func newEnv(t *testing.T) *env {
	t.Helper()
	repo := &memRepo{orders: map[string]*domain.Order{}}
	uc := application.NewUseCases(application.Deps{Orders: repo, Payments: fakePayments{},
		Catalog: fakeCatalog{}, Recipes: fakeRecipes{}}).WithReviews(&fakeReviews{})
	router := NewRouter(NewOrderHandler(uc), testJWT, serviceKey, zerolog.Nop(),
		func(context.Context) error { return nil })
	return &env{router: router, repo: repo}
}

func (e *env) seed(o domain.Order) *domain.Order {
	if o.ID == "" {
		o.ID = "order-1"
	}
	if o.Items == nil {
		o.Items = []domain.OrderItem{{ID: "i1", MenuItemID: dishID, MenuItemName: "Burger", Quantity: 1, UnitPriceCents: 1000}}
	}
	o.PlacedAt = time.Now()
	cp := o
	e.repo.orders[o.ID] = &cp
	return &cp
}

func (e *env) do(method, path, token, body string, hdr map[string]string) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body == "" {
		rd = bytes.NewReader(nil)
	} else {
		rd = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func tokenFor(t *testing.T, sub string, roles ...string) string {
	t.Helper()
	slugs := make([]any, len(roles))
	for i, r := range roles {
		slugs[i] = r
	}
	return signTestToken(t, jwt.MapClaims{"sub": sub, "role_slugs": slugs, "tenant_id": restoID, "email": sub + "@x.test"})
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), v), rec.Body.String())
}

func TestCreateOrderPricesFromTheCatalogAndReturns201(t *testing.T) {
	e := newEnv(t)
	body := `{"restaurant_id":"` + restoID + `","delivery_address":"1 rue A","tip_cents":100,
		"items":[{"menu_item_id":"` + dishID + `","menu_item_name":"Burger","quantity":2,"unit_price_cents":1}]}`

	rec := e.do("POST", "/api/orders/", tokenFor(t, "cust-1", "user"), body, map[string]string{"Idempotency-Key": "k1"})

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out orderResponse
	decode(t, rec, &out)
	assert.Equal(t, int64(2000), out.TotalAmountCents, "the client's price of 1 cent is ignored")
	assert.Equal(t, int64(2100), out.AmountDueCents)
	assert.Equal(t, "cust-1", out.CustomerID)
	assert.Equal(t, "PLACED", out.Status)
	assert.Len(t, e.repo.orders, 1)
}

func TestCreateOrderRejections(t *testing.T) {
	e := newEnv(t)
	user := tokenFor(t, "cust-1", "user")
	tests := []struct {
		name, token, body string
		want              int
	}{
		{"no token", "", `{}`, http.StatusUnauthorized},
		{"bad json", user, `{`, http.StatusBadRequest},
		{"no items", user, `{"restaurant_id":"r","delivery_address":"a","items":[]}`, http.StatusBadRequest},
		{"not a customer", tokenFor(t, "m1", "manager"), `{}`, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, e.do("POST", "/api/orders/", tt.token, tt.body, nil).Code)
		})
	}
}

func TestGetOrderAccessRules(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusPlaced})

	rec := e.do("GET", "/api/orders/order-1", tokenFor(t, "cust-1", "user"), "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var out orderResponse
	decode(t, rec, &out)
	assert.Equal(t, "order-1", out.ID)
	assert.Len(t, out.Items, 1)

	assert.Equal(t, http.StatusForbidden, e.do("GET", "/api/orders/order-1", tokenFor(t, "other", "user"), "", nil).Code)
	assert.Equal(t, http.StatusNotFound, e.do("GET", "/api/orders/nope", tokenFor(t, "cust-1", "user"), "", nil).Code)
}

func TestListOrdersForCustomerAndRestaurantWithPaging(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{ID: "a", CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusPlaced})
	e.seed(domain.Order{ID: "b", CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusPlaced})

	rec := e.do("GET", "/api/orders/", tokenFor(t, "cust-1", "user"), "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var list []orderResponse
	decode(t, rec, &list)
	assert.Len(t, list, 2)
	assert.Empty(t, rec.Header().Get("X-Next-Offset"))

	rec = e.do("GET", "/api/orders/?limit=2&offset=4&status=placed", tokenFor(t, "cust-1", "user"), "", nil)
	assert.Equal(t, "6", rec.Header().Get("X-Next-Offset"), "a full page points at the next one")

	rec = e.do("GET", "/api/orders/?restaurantId="+restoID, tokenFor(t, "m1", "manager"), "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	decode(t, rec, &list)
	assert.Len(t, list, 2)

	assert.Equal(t, http.StatusForbidden, e.do("GET", "/api/orders/?restaurantId="+restoID, tokenFor(t, "cust-1", "user"), "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("GET", "/api/orders/?status=BOGUS", tokenFor(t, "cust-1", "user"), "", nil).Code)
	assert.Equal(t, http.StatusForbidden, e.do("GET", "/api/orders/?customerId=someone-else", tokenFor(t, "cust-1", "user"), "", nil).Code)
}

func TestPaymentIntentMovesOrderToPaymentPending(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusPlaced, TotalAmountCents: 1000, TipCents: 50})
	tok := tokenFor(t, "cust-1", "user")

	rec := e.do("POST", "/api/orders/order-1/payment-intent", tok, `{"payment_method_id":"pm_1"}`, nil)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out paymentIntentResponse
	decode(t, rec, &out)
	assert.Equal(t, "pi_1", out.IntentID)
	assert.Equal(t, int64(1050), out.AmountCents)
	assert.Equal(t, domain.StatusPaymentPending, e.repo.orders["order-1"].Status)

	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/api/orders/order-1/payment-intent", tok, `{`, nil).Code)
	assert.Equal(t, http.StatusForbidden, e.do("POST", "/api/orders/order-1/payment-intent", tokenFor(t, "x", "user"), "", nil).Code)
}

func TestCancelEndpoint(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusPlaced})
	tok := tokenFor(t, "cust-1", "user")

	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/api/orders/order-1/cancel", tok, `nope`, nil).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/api/orders/order-1/cancel", tok, `{"reason":"BOGUS"}`, nil).Code)

	rec := e.do("POST", "/api/orders/order-1/cancel", tok, `{"reason":"changed_mind"}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out orderResponse
	decode(t, rec, &out)
	assert.Equal(t, "CANCELLED", out.Status)
	require.NotNil(t, out.Cancellation)
	assert.Equal(t, "CUSTOMER", out.Cancellation.By)
	assert.Equal(t, "CHANGED_MIND", out.Cancellation.Reason)
}

func TestUpdateStatusEndpoint(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusConfirmed})
	mgr := tokenFor(t, "m1", "manager")

	assert.Equal(t, http.StatusBadRequest, e.do("PATCH", "/api/orders/order-1/status", mgr, `{`, nil).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("PATCH", "/api/orders/order-1/status", mgr, `{"status":"WHAT"}`, nil).Code)
	assert.Equal(t, http.StatusForbidden, e.do("PATCH", "/api/orders/order-1/status", tokenFor(t, "cust-1", "user"), `{"status":"IN_PREPARATION"}`, nil).Code)
	assert.Equal(t, http.StatusConflict, e.do("PATCH", "/api/orders/order-1/status", mgr, `{"status":"DELIVERED"}`, nil).Code)

	rec := e.do("PATCH", "/api/orders/order-1/status", mgr, `{"status":"IN_PREPARATION"}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, domain.StatusInPreparation, e.repo.orders["order-1"].Status)

	// Cancelling through PATCH goes through the reasoned cancellation.
	rec = e.do("PATCH", "/api/orders/order-1/status", mgr, `{"status":"CANCELLED","reason":"RESTAURANT_TOO_BUSY"}`, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, domain.StatusCancelled, e.repo.orders["order-1"].Status)
}

func TestInvoiceEndpointWithoutInvoicesIsNotFound(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusConfirmed})
	assert.Equal(t, http.StatusNotFound, e.do("GET", "/api/orders/order-1/invoice", tokenFor(t, "cust-1", "user"), "", nil).Code)
}

func TestInternalRoutesNeedTheServiceKeyAndWork(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusReadyForPickup, Fulfillment: domain.FulfillmentDelivery})
	key := map[string]string{ServiceKeyHeader: serviceKey}

	assert.Equal(t, http.StatusUnauthorized, e.do("GET", "/internal/orders/ready-for-delivery", "", "", nil).Code)

	rec := e.do("GET", "/internal/orders/ready-for-delivery", "", "", key)
	require.Equal(t, http.StatusOK, rec.Code)
	var list []orderResponse
	decode(t, rec, &list)
	require.Len(t, list, 1)

	rec = e.do("GET", "/internal/orders/order-1", "", "", key)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, http.StatusNotFound, e.do("GET", "/internal/orders/zzz", "", "", key).Code)

	assert.Equal(t, http.StatusBadRequest, e.do("PUT", "/internal/orders/order-1/courier", "", `{`, key).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("PUT", "/internal/orders/order-1/courier", "", `{"courier_id":""}`, key).Code)
	rec = e.do("PUT", "/internal/orders/order-1/courier", "", `{"courier_id":"k1"}`, key)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out orderResponse
	decode(t, rec, &out)
	require.NotNil(t, out.CourierID)
	assert.Equal(t, "k1", *out.CourierID)

	assert.Equal(t, http.StatusBadRequest, e.do("PATCH", "/internal/orders/order-1/status", "", `{`, key).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("PATCH", "/internal/orders/order-1/status", "", `{"status":"WHAT"}`, key).Code)
	rec = e.do("PATCH", "/internal/orders/order-1/status", "", `{"status":"IN_DELIVERY","courier_id":"k1"}`, key)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, domain.StatusInDelivery, e.repo.orders["order-1"].Status)

	e.repo.orders["order-1"].Status = domain.StatusReadyForPickup
	assert.Equal(t, http.StatusNoContent, e.do("DELETE", "/internal/orders/order-1/courier/k1", "", "", key).Code)
	assert.Nil(t, e.repo.orders["order-1"].CourierID)
}

func TestSalesInternalHidesCustomerData(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "secret-customer", DeliveryAddress: "secret address", RestaurantID: restoID, Status: domain.StatusDelivered, TotalAmountCents: 1000})
	key := map[string]string{ServiceKeyHeader: serviceKey}

	rec := e.do("GET", "/internal/orders/sales?restaurantId="+restoID+"&limit=1", "", "", key)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "secret")
	assert.Equal(t, "1", rec.Header().Get("X-Next-Offset"))
	var sales []saleResponse
	decode(t, rec, &sales)
	require.Len(t, sales, 1)
	assert.Equal(t, int64(1000), sales[0].TotalAmountCents)

	assert.Equal(t, http.StatusBadRequest, e.do("GET", "/internal/orders/sales", "", "", key).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("GET", "/internal/orders/sales?restaurantId=x&status=BOGUS", "", "", key).Code)
}

func TestReviewEndpoints(t *testing.T) {
	e := newEnv(t)
	e.seed(domain.Order{CustomerID: "cust-1", RestaurantID: restoID, Status: domain.StatusDelivered})
	tok := tokenFor(t, "cust-1", "user")

	assert.Equal(t, http.StatusNoContent, e.do("GET", "/api/orders/order-1/review", tok, "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/api/orders/order-1/review", tok, `{`, nil).Code)
	assert.Equal(t, http.StatusBadRequest, e.do("POST", "/api/orders/order-1/review", tok, `{"rating":9}`, nil).Code)

	rec := e.do("POST", "/api/orders/order-1/review", tok, `{"rating":5,"comment":"top"}`, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var rv reviewResponse
	decode(t, rec, &rv)
	assert.Equal(t, 5, rv.Rating)
	assert.Equal(t, "order-1", rv.ID)
	assert.NotContains(t, rec.Body.String(), "cust-1", "the customer is never named")
}

func TestPublicReviewListsAndModeration(t *testing.T) {
	e := newEnv(t)

	assert.Equal(t, http.StatusBadRequest, e.do("GET", "/api/reviews/?restaurantId=nope", "", "", nil).Code)
	rec := e.do("GET", "/api/reviews/?restaurantId="+restoID+"&limit=999&offset=-3", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "public, max-age=60", rec.Header().Get("Cache-Control"))
	var list restaurantReviewsResponse
	decode(t, rec, &list)
	assert.Equal(t, 3, list.Count)
	assert.Equal(t, 4.3, list.Average, "rounded to one decimal")
	assert.Empty(t, list.Items)

	assert.Equal(t, http.StatusBadRequest, e.do("GET", "/api/reviews/summary?restaurantIds=bad", "", "", nil).Code)
	rec = e.do("GET", "/api/reviews/summary?restaurantIds="+restoID+",%20,", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var sums []reviewSummaryResponse
	decode(t, rec, &sums)
	require.Len(t, sums, 1)
	assert.Equal(t, restoID, sums[0].RestaurantID)
	rec = e.do("GET", "/api/reviews/summary", "", "", nil)
	assert.Equal(t, strings.TrimSpace(rec.Body.String()), "[]")

	assert.Equal(t, http.StatusUnauthorized, e.do("DELETE", "/api/reviews/order-1", "", "", nil).Code)
	assert.Equal(t, http.StatusForbidden, e.do("DELETE", "/api/reviews/order-1", tokenFor(t, "cust-1", "user"), "", nil).Code)
	assert.Equal(t, http.StatusNoContent, e.do("DELETE", "/api/reviews/order-1", tokenFor(t, "boss", "admin"), "", nil).Code)
}

func TestReviewsUnavailableWithoutRepository(t *testing.T) {
	repo := &memRepo{orders: map[string]*domain.Order{}}
	uc := application.NewUseCases(application.Deps{Orders: repo})
	r := NewRouter(NewOrderHandler(uc), testJWT, serviceKey, zerolog.Nop(), nil)
	req := httptest.NewRequest("GET", "/api/reviews/?restaurantId="+restoID, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestAuthMiddleware(t *testing.T) {
	var got application.Actor
	h := Auth(testJWT)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = actorFrom(r) }))
	call := func(mod func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/x", nil)
		mod(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	tok := signTestToken(t, jwt.MapClaims{"sub": "u1", "tenant_id": "t1", "email": "u@x.y", "role_slugs": []any{"Manager", 7, "user"}})
	rec := call(func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) })
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, application.Actor{UserID: "u1", TenantID: "t1", Email: "u@x.y", Token: tok, RoleSlugs: []string{"manager", "user"}}, got)

	got = application.Actor{}
	rec = call(func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "auth_token", Value: tok}) })
	assert.Equal(t, http.StatusOK, rec.Code, "the cookie is accepted too")
	assert.Equal(t, "u1", got.UserID)

	assert.Equal(t, http.StatusUnauthorized, call(func(*http.Request) {}).Code)
	assert.Equal(t, http.StatusUnauthorized, call(func(r *http.Request) { r.Header.Set("Authorization", "Bearer junk") }).Code)
	noSub := signTestToken(t, jwt.MapClaims{"sub": ""})
	rec = call(func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+noSub) })
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Body.String(), "no subject")
}

func TestRequestIDAndLoggerMiddlewares(t *testing.T) {
	var buf bytes.Buffer
	log := zerolog.New(&buf)
	h := RequestID(Logger(log)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/ping", nil)
	req.Header.Set("X-Request-ID", "abc")
	h.ServeHTTP(rec, req)
	assert.Equal(t, "abc", rec.Header().Get("X-Request-ID"))
	assert.Contains(t, buf.String(), `"request_id":"abc"`)
	assert.Contains(t, buf.String(), `"status":418`)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/ping", nil))
	assert.NotEmpty(t, rec.Header().Get("X-Request-ID"), "an id is generated when none is sent")
}

func TestHealthDocsAndMetricsRoutes(t *testing.T) {
	e := newEnv(t)
	for path, want := range map[string]string{
		"/healthz": "ok", "/readyz": "ready", "/api/orders/healthz": "ok", "/api/orders/readyz": "ready",
	} {
		rec := e.do("GET", path, "", "", nil)
		assert.Equal(t, http.StatusOK, rec.Code, path)
		assert.Contains(t, rec.Body.String(), want, path)
	}
	assert.Equal(t, "application/yaml", e.do("GET", "/api/orders/docs/openapi.yaml", "", "", nil).Header().Get("Content-Type"))
	assert.Contains(t, e.do("GET", "/api/orders/docs", "", "", nil).Body.String(), "api-reference")
	assert.Equal(t, http.StatusOK, e.do("GET", "/metrics", "", "", nil).Code)

	failing := NewRouter(NewOrderHandler(application.NewUseCases(application.Deps{})), testJWT, serviceKey, zerolog.Nop(),
		func(context.Context) error { return context.DeadlineExceeded })
	rec := httptest.NewRecorder()
	failing.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "db unavailable")
}

func TestWriteDomainErrorMapsEveryCode(t *testing.T) {
	for code, want := range map[domain.ErrorCode]int{
		domain.ErrCodeValidation: 400, domain.ErrCodeNotFound: 404, domain.ErrCodeForbidden: 403,
		domain.ErrCodeInvalidTransition: 409, domain.ErrCodeConflict: 409, domain.ErrCodePayment: 502,
		domain.ErrCodeOutOfStock: 409, domain.ErrCodeUnavailable: 503, domain.ErrorCode("???"): 500,
	} {
		rec := httptest.NewRecorder()
		writeDomainError(rec, httptest.NewRequest("GET", "/", nil), &domain.Error{Code: code, Message: "m"})
		assert.Equal(t, want, rec.Code, string(code))
	}
	rec := httptest.NewRecorder()
	writeDomainError(rec, httptest.NewRequest("GET", "/", nil), context.Canceled)
	assert.Equal(t, 500, rec.Code)
	assert.NotContains(t, rec.Body.String(), "canceled", "internal errors are not leaked")
}

func TestToOrderResponseIncludesCancellationAndCourier(t *testing.T) {
	at := time.Now()
	courier := "k1"
	promo := "P"
	o := &domain.Order{ID: "o", CourierID: &courier, PromoCode: &promo, DiscountCents: 100, TotalAmountCents: 500,
		Cancellation: domain.Cancellation{By: domain.CancelledByCustomer, Reason: domain.ReasonOther, Comment: "c", At: &at}}
	r := toOrderResponse(o)
	assert.Equal(t, int64(400), r.AmountDueCents)
	require.NotNil(t, r.Cancellation)
	assert.Equal(t, "OTHER", r.Cancellation.Reason)
	assert.Equal(t, &courier, r.CourierID)
	assert.Empty(t, r.Items)
}
