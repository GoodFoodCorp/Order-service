package promoclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreviewForwardsTheCustomerToken(t *testing.T) {
	var gotAuth, gotPath, gotCode, gotAmount string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		gotCode, gotAmount = r.URL.Query().Get("code"), r.URL.Query().Get("amountCents")
		_, _ = w.Write([]byte(`{"code":"WELCOME","discount_cents":250}`))
	}))
	defer srv.Close()

	p, err := New(srv.URL, "key", nil).Preview(context.Background(), "jwt", "WELCOME", 2000)
	require.NoError(t, err)
	assert.Equal(t, "Bearer jwt", gotAuth)
	assert.Equal(t, "/api/promos/preview", gotPath)
	assert.Equal(t, "WELCOME", gotCode)
	assert.Equal(t, "2000", gotAmount)
	assert.Equal(t, "WELCOME", p.Code)
	assert.Equal(t, int64(250), p.DiscountCents)
}

func TestRedeemUsesTheInternalRouteAndServiceKey(t *testing.T) {
	var gotKey, gotMethod, gotPath string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotMethod, gotPath = r.Header.Get("X-Service-Key"), r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"code":"X","discount_cents":300}`))
	}))
	defer srv.Close()

	cents, err := New(srv.URL, "secret", nil).Redeem(context.Background(), "X", "o1", "c1", 2000)
	require.NoError(t, err)
	assert.Equal(t, int64(300), cents)
	assert.Equal(t, "secret", gotKey)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "/internal/promos/redeem", gotPath)
	assert.Equal(t, "o1", body["order_id"])
	assert.Equal(t, "c1", body["customer_id"])
	assert.EqualValues(t, 2000, body["order_amount_cents"])
}

func TestReleaseEscapesTheOrderIDAndAcceptsNoContent(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.EscapedPath()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	require.NoError(t, New(srv.URL, "k", nil).Release(context.Background(), "a/b"))
	assert.Equal(t, http.MethodDelete, gotMethod)
	assert.Equal(t, "/internal/promos/redemptions/a%2Fb", gotPath)
}

func TestErrorsCarryPromoServiceMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/promos/preview" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":"code expired"}`))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	c := New(srv.URL, "k", nil)

	_, err := c.Preview(context.Background(), "t", "OLD", 100)
	require.EqualError(t, err, "code expired")

	err = c.Release(context.Background(), "o1")
	require.EqualError(t, err, "promo-service returned 502")
}

func TestInvalidBodyAndUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	c := New(srv.URL, "k", nil)
	_, err := c.Preview(context.Background(), "t", "X", 1)
	require.ErrorContains(t, err, "invalid promo-service response")
	srv.Close()

	_, err = c.Redeem(context.Background(), "X", "o", "c", 1)
	require.ErrorContains(t, err, "promo-service unreachable")
}
