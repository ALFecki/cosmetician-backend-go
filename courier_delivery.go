package main

import (
	"net/http"
	"slices"
	"strings"
)

func serveCourierLocalities(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Link", `<https://opendatacommons.org/licenses/odbl/1-0/>; rel="license", <https://www.openstreetmap.org/copyright>; rel="attribution", <https://www.geonames.org/>; rel="attribution"`)
	writeJSON(w, courierLocalities)
}

func validateCourierLocality(city string) error {
	city = strings.ToLower(strings.Join(strings.Fields(city), " "))
	for _, prefix := range []string{"аг.", "г.п.", "г.", "д.", "п."} {
		if strings.HasPrefix(city, prefix) {
			city = strings.TrimSpace(strings.TrimPrefix(city, prefix))
			break
		}
	}
	if city == "мінск" || city == "minsk" {
		city = "минск"
	}
	city = strings.ReplaceAll(city, "ё", "е")
	if slices.ContainsFunc(courierLocalities, func(allowed string) bool {
		return strings.EqualFold(strings.ReplaceAll(allowed, "ё", "е"), city)
	}) {
		return nil
	}
	return quoteInputError("Для курьера магазина выберите Минск или населённый пункт Минского района из списка. Для остальных адресов доступна Европочта.")
}
