package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const adminBannerPath = "/api/admin/banner"
const hiddenTestBanner = "00000000-0000-4000-8000-000000000303"

func TestAdminBannerAuthorization(t *testing.T) {
	key := []byte("test-only")
	auth := &accountAuth{key: key, bannerDB: nilCartDatabase{}}
	handler := newHandler(nil, nil, auth, false)
	customer := profileCookie(t, key, testAccountID, false, false, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	wrongKey := profileCookie(t, []byte("separate-fixture-key"), testAdminID, true, false, false)
	for _, route := range []struct {
		method, path string
	}{
		{http.MethodGet, adminBannerPath},
		{http.MethodGet, adminBannerPath + "/" + hiddenTestBanner},
		{http.MethodPost, adminBannerPath},
		{http.MethodPatch, adminBannerPath + "/" + hiddenTestBanner},
		{http.MethodPatch, adminBannerPath + "/order"},
		{http.MethodDelete, adminBannerPath + "/" + hiddenTestBanner},
	} {
		for _, tc := range []struct {
			name, csrf string
			cookie     *http.Cookie
		}{
			{"no cookie", "", nil},
			{"customer", "fixture-csrf", customer},
			{"invalid signature", "fixture-csrf", wrongKey},
			{"moderator without csrf", "", moderator},
			{"moderator wrong csrf", "wrong", moderator},
		} {
			t.Run(route.method+"/"+tc.name, func(t *testing.T) {
				response := bannerRawRequest(t, handler, route.method, route.path, "{}", tc.cookie, tc.csrf)
				assertCartStatus(t, response, http.StatusUnauthorized)
			})
		}
	}
	disabled := newHandler(nil, nil, &accountAuth{key: key}, false)
	assertCartStatus(t, newCartRequest(t, disabled, http.MethodGet, adminBannerPath, nil, moderator), http.StatusNotFound)
}

func TestAdminBannerContract(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
	admin := profileCookie(t, key, testAdminID, true, false, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)

	list := newCartRequest(t, handler, http.MethodGet, adminBannerPath+"?limit=1&includeDeleted=false", nil, admin)
	var banners listResponse[banner]
	readOrderHistory(t, list, &banners)
	if banners.Status != "success" || banners.Length != 5 || banners.Page != nil || banners.Limit != nil ||
		banners.Data[0].ID != defaultHomeBanner.ID || banners.Data[1].ID.String() != hiddenTestBanner ||
		list.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected the welcome and existing admin banners sorted by order and ID")
	}
	public := func() listResponse[banner] {
		t.Helper()
		var result listResponse[banner]
		readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner", nil, nil), &result)
		return result
	}
	if public().Length != 3 {
		t.Fatal("a hidden banner is present in the public feed")
	}

	var single struct {
		Status string `json:"status"`
		Data   banner `json:"data"`
	}
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, adminBannerPath+"/"+hiddenTestBanner, nil, moderator), &single)
	if single.Status != "success" || single.Data.IsActive || single.Data.ID.String() != hiddenTestBanner {
		t.Fatal("moderator did not see the hidden record")
	}

	create := `{"image":"/images/testing/banner.jpg","ignored":"field"}`
	readOrderHistory(t, bannerRawRequest(t, handler, http.MethodPost, adminBannerPath, create, moderator, "fixture-csrf"), &single)
	created := single.Data
	if single.Status != "success" || !created.ID.Valid || created.IsActive || created.SortOrder != 0 ||
		created.Title != "" || created.Image != "/images/testing/banner.jpg" || !created.UpdatedAt.Valid {
		t.Fatalf("unexpected defaults: %+v", created)
	}

	id := adminBannerPath + "/" + created.ID.String()
	var wg sync.WaitGroup
	for _, payload := range []string{
		`{"title":"Новый слайд","isActive":true}`,
		`{"subtitle":"Новая подпись","sortOrder":1,"buttonText":"В каталог","buttonLink":"/products"}`,
	} {
		wg.Go(func() {
			response := bannerRawRequest(t, handler, http.MethodPatch, id, payload, moderator, "fixture-csrf")
			if response.Code != http.StatusOK {
				t.Errorf("concurrent edit failed: %d %s", response.Code, response.Body)
			}
		})
	}
	wg.Wait()
	feed := public()
	if feed.Length != 4 || feed.Data[0].ID != created.ID || feed.Data[0].Title != "Новый слайд" ||
		feed.Data[0].Subtitle != "Новая подпись" || feed.Data[0].ButtonLink != "/products" {
		t.Fatal("concurrent partial edits overwrote fields or changed sorting")
	}

	bad := bannerRawRequest(t, handler, http.MethodPatch, id, `{"buttonLink":""}`, moderator, "fixture-csrf")
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "Укажите и текст, и ссылку кнопки") {
		t.Fatal("invalid resulting banner was not rejected")
	}
	readOrderHistory(t, bannerRawRequest(t, handler, http.MethodPatch, id,
		`{"isActive":false,"title":null}`, moderator, "fixture-csrf"), &single)
	if single.Data.IsActive || single.Data.Title != "Новый слайд" || single.Data.ButtonLink != "/products" || public().Length != 3 {
		t.Fatal("hide or rollback did not preserve the previous banner data")
	}

	legacyURL := "https://example.invalid/sale-50%off"
	readOrderHistory(t, bannerRawRequest(t, handler, http.MethodPatch, id,
		`{"buttonLink":"`+legacyURL+`"}`, moderator, "fixture-csrf"), &single)
	readOrderHistory(t, bannerRawRequest(t, handler, http.MethodPatch, id,
		`{"isActive":true}`, moderator, "fixture-csrf"), &single)
	if single.Data.ButtonLink != legacyURL || !single.Data.IsActive {
		t.Fatal("an existing Rust link was rejected or rewritten when updating the banner")
	}

	var removed map[string]string
	readOrderHistory(t, newCartRequest(t, handler, http.MethodDelete, id, nil, admin), &removed)
	if removed["status"] != "success" || len(removed) != 1 {
		t.Fatal("unexpected delete response")
	}
	for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodDelete} {
		assertCartStatus(t, bannerRawRequest(t, handler, method, id, `{}`, admin, "fixture-csrf"), http.StatusNotFound)
	}
	for _, id := range []string{uuid.NewString(), "wrong-id"} {
		assertCartStatus(t, newCartRequest(t, handler, http.MethodGet, adminBannerPath+"/"+id, nil, moderator), http.StatusNotFound)
	}
}

