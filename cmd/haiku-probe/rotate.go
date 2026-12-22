package main

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"

	"github.com/korjavin/chekky/internal/extraction/haiku"
)

// rotateJPEG turns the pixels clockwise by degrees with the standard library
// only. 0 returns the original bytes untouched: no decode, no re-encode. The
// re-encoded copy carries no EXIF.
func rotateJPEG(b []byte, degrees int) ([]byte, error) {
	if degrees == 0 {
		return b, nil
	}
	if degrees != 90 && degrees != 180 && degrees != 270 {
		return nil, errors.New("rotate_angle")
	}
	src, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, errors.New("rotate_decode")
	}
	r := src.Bounds()
	w, h := r.Dx(), r.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, h, w))
	if degrees == 180 {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := src.At(r.Min.X+x, r.Min.Y+y)
			switch degrees {
			case 90:
				dst.Set(h-1-y, x, c)
			case 180:
				dst.Set(w-1-x, h-1-y, c)
			case 270:
				dst.Set(y, w-1-x, c)
			}
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 95}); err != nil {
		return nil, errors.New("rotate_encode")
	}
	return out.Bytes(), nil
}

// A turned copy is never the original: it gets its own preprocessor version so
// ExtractReceipt attaches no original-as-is evidence and persistence rejects it.
func preprocessorFor(degrees int) string {
	if degrees == 0 {
		return haiku.OriginalPreprocessorVersion
	}
	return fmt.Sprintf("probe-rotate-%d-v1", degrees)
}
