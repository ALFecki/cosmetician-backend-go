package main

import (
	"testing"

	"github.com/google/uuid"
)

func TestAnalyticsEventAllowlist(t *testing.T) {
	visitID, productID := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		event analyticsEvent
		want  bool
	}{
		{"consented visit", analyticsEvent{ID: visitID, Kind: "visit", Device: "mobile", Source: "instagram", Campaign: "winter_care"}, true},
		{"search outcome only", analyticsEvent{ID: uuid.New(), Kind: "search_results", Context: "empty"}, true},
		{"product recorded", analyticsEvent{ID: uuid.New(), Kind: "cart_add", EntityID: &productID, Context: "product"}, true},
		{"client cannot create purchase", analyticsEvent{ID: uuid.New(), Kind: "purchase"}, false},
		{"visit identity mismatch", analyticsEvent{ID: uuid.New(), Kind: "visit", Device: "mobile", Source: "direct"}, false},
		{"raw URL", analyticsEvent{ID: visitID, Kind: "visit", Source: "instagram", Device: "mobile", Campaign: "https://example.test"}, false},
		{"raw form data", analyticsEvent{ID: uuid.New(), Kind: "delivery_outside", Context: "Минск, Тестовая, 12"}, false},
		{"payment route data", analyticsEvent{ID: uuid.New(), Kind: "payment_redirect", EntityID: &productID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validAnalyticsEvent(visitID, tc.event); got != tc.want {
				t.Fatalf("validAnalyticsEvent = %t, want %t", got, tc.want)
			}
		})
	}
}
