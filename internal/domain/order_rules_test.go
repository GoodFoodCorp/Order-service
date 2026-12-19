package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorConstructorsSetCodeAndMessage(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		code ErrorCode
	}{
		{"payment", NewPaymentError("card declined"), ErrCodePayment},
		{"out of stock", NewOutOfStockError("no more burgers"), ErrCodeOutOfStock},
		{"unavailable", NewUnavailableError("down"), ErrCodeUnavailable},
		{"conflict", NewConflictError("again"), ErrCodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, tt.err.Code)
			assert.Equal(t, string(tt.code)+": "+tt.err.Message, tt.err.Error())
			var target *Error
			assert.True(t, errors.As(error(tt.err), &target))
		})
	}
}

func TestParseFulfillment(t *testing.T) {
	f, err := ParseFulfillment("")
	require.NoError(t, err)
	assert.Equal(t, FulfillmentDelivery, f)

	f, err = ParseFulfillment("  pickup ")
	require.NoError(t, err)
	assert.Equal(t, FulfillmentPickup, f)

	_, err = ParseFulfillment("drone")
	var de *Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, ErrCodeValidation, de.Code)
}

func TestEventTypeForAndNewOrderEvent(t *testing.T) {
	assert.Equal(t, "order.ready_for_pickup", EventTypeFor(StatusReadyForPickup))
	assert.Equal(t, EventOrderReadyForPickup, EventTypeFor(StatusReadyForPickup))

	o := &Order{ID: "o1", CustomerID: "c1", RestaurantID: "r1", Status: StatusCancelled,
		TotalAmountCents: 1000, DiscountCents: 100, DeliveryFeeCents: 200, TipCents: 50,
		DeliveryAddress: "1 rue X", Fulfillment: FulfillmentDelivery,
		Cancellation: Cancellation{By: CancelledByRestaurant, Reason: ReasonRestaurantClosing}}
	ev := NewOrderEvent(o)
	assert.NotEmpty(t, ev.ID)
	assert.Equal(t, "order.cancelled", ev.Type)
	assert.Equal(t, int64(1150), ev.Data.AmountDueCents)
	assert.Equal(t, "o1", ev.Data.OrderID)
	assert.Equal(t, "DELIVERY", ev.Data.Fulfillment)
	assert.Equal(t, "RESTAURANT", ev.Data.CancelledBy)
	assert.Equal(t, "RESTAURANT_CLOSING", ev.Data.CancellationReason)
	assert.WithinDuration(t, time.Now(), ev.OccurredAt, time.Minute)
}

func TestSetTip(t *testing.T) {
	o := &Order{}
	require.NoError(t, o.SetTip(250))
	assert.Equal(t, int64(250), o.TipCents)
	require.NoError(t, o.SetTip(MaxTipCents))
	assert.Error(t, o.SetTip(-1))
	assert.Error(t, o.SetTip(MaxTipCents+1))
	assert.Equal(t, int64(MaxTipCents), o.TipCents, "a refused tip leaves the previous one")
}

func TestApplyPromo(t *testing.T) {
	o := &Order{TotalAmountCents: 1000}
	require.NoError(t, o.ApplyPromo("WELCOME", 300))
	require.NotNil(t, o.PromoCode)
	assert.Equal(t, "WELCOME", *o.PromoCode)
	assert.Equal(t, int64(700), o.AmountDueCents())

	assert.Error(t, o.ApplyPromo("X", -1))
	assert.Error(t, o.ApplyPromo("X", 1001))
	assert.Equal(t, "WELCOME", *o.PromoCode)
}

func TestApplyQuote(t *testing.T) {
	lat, lng := 48.85, 2.35

	t.Run("refused quote is a validation error with the customer message", func(t *testing.T) {
		o := &Order{TotalAmountCents: 1000}
		err := o.ApplyQuote(RestaurantQuote{CanOrder: false, Refusal: "CLOSED"})
		var de *Error
		require.ErrorAs(t, err, &de)
		assert.Equal(t, ErrCodeValidation, de.Code)
		assert.Equal(t, RestaurantQuote{Refusal: "CLOSED"}.RefusalMessage(), de.Message)
	})

	t.Run("delivery takes fee, time and position", func(t *testing.T) {
		o := &Order{TotalAmountCents: 2000, DiscountCents: 500}
		require.NoError(t, o.ApplyQuote(RestaurantQuote{CanOrder: true, DeliveryFeeCents: 299,
			MinimumOrderCents: 1500, EstimatedMinutes: 40, PrepTimeMinutes: 15, DropoffLat: &lat, DropoffLng: &lng}))
		assert.Equal(t, int64(299), o.DeliveryFeeCents)
		assert.Equal(t, 40, o.EstimatedMinutes)
		assert.Equal(t, &lat, o.DropoffLat)
		assert.Equal(t, &lng, o.DropoffLng)
	})

	t.Run("delivery below the minimum on the discounted subtotal", func(t *testing.T) {
		o := &Order{TotalAmountCents: 1600, DiscountCents: 500}
		err := o.ApplyQuote(RestaurantQuote{CanOrder: true, MinimumOrderCents: 1500})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "15,00")
		assert.Zero(t, o.DeliveryFeeCents)
	})

	t.Run("pickup has no fee and uses prep time", func(t *testing.T) {
		o := &Order{TotalAmountCents: 100, Fulfillment: FulfillmentPickup, DeliveryFeeCents: 999}
		require.NoError(t, o.ApplyQuote(RestaurantQuote{CanOrder: true, DeliveryFeeCents: 299,
			MinimumOrderCents: 5000, EstimatedMinutes: 40, PrepTimeMinutes: 15}))
		assert.Zero(t, o.DeliveryFeeCents)
		assert.Equal(t, 15, o.EstimatedMinutes)
	})
}

