//go:build integration

package postgres

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"goodfood/order-service/internal/domain"
)

// Run with: TEST_DATABASE_URL=postgres://... go test -tags integration ./internal/adapter/postgres/
func setupRepo(t *testing.T) *OrderRepository {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	if err := Migrate(url); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := Connect(context.Background(), url, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewOrderRepository(pool)
}

func newStoredOrder(t *testing.T, repo *OrderRepository, status domain.OrderStatus) *domain.Order {
	t.Helper()
	order, err := domain.NewOrder(uuid.NewString(), uuid.NewString(), "12 rue de Paris", []domain.NewOrderItemInput{
		{MenuItemID: uuid.NewString(), MenuItemName: "Burger", Quantity: 2, UnitPriceCents: 1299},
		{MenuItemID: uuid.NewString(), MenuItemName: "Soda", Quantity: 1, UnitPriceCents: 300},
	})
	if err != nil {
		t.Fatal(err)
	}
	order.Status = status
	if err := repo.Create(context.Background(), order); err != nil {
		t.Fatal(err)
	}
	return order
}

func TestCreateAndReadBack(t *testing.T) {
	repo := setupRepo(t)
	order := newStoredOrder(t, repo, domain.StatusPlaced)

	got, err := repo.GetByID(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalAmountCents != order.TotalAmountCents || len(got.Items) != 2 || got.CourierID != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestAssignCourierIsACompareAndSet(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	order := newStoredOrder(t, repo, domain.StatusReadyForPickup)
	first, second := uuid.NewString(), uuid.NewString()

	if applied, err := repo.AssignCourier(ctx, order.ID, first); err != nil || !applied {
		t.Fatalf("first claim: %v %v", applied, err)
	}
	if applied, _ := repo.AssignCourier(ctx, order.ID, first); !applied {
		t.Fatal("re-claim by the same courier must apply")
	}
	if applied, _ := repo.AssignCourier(ctx, order.ID, second); applied {
		t.Fatal("a second courier must lose")
	}
	got, _ := repo.GetByID(ctx, order.ID)
	if !got.IsAssignedTo(first) {
		t.Fatalf("courier = %v", got.CourierID)
	}

	if err := repo.UnassignCourier(ctx, order.ID, second); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.GetByID(ctx, order.ID); !got.IsAssignedTo(first) {
		t.Fatal("only the assigned courier can be removed")
	}
	if err := repo.UnassignCourier(ctx, order.ID, first); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.GetByID(ctx, order.ID); got.CourierID != nil {
		t.Fatal("courier not cleared")
	}

	confirmed := newStoredOrder(t, repo, domain.StatusConfirmed)
	if applied, _ := repo.AssignCourier(ctx, confirmed.ID, first); applied {
		t.Fatal("a CONFIRMED order is not claimable yet")
	}
}

func countEvents(t *testing.T, repo *OrderRepository, orderID, routingKey string) int {
	t.Helper()
	var n int
	err := repo.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE routing_key = $1 AND payload->'data'->>'orderId' = $2`,
		routingKey, orderID).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStatusChangesWriteTheirEventAtomically(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	order := newStoredOrder(t, repo, domain.StatusInPreparation)

	order.Status = domain.StatusReadyForPickup
	if err := repo.UpdateStatus(ctx, order, domain.StatusInPreparation, domain.NewOrderEvent(order)); err != nil {
		t.Fatal(err)
	}
	// A stale writer still believing IN_PREPARATION: no-op, and no event.
	if err := repo.UpdateStatus(ctx, order, domain.StatusInPreparation, domain.NewOrderEvent(order)); err != nil {
		t.Fatal(err)
	}
	if n := countEvents(t, repo, order.ID, domain.EventOrderReadyForPickup); n != 1 {
		t.Fatalf("ready events = %d, want 1", n)
	}

	order.Status = domain.StatusCancelled
	if err := repo.CancelWithStockSync(ctx, order, domain.NewOrderEvent(order)); err != nil {
		t.Fatal(err)
	}
	if err := repo.CancelWithStockSync(ctx, order, domain.NewOrderEvent(order)); err == nil {
		t.Fatal("a second cancellation must be refused")
	}
	if n := countEvents(t, repo, order.ID, "order.cancelled"); n != 1 {
		t.Fatalf("cancelled events = %d, want 1", n)
	}
}

func TestCancellationReasonIsStoredAndRead(t *testing.T) {
	repo := setupRepo(t)
	ctx := context.Background()
	order := newStoredOrder(t, repo, domain.StatusConfirmed)
	cancellation, err := domain.NewCancellation(domain.CancelledByRestaurant, "ITEM_UNAVAILABLE", "plus de pain", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := order.Cancel(cancellation); err != nil {
		t.Fatal(err)
	}
	if err := repo.CancelWithStockSync(ctx, order, domain.NewOrderEvent(order)); err != nil {
		t.Fatal(err)
	}

	stored, err := repo.GetByID(ctx, order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Cancellation.By != domain.CancelledByRestaurant || stored.Cancellation.Reason != domain.ReasonItemUnavailable ||
		stored.Cancellation.Comment != "plus de pain" || stored.Cancellation.At == nil {
		t.Fatalf("cancellation = %+v", stored.Cancellation)
	}
	other := newStoredOrder(t, repo, domain.StatusConfirmed)
	if read, _ := repo.GetByID(ctx, other.ID); !read.Cancellation.IsZero() {
		t.Fatalf("a live order has no cancellation, got %+v", read.Cancellation)
	}
}

func TestCancellationMarksRefundPendingFromPaymentOn(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	cases := map[domain.OrderStatus]domain.RefundSyncState{
		domain.StatusPlaced:         domain.RefundSyncNone,
		domain.StatusPaymentPending: domain.RefundSyncPending,
		domain.StatusConfirmed:      domain.RefundSyncPending,
	}
	for status, want := range cases {
		order := newStoredOrder(t, repo, status)
		order.Status = domain.StatusCancelled
		if err := repo.CancelWithStockSync(ctx, order, nil); err != nil {
			t.Fatal(err)
		}
		if order.RefundSync != want {
			t.Fatalf("%s: refund_sync = %s, want %s", status, order.RefundSync, want)
		}
		if want == domain.RefundSyncPending {
			pending, err := repo.ListByRefundSync(ctx, domain.RefundSyncPending, 1000)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, o := range pending {
				found = found || o.ID == order.ID
			}
			if !found {
				t.Fatalf("%s: order not listed as pending refund", status)
			}
			if applied, _ := repo.UpdateRefundSync(ctx, order.ID, domain.RefundSyncPending, domain.RefundSyncDone); !applied {
				t.Fatal("refund completion not applied")
			}
		}
	}
}

func TestRestaurantListingIsPaginatedFilteredAndLoadsItems(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	restaurant := uuid.NewString()
	for _, status := range []domain.OrderStatus{domain.StatusConfirmed, domain.StatusConfirmed, domain.StatusDelivered} {
		o := newStoredOrder(t, repo, status)
		if _, err := repo.pool.Exec(ctx, `UPDATE orders SET restaurant_id = $1 WHERE id = $2`, restaurant, o.ID); err != nil {
			t.Fatal(err)
		}
	}

	page, err := repo.ListByRestaurant(ctx, restaurant, domain.NewListFilter(2, 0, nil))
	if err != nil || len(page) != 2 {
		t.Fatalf("got %d %v", len(page), err)
	}
	for _, o := range page {
		if len(o.Items) != 2 {
			t.Fatalf("order %s has %d items, want 2", o.ID, len(o.Items))
		}
	}
	confirmed, _ := repo.ListByRestaurant(ctx, restaurant, domain.NewListFilter(50, 0, []domain.OrderStatus{domain.StatusConfirmed}))
	if len(confirmed) != 2 {
		t.Fatalf("status filter: got %d", len(confirmed))
	}
	rest, _ := repo.ListByRestaurant(ctx, restaurant, domain.NewListFilter(2, 2, nil))
	if len(rest) != 1 {
		t.Fatalf("second page: got %d", len(rest))
	}
}

func TestIdempotencyKeyIsUniquePerCustomer(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	key := "checkout-" + uuid.NewString()
	first, _ := domain.NewOrder(uuid.NewString(), uuid.NewString(), "addr", []domain.NewOrderItemInput{
		{MenuItemID: uuid.NewString(), MenuItemName: "Burger", Quantity: 1, UnitPriceCents: 100}})
	first.IdempotencyKey = &key
	if err := repo.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	dup, _ := domain.NewOrder(first.CustomerID, first.RestaurantID, "addr", []domain.NewOrderItemInput{
		{MenuItemID: uuid.NewString(), MenuItemName: "Burger", Quantity: 1, UnitPriceCents: 100}})
	dup.IdempotencyKey = &key
	if err := repo.Create(ctx, dup); err == nil {
		t.Fatal("same customer and key must conflict")
	}
	got, err := repo.GetByIdempotencyKey(ctx, first.CustomerID, key)
	if err != nil || got.ID != first.ID {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestLockerRunsTheJobOnOneHolderAtATime(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	locker := NewLocker(repo.pool)
	inner := false
	ran, err := locker.RunExclusive(ctx, 4242, func(ctx context.Context) {
		inner, _ = locker.RunExclusive(ctx, 4242, func(context.Context) {})
	})
	if err != nil || !ran {
		t.Fatalf("outer: %v %v", ran, err)
	}
	if inner {
		t.Fatal("a second holder must skip while the lock is held")
	}
	if ran, _ := locker.RunExclusive(ctx, 4242, func(context.Context) {}); !ran {
		t.Fatal("the lock must be released after the job")
	}
}

func TestPickupOrdersRoundTripAndAreNeverClaimable(t *testing.T) {
	ctx := context.Background()
	repo := setupRepo(t)
	order, _ := domain.NewOrderFor(domain.OrderSpec{CustomerID: uuid.NewString(), RestaurantID: uuid.NewString(),
		Fulfillment: domain.FulfillmentPickup, Items: []domain.NewOrderItemInput{
			{MenuItemID: uuid.NewString(), MenuItemName: "Burger", Quantity: 1, UnitPriceCents: 1000}}})
	_ = order.SetTip(150)
	order.Status = domain.StatusReadyForPickup
	if err := repo.Create(ctx, order); err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetByID(ctx, order.ID)
	if err != nil || !got.IsPickup() || got.TipCents != 150 || got.AmountDueCents() != 1150 {
		t.Fatalf("got %+v %v", got, err)
	}
	if applied, _ := repo.AssignCourier(ctx, order.ID, uuid.NewString()); applied {
		t.Fatal("a pickup must never be assigned to a courier")
	}
	waiting, _ := repo.ListAwaitingCourier(ctx, 1000)
	for _, o := range waiting {
		if o.ID == order.ID {
			t.Fatal("a pickup must not be listed for couriers")
		}
	}
}