func TestAdminBannerValidation(t *testing.T) {
	key := []byte("test-only")
	handler := newHandler(nil, nil, &accountAuth{key: key, bannerDB: nilCartDatabase{}}, false)
	admin := profileCookie(t, key, testAdminID, true, false, false)
	for _, tc := range []struct {
		name, body, message string
	}{
		{"image missing", `{}`, "Invalid banner JSON"},
		{"null title", `{"image":"assets/test.png","title":null}`, "Invalid banner JSON"},
		{"invalid order", `{"image":"assets/test.png","sortOrder":10001}`, "Порядок должен быть от 0 до 10000"},
		{"image path", `{"image":"assets/../test.png"}`, "Выберите загруженное изображение"},
		{"image outside store", `{"image":"https://example.invalid/test.png"}`, "Выберите загруженное изображение"},
		{"invisible button", `{"image":"assets/test.png","buttonText":" ","buttonLink":"/products"}`, "Укажите и текст, и ссылку кнопки"},
		{"unescaped space", `{"image":"assets/test.png","buttonText":"Перейти","buttonLink":"/two words"}`, "Некорректная ссылка"},
		{"external protocol-relative link", `{"image":"assets/test.png","buttonText":"Перейти","buttonLink":"//example.invalid"}`, "Допустим путь внутри сайта или ссылка http/https"},
		{"title too long", `{"image":"assets/test.png","title":"` + strings.Repeat("ё", 256) + `"}`, "Заголовок: максимум 255 символов"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := bannerRawRequest(t, handler, http.MethodPost, adminBannerPath, tc.body, admin, "fixture-csrf")
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), tc.message) {
				t.Fatalf("status = %d, body = %q", response.Code, response.Body)
			}
		})
	}
}