func TestRefusalMessage(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range []string{"CLOSED", "PAUSED", "OUTOFZONE", "UNKNOWNADDRESS", "INACTIVE", "whatever"} {
		msg := RestaurantQuote{Refusal: r}.RefusalMessage()
		assert.NotEmpty(t, msg)
		assert.False(t, seen[msg], "each refusal has its own message: %s", r)
		seen[msg] = true
	}
}

func TestCourierRules(t *testing.T) {
	courier := "k1"
	tests := []struct {
		name      string
		order     Order
		claimable bool
	}{
		{"delivery in preparation", Order{Status: StatusInPreparation, Fulfillment: FulfillmentDelivery}, true},
		{"delivery ready", Order{Status: StatusReadyForPickup, Fulfillment: FulfillmentDelivery}, true},
		{"delivery placed", Order{Status: StatusPlaced, Fulfillment: FulfillmentDelivery}, false},
		{"pickup ready", Order{Status: StatusReadyForPickup, Fulfillment: FulfillmentPickup}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.claimable, tt.order.IsClaimableByCourier())
		})
	}

	o := &Order{}
	assert.False(t, o.IsAssignedTo(courier))
	o.CourierID = &courier
	assert.True(t, o.IsAssignedTo("k1"))
	assert.False(t, o.IsAssignedTo("k2"))
}

func TestIsCancellableByCustomer(t *testing.T) {
	for st, want := range map[OrderStatus]bool{
		StatusPlaced: true, StatusPaymentPending: true, StatusConfirmed: true,
		StatusInPreparation: false, StatusReadyForPickup: false, StatusDelivered: false, StatusCancelled: false,
	} {
		assert.Equal(t, want, (&Order{Status: st}).IsCancellableByCustomer(), string(st))
	}
}

func TestCancellationIsZeroAndCancel(t *testing.T) {
	assert.True(t, Cancellation{}.IsZero())

	c, err := NewCancellation(CancelledByCustomer, " changed_mind ", " tired ", time.Now())
	require.NoError(t, err)
	assert.False(t, c.IsZero())
	assert.Equal(t, "tired", c.Comment)

	o := &Order{Status: StatusPlaced}
	require.NoError(t, o.Cancel(c))
	assert.Equal(t, StatusCancelled, o.Status)
	assert.Equal(t, c, o.Cancellation)

	// A cancelled order cannot be cancelled again.
	err = o.Cancel(c)
	var de *Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, ErrCodeInvalidTransition, de.Code)
}

func TestNewCancellationRefusals(t *testing.T) {
	now := time.Now()
	_, err := NewCancellation(CancelledBy("NOBODY"), "OTHER", "x", now)
	var de *Error
	require.ErrorAs(t, err, &de)
	assert.Equal(t, ErrCodeForbidden, de.Code)

	_, err = NewCancellation(CancelledByCustomer, " ", "", now)
	require.Error(t, err)
	_, err = NewCancellation(CancelledByCustomer, "ITEM_UNAVAILABLE", "", now)
	require.Error(t, err, "a customer cannot use a restaurant reason")
	_, err = NewCancellation(CancelledByCustomer, "OTHER", "ab", now)
	require.Error(t, err)
	long := make([]rune, MaxCancellationCommentLength+1)
	for i := range long {
		long[i] = 'a'
	}
	_, err = NewCancellation(CancelledByCustomer, "OTHER", string(long), now)
	require.Error(t, err)
}

func TestTransitionToPickupAndDeliveryDiverge(t *testing.T) {
	d := &Order{Status: StatusReadyForPickup, Fulfillment: FulfillmentDelivery}
	require.Error(t, d.TransitionTo(StatusDelivered))
	require.NoError(t, d.TransitionTo(StatusInDelivery))

	p := &Order{Status: StatusReadyForPickup, Fulfillment: FulfillmentPickup}
	require.Error(t, p.TransitionTo(StatusInDelivery))
	require.NoError(t, p.TransitionTo(StatusDelivered))

	c := &Order{Status: StatusPaymentPending}
	require.NoError(t, c.TransitionTo(StatusConfirmed))
	assert.NotNil(t, c.ConfirmedAt)
}
