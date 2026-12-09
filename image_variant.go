package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/disintegration/imaging"
	webpEncoder "github.com/gen2brain/webp"
	"github.com/minio/minio-go/v7"
	"golang.org/x/image/webp"
)

const (
	imageRenditionPrefix = "renditions-v1/"
	maxRenditionInput    = 8 << 20
	maxRenditionPixels   = 12_000_000
	maxRenditionAxis     = 8192
)

var renditionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}\.(?:jpe?g|png|webp)$`)

func (store *imageStore) serveRendition(w http.ResponseWriter, r *http.Request, suffix string) {
	sizeText, filename, ok := strings.Cut(suffix, "/")
	name, webpSuffix := strings.CutSuffix(filename, ".webp")
	size, err := strconv.Atoi(sizeText)
	if !ok || !webpSuffix || !renditionName.MatchString(name) || err != nil || sizeText != strconv.Itoa(size) ||
		(size != 48 && size != 480 && size != 960 && size != 1440) {
		writeImageError(w, http.StatusBadRequest, "Invalid image rendition")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	key := imageRenditionPrefix + suffix
	data, err := store.readRenditionObject(ctx, key)
	if err != nil {
		if minio.ToErrorResponse(err).Code != "NoSuchKey" {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		select {
		case store.renditionSlots <- struct{}{}:
			defer func() { <-store.renditionSlots }()
		case <-ctx.Done():
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		data, err = store.readRenditionObject(ctx, key)
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			data, err = store.createRendition(ctx, key, name, size)
		}
		if err != nil {
			switch {
			case errors.Is(err, errUnsupportedRendition):
				w.Header().Set("Cache-Control", "public, max-age=3600")
				w.WriteHeader(http.StatusNotFound)
			case minio.ToErrorResponse(err).Code == "NoSuchKey":
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
	}
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}

func (store *imageStore) readRenditionObject(ctx context.Context, key string) ([]byte, error) {
	object, info, _, err := store.client.GetObject(ctx, store.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer object.Close()
	if info.Size > maxRenditionInput {
		return nil, errUnsupportedRendition
	}
	return io.ReadAll(io.LimitReader(object, maxRenditionInput+1))
}

func (store *imageStore) createRendition(ctx context.Context, key, name string, size int) ([]byte, error) {
	original, err := store.readRenditionObject(ctx, name)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	data, err := encodeRendition(original, size)
	if err != nil {
		return nil, err
	}
	_, _ = store.client.PutObject(ctx, store.bucket, key, bytes.NewReader(data), int64(len(data)), "", "",
		minio.PutObjectOptions{ContentType: "image/webp", DisableContentSha256: true})
	return data, nil
}

var errUnsupportedRendition = errors.New("unsupported storefront image")

func encodeRendition(original []byte, size int) ([]byte, error) {
	if len(original) > maxRenditionInput {
		return nil, errUnsupportedRendition
	}
	reader := bytes.NewReader(original)
	contentType := http.DetectContentType(original)
	var config image.Config
	var err error
	switch contentType {
	case "image/jpeg", "image/png":
		config, _, err = image.DecodeConfig(reader)
	case "image/webp":
		// Keep the original when it has animation or orientation metadata.
		if len(original) > 20 && string(original[12:16]) == "VP8X" && original[20]&0x0a != 0 {
			return nil, errUnsupportedRendition
		}
		config, err = webp.DecodeConfig(reader)
	default:
		return nil, errUnsupportedRendition
	}
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > maxRenditionAxis || config.Height > maxRenditionAxis ||
		config.Width > maxRenditionPixels/config.Height {
		return nil, errUnsupportedRendition
	}
	reader.Reset(original)
	var decoded image.Image
	if contentType == "image/webp" {
		decoded, err = webp.Decode(reader)
	} else {
		decoded, err = imaging.Decode(reader, imaging.AutoOrientation(true))
	}
	if err != nil {
		return nil, errUnsupportedRendition
	}
	bounds := decoded.Bounds()
	height := max(1, (size*bounds.Dy()+bounds.Dx()/2)/bounds.Dx())
	if size > 2*bounds.Dx() || height > 4096 || size*height > 4_000_000 {
		return nil, errUnsupportedRendition
	}
	if bounds.Dx() != size {
		decoded = imaging.Resize(decoded, size, height, imaging.Linear)
	}
	quality := 78
	if size == 48 {
		quality = 42
	}
	var output bytes.Buffer
	if err := webpEncoder.Encode(&output, decoded, webpEncoder.Options{Quality: quality, Method: 2}); err != nil {
		return nil, errUnsupportedRendition
	}
	return output.Bytes(), nil
}
