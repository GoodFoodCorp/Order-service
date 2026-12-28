package invoicedoc

import (
	"strings"
	"testing"
	"time"

	"goodfood/order-service/internal/domain"
)

func TestEurosTheFrenchWay(t *testing.T) {
	for cents, want := range map[int64]string{2378: "23,78 €", 123450: "1 234,50 €", 5: "0,05 €"} {
		if got := Euros(cents); got != want {
			t.Errorf("%d: %q, want %q", cents, got, want)
		}
	}
}

func TestInvoicePageEscapesWhatCustomersAndRestaurantsTyped(t *testing.T) {
	inv := &domain.Invoice{Number: "GF-2026-000001", IssuedAt: time.Now(), OrderID: "abcdef1234",
		RestaurantName: "<script>alert(1)</script>", Lines: []domain.InvoiceLine{{Label: "Burger", Quantity: 1, TotalCents: 1000, VATRate: 10}}}
	page, err := HTML(inv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(page), "<script>alert") || !strings.Contains(string(page), "GF-2026-000001") {
		t.Fatal("the page must escape data and show the number")
	}
	if !strings.Contains(string(page), "Commande #EF1234") {
		t.Error("the page names the order like the rest of the app: by the end of its id")
	}
}

func TestTextListsLinesDiscountTipAndTotals(t *testing.T) {
	inv := &domain.Invoice{Number: "GF-2026-000002", IssuedAt: time.Now(), OrderID: "abcdef1234567",
		Seller:        domain.Seller{Name: "Good Food SAS"},
		Lines:         []domain.InvoiceLine{{Label: "Burger", Quantity: 2, TotalCents: 2000, VATRate: 10}},
		DiscountCents: 300, TipCents: 150, TotalExclVATCents: 1500, TotalVATCents: 150, TotalCents: 1650}
	txt := Text(inv)
	for _, want := range []string{"GF-2026-000002", "Good Food SAS", "#234567,", "2 × Burger : " + Euros(2000) + " (TVA 10 %)",
		"Réduction : -" + Euros(300), "Pourboire : " + Euros(150), "Total payé TTC : " + Euros(1650)} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}

	short := Text(&domain.Invoice{Number: "N", OrderID: "ab", IssuedAt: time.Now()})
	if strings.Contains(short, "Réduction") || strings.Contains(short, "Pourboire") {
		t.Error("no discount or tip line when there is none")
	}
	if !strings.Contains(short, "#AB,") {
		t.Errorf("short order id kept whole: %s", short)
	}
}