func bannerRawRequest(t *testing.T, handler http.Handler, method, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if csrf != "" {
		r.Header.Set("X-CSRF-Token", csrf)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestEditableHomeBanner(t *testing.T) {
	pool := testCartDatabase(t)
	heroID := "00000000-0000-4000-8000-000000000000"
	key := []byte("test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
	admin := profileCookie(t, key, testAdminID, true, false, false)

	var list listResponse[banner]
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, adminBannerPath, nil, admin), &list)
	if list.Length != 5 || list.Data[0].ID.String() != heroID || !list.Data[0].IsActive ||
		list.Data[0].Image != "assets/images/hero-still-life.jpg" {
		t.Fatalf("expected the default home banner before the existing admin records: %+v", list.Data)
	}

	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner", nil, nil), &list)
	if list.Length != 3 {
		t.Fatal("the legacy carousel would show the welcome banner twice")
	}
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner?home=true", nil, nil), &list)
	if list.Length != 4 || list.Data[0].ID.String() != heroID {
		t.Fatal("expected the welcome banner exactly once at its saved position")
	}

	path := adminBannerPath + "/" + heroID
	var detail struct {
		Data banner
	}
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, path, nil, admin), &detail)
	if detail.Data.ID.String() != heroID || detail.Data.Title != "Внимание к коже.\nЗабота о себе." {
		t.Fatal("default welcome banner could not be loaded for editing")
	}
	var stored int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM banner WHERE id = $1", heroID).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("loading the default changed stored banners: count=%d err=%v", stored, err)
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, path, `{"sortOrder":-1}`, admin, "fixture-csrf"), http.StatusBadRequest)
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM banner WHERE id = $1", heroID).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("invalid first edit changed stored banners: count=%d err=%v", stored, err)
	}

	edit := `{"title":"Внимание к коже.\nНовый акцент.","subtitle":"Новый текст","image":"/images/new.jpg","buttonText":"К товарам","buttonLink":"/products?new=true","sortOrder":100,"isActive":false}`
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, path, edit, admin, "fixture-csrf"), http.StatusOK)
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner?home=true", nil, nil), &list)
	if list.Length != 3 {
		t.Fatal("hidden welcome banner leaked into the public feed")
	}
	assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, path, `{"isActive":true}`, admin, "fixture-csrf"), http.StatusOK)
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner?home=true", nil, nil), &list)
	if list.Length != 4 {
		t.Fatal("republished welcome banner did not return exactly once")
	}
	updated := list.Data[len(list.Data)-1]
	if updated.ID.String() != heroID || updated.Title != "Внимание к коже.\nНовый акцент." || updated.Subtitle != "Новый текст" ||
		updated.Image != "/images/new.jpg" || updated.ButtonText != "К товарам" || updated.ButtonLink != "/products?new=true" {
		t.Fatalf("welcome banner edits were lost: %+v", updated)
	}
	assertCartStatus(t, newCartRequest(t, handler, http.MethodDelete, path, nil, admin), http.StatusConflict)
}

