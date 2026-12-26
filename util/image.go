package util

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"golang.org/x/image/webp"
)

// A few bytes can claim an image of gigabytes. 40 megapixels is above what
// most phone photos have. A decoded image of that size and its opaque copy take
// 320 MB together, a 16 bit one 480 MB.
const maxPixels = 40_000_000

// ImageToJpeg returns a JPEG of a JPEG, PNG or WebP image of at most 40
// megapixels. A JPEG is returned as it is; transparency becomes white.
func ImageToJpeg(ctx context.Context, imageBytes []byte) ([]byte, error) {
	var config func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	switch contentType := http.DetectContentType(imageBytes); contentType {
	case "image/jpeg":
		config = jpeg.DecodeConfig
	case "image/png":
		config, decode = png.DecodeConfig, png.Decode
	case "image/webp":
		config, decode = webp.DecodeConfig, webp.Decode
	default:
		return nil, fmt.Errorf("unable to convert %q to jpeg", contentType)
	}

	// The size comes from the header, before any pixel is allocated.
	header, err := config(bytes.NewReader(imageBytes))
	if err != nil {
		return nil, err
	}
	if uint64(header.Width)*uint64(header.Height) > maxPixels {
		return nil, fmt.Errorf("%dx%d image is over %d megapixels", header.Width, header.Height, maxPixels/1_000_000)
	}
	if decode == nil {
		return imageBytes, nil
	}

	img, err := decode(bytes.NewReader(imageBytes))
	if err != nil {
		return nil, err
	}
	// JPEG has no transparency and would show it black.
	flat := image.NewRGBA(img.Bounds())
	draw.Draw(flat, flat.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), img, img.Bounds().Min, draw.Over)

	buf := new(bytes.Buffer)
	if err := jpeg.Encode(buf, flat, nil); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
