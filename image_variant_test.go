package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"golang.org/x/image/webp"
)

func TestStorefrontImageVariants(t *testing.T) {
	original := image.NewNRGBA(image.Rect(0, 0, 800, 400))
	original.SetNRGBA(400, 200, color.NRGBA{R: 180, G: 100, B: 90, A: 255})
	var input bytes.Buffer
	if err := png.Encode(&input, original); err != nil {
		t.Fatal(err)
	}
	const originalPath = "/fixture-bucket/product.png"
	const resizedPath = "/fixture-bucket/renditions-v1/480/product.png.webp"
	var mu sync.Mutex
	var cached []byte
	var reads, writes int
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Query().Has("location"):
			_, _ = io.WriteString(w, "<LocationConstraint>us-east-1</LocationConstraint>")
		case r.Method == http.MethodPut && r.URL.Path == resizedPath:
			writes++
			var err error
			cached, err = io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			w.Header().Set("ETag", `"variant"`)
		case r.Method == http.MethodGet && r.URL.Path == originalPath:
			reads++
			w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
			w.Header().Set("ETag", `"original"`)
			_, _ = w.Write(input.Bytes())
		case r.Method == http.MethodGet && r.URL.Path == resizedPath && len(cached) > 0:
			w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
			w.Header().Set("ETag", `"variant"`)
			_, _ = w.Write(cached)
		default:
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		}
	}))
	defer s3.Close()
	store, err := newImageStore(s3.URL, "fixture-access", "fixture-secret", "fixture-bucket")
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(nil, store, nil, false)
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/images/renditions-v1/480/product.png.webp", http.StatusOK},
		{"/api/images/renditions-v1/480/product.png.webp", http.StatusOK},
		{"/api/images/renditions-v1/481/product.png.webp", http.StatusBadRequest},
		{"/api/images/renditions-v1/480/missing.png.webp", http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if response.Code != tc.want {
			t.Errorf("%s returned %d, want %d", tc.path, response.Code, tc.want)
			continue
		}
		if tc.want != http.StatusOK {
			continue
		}
		config, err := webp.DecodeConfig(bytes.NewReader(response.Body.Bytes()))
		if err != nil || config.Width != 480 || config.Height != 240 || response.Header().Get("Content-Type") != "image/webp" {
			t.Errorf("invalid responsive WebP: %v, %v", config, err)
		}
		decoded, err := webp.Decode(bytes.NewReader(response.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, alpha := decoded.At(0, 0).RGBA(); alpha != 0 {
			t.Error("transparent background was lost")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if reads != 1 || writes != 1 {
		t.Errorf("cache did not reuse the rendition: original reads=%d, variant writes=%d", reads, writes)
	}
}

func TestImageRenditionLimitsEachSourceDimension(t *testing.T) {
	var input bytes.Buffer
	if err := png.Encode(&input, image.NewNRGBA(image.Rect(0, 0, 2, maxRenditionAxis+1))); err != nil {
		t.Fatal(err)
	}
	if _, err := encodeRendition(input.Bytes(), 480); !errors.Is(err, errUnsupportedRendition) {
		t.Fatalf("oversized axis should use the original: %v", err)
	}
}