func TestBannerTypographyRoundTrip(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	const typography = `{"title":{"color":"#12aBcF","weight":700,"italic":false,"lineHeight":1.1},"subtitle":{"weight":600,"italic":true,"lineHeight":1.8},"button":{"color":"#ffffff","weight":400}}`
	var want any
	if err := json.Unmarshal([]byte(typography), &want); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Data struct {
			ID         string
			Typography any
		}
	}
	created := bannerRawRequest(t, handler, http.MethodPost, adminBannerPath, `{"image":"assets/test.png","isActive":true,"typography":`+typography+`}`, moderator, "fixture-csrf")
	readOrderHistory(t, created, &response)
	if !reflect.DeepEqual(response.Data.Typography, want) {
		t.Fatalf("create did not return the saved typography: %s", created.Body)
	}

	path := adminBannerPath + "/" + response.Data.ID
	edited := bannerRawRequest(t, handler, http.MethodPatch, path, `{"title":"Updated title"}`, moderator, "fixture-csrf")
	response.Data.Typography = nil
	readOrderHistory(t, edited, &response)
	if !reflect.DeepEqual(response.Data.Typography, want) {
		t.Fatalf("legacy edit discarded the saved typography: %s", edited.Body)
	}

	var public listResponse[struct {
		ID         string
		Typography any
	}]
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner", nil, nil), &public)
	found := false
	for _, entry := range public.Data {
		if entry.ID == response.Data.ID {
			found = true
			if !reflect.DeepEqual(entry.Typography, want) {
				t.Fatalf("public typography = %v, want %v", entry.Typography, want)
			}
		} else if entry.Typography != nil {
			t.Fatalf("legacy banner %s acquired typography: %v", entry.ID, entry.Typography)
		}
	}
	if !found {
		t.Fatal("published banner missing from the public feed")
	}

	reset := bannerRawRequest(t, handler, http.MethodPatch, path, `{"typography":{}}`, moderator, "fixture-csrf")
	assertCartStatus(t, reset, http.StatusOK)
	detail := newCartRequest(t, handler, http.MethodGet, path, nil, moderator)
	assertCartStatus(t, detail, http.StatusOK)
	if strings.Contains(detail.Body.String(), "typography") {
		t.Fatalf("reset typography should use the legacy defaults: %s", detail.Body)
	}
}

func TestBannerRejectsInvalidTypography(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	for _, tc := range []struct {
		name, typography string
	}{
		{"null", `null`},
		{"array", `[]`},
		{"unknown part", `{"image":{"color":"#abcdef"}}`},
		{"null part", `{"title":null}`},
		{"font family", `{"title":{"fontFamily":"serif"}}`},
		{"font size", `{"subtitle":{"fontSize":12}}`},
		{"arbitrary CSS", `{"title":{"style":"color: red"}}`},
		{"color expression", `{"button":{"color":"var(--custom)"}}`},
		{"short color", `{"title":{"color":"#fff"}}`},
		{"unsupported weight", `{"title":{"weight":800}}`},
		{"string weight", `{"title":{"weight":"700"}}`},
		{"string italic", `{"subtitle":{"italic":"false"}}`},
		{"null italic", `{"title":{"italic":null}}`},
		{"small line height", `{"title":{"lineHeight":1.09}}`},
		{"large line height", `{"title":{"lineHeight":1.81}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"image":"assets/test.png","typography":` + tc.typography + `}`
			assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPost, adminBannerPath, body, moderator, "fixture-csrf"), http.StatusBadRequest)
			path := adminBannerPath + "/" + hiddenTestBanner
			assertCartStatus(t, bannerRawRequest(t, handler, http.MethodPatch, path, body, moderator, "fixture-csrf"), http.StatusBadRequest)
		})
	}
}

