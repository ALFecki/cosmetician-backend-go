package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestCourierLocalities(t *testing.T) {
	handler := newHandler(nil, nil, nil, false)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/checkout/courier-localities", nil))
	var localities []string
	assertCartStatus(t, response, http.StatusOK)
	if err := json.Unmarshal(response.Body.Bytes(), &localities); err != nil {
		t.Fatal(err)
	}
	if len(localities) == 0 || localities[0] != "Минск" || !slices.Contains(localities, "Копище (Минский район)") {
		t.Fatalf("unexpected courier localities: %v", localities)
	}
	for _, test := range []struct {
		city    string
		allowed bool
	}{
		{"  г. МИНСК  ", true},
		{"Мінск", true},
		{"д. Копище (Минский район)", true},
		{"Копище", false},
		{"Ждановичи (Минский район)", true},
		{"Ждановичи (Пуховичский район)", false},
		{"Щемыслица (Минский район)", true},
		{"Витебск", false},
		{"Гродно", false},
		{"Минский район", false},
		{"", false},
	} {
		t.Run(test.city, func(t *testing.T) {
			if err := validateCourierLocality(test.city); (err == nil) != test.allowed {
				t.Fatalf("allowed = %t, want %t", err == nil, test.allowed)
			}
		})
	}
}