func TestAdminBannerOrder(t *testing.T) {
	pool := testCartDatabase(t)
	key := []byte("test-only")
	handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
	moderator := profileCookie(t, key, testModeratorID, false, true, false)
	reorder := func(ids []string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string][]string{"orderedIds": ids})
		if err != nil {
			t.Fatal(err)
		}
		return bannerRawRequest(t, handler, http.MethodPatch, adminBannerPath+"/order", string(body), moderator, "fixture-csrf")
	}
	order := []string{
		"00000000-0000-4000-8000-000000000304",
		hiddenTestBanner,
		"00000000-0000-4000-8000-000000000302",
		homeBannerID,
		"00000000-0000-4000-8000-000000000301",
	}
	duplicate := slices.Clone(order)
	duplicate[0] = hiddenTestBanner
	unknown := slices.Clone(order)
	unknown[0] = "00000000-0000-4000-8000-000000000399"
	missingWelcome := slices.Delete(slices.Clone(order), 3, 4)
	for _, ids := range [][]string{nil, {}, order[1:], missingWelcome, duplicate, unknown} {
		assertCartStatus(t, reorder(ids), http.StatusBadRequest)
	}
	var stored int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM banner WHERE id = $1", homeBannerID).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("invalid order created the welcome banner: count=%d err=%v", stored, err)
	}
	assertOrder := func(response *httptest.ResponseRecorder) {
		t.Helper()
		var got listResponse[banner]
		readOrderHistory(t, response, &got)
		if got.Status != "success" || got.Length != len(order) || len(got.Data) != len(order) {
			t.Fatalf("order returned the wrong list: %s", response.Body)
		}
		for position, id := range order {
			if got.Data[position].ID.String() != id || got.Data[position].SortOrder != int32(position) {
				t.Fatalf("position %d = %+v, want %s", position, got.Data[position], id)
			}
		}
		if got.Data[1].IsActive || !got.Data[3].IsActive {
			t.Fatal("reordering changed banner visibility")
		}
	}
	assertOrder(reorder(order))
	assertOrder(newCartRequest(t, handler, http.MethodGet, adminBannerPath, nil, moderator))

	var feed listResponse[banner]
	readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, "/api/banner?home=true", nil, nil), &feed)
	if feed.Length != 4 || feed.Data[0].ID.String() != order[0] || feed.Data[2].ID.String() != homeBannerID {
		t.Fatalf("public banner order or visibility changed unexpectedly: %+v", feed.Data)
	}
}

func TestAdminBannerOrderRejectsConcurrentMembershipChange(t *testing.T) {
	for _, tc := range []struct {
		name, mutation string
	}{
		{"create", `INSERT INTO banner (title, subtitle, image, button_text, button_link, sort_order, is_active)
			VALUES ('New banner', '', 'assets/test.png', '', '', 1, false)`},
		{"delete", "DELETE FROM banner WHERE id = '" + hiddenTestBanner + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testCartDatabase(t)
			key := []byte("test-only")
			handler := newHandler(pool, nil, &accountAuth{db: pool, bannerDB: pool, key: key}, false)
			moderator := profileCookie(t, key, testModeratorID, false, true, false)
			var original listResponse[banner]
			readOrderHistory(t, newCartRequest(t, handler, http.MethodGet, adminBannerPath, nil, moderator), &original)
			ids := make([]string, len(original.Data))
			for i, entry := range original.Data {
				ids[len(ids)-1-i] = entry.ID.String()
			}
			body, err := json.Marshal(map[string][]string{"orderedIds": ids})
			if err != nil {
				t.Fatal(err)
			}

			tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadWrite})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(t.Context(), tc.mutation); err != nil {
				t.Fatal(err)
			}
			responses := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				responses <- bannerRawRequest(t, handler, http.MethodPatch, adminBannerPath+"/order", string(body), moderator, "fixture-csrf")
			}()
			wait, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting bool
				err := tx.QueryRow(wait, "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation = 'banner'::regclass AND NOT granted)").Scan(&waiting)
				if err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				select {
				case response := <-responses:
					t.Fatalf("reorder finished before the concurrent %s committed: %d %s", tc.name, response.Code, response.Body)
				case <-wait.Done():
					t.Fatalf("reorder did not wait for the concurrent %s", tc.name)
				case <-tick.C:
				}
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertCartStatus(t, <-responses, http.StatusBadRequest)
		})
	}
}
