package main

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"
)

// Quadrants of a 32x16 synthetic image: top-left red, top-right green,
// bottom-left blue, bottom-right white. Turning clockwise moves each corner.
func TestRotateJPEGClockwise(t *testing.T) {
	red, green, blue, white := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 255, 0, 255}, color.RGBA{0, 0, 255, 255}, color.RGBA{255, 255, 255, 255}
	src := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			c := map[[2]bool]color.RGBA{{false, false}: red, {true, false}: green, {false, true}: blue, {true, true}: white}[[2]bool{x >= 16, y >= 8}]
			src.Set(x, y, c)
		}
	}
	var in bytes.Buffer
	if err := jpeg.Encode(&in, src, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	nearest := func(c color.Color) color.RGBA {
		r, g, b, _ := c.RGBA()
		best, dist := red, int64(-1)
		for _, p := range []color.RGBA{red, green, blue, white} {
			d := sq(int64(r>>8)-int64(p.R)) + sq(int64(g>>8)-int64(p.G)) + sq(int64(b>>8)-int64(p.B))
			if dist < 0 || d < dist {
				best, dist = p, d
			}
		}
		return best
	}
	for _, tc := range []struct {
		degrees, w, h                        int
		topLeft, topRight, botLeft, botRight color.RGBA
	}{
		{90, 16, 32, blue, red, white, green},
		{180, 32, 16, white, blue, green, red},
		{270, 16, 32, green, white, red, blue},
	} {
		out, err := rotateJPEG(in.Bytes(), tc.degrees)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		b := img.Bounds()
		if b.Dx() != tc.w || b.Dy() != tc.h {
			t.Fatalf("%d: got %dx%d", tc.degrees, b.Dx(), b.Dy())
		}
		for _, corner := range []struct {
			x, y int
			want color.RGBA
		}{{2, 2, tc.topLeft}, {tc.w - 3, 2, tc.topRight}, {2, tc.h - 3, tc.botLeft}, {tc.w - 3, tc.h - 3, tc.botRight}} {
			if got := nearest(img.At(corner.x, corner.y)); got != corner.want {
				t.Fatalf("%d: corner (%d,%d) = %v, want %v", tc.degrees, corner.x, corner.y, got, corner.want)
			}
		}
	}
	// 0 sends the original bytes as-is: not even decoded.
	notJPEG := []byte("synthetic bytes, not a JPEG")
	if out, err := rotateJPEG(notJPEG, 0); err != nil || &out[0] != &notJPEG[0] || len(out) != len(notJPEG) {
		t.Fatal("rotate 0 changed or decoded the input")
	}
	if _, err := rotateJPEG(in.Bytes(), 45); err == nil {
		t.Fatal("accepted a non-right angle")
	}
	if preprocessorFor(0) != "original-as-is-v1" || preprocessorFor(90) != "probe-rotate-90-v1" {
		t.Fatal("turned bytes must not claim original-as-is-v1")
	}
}

func sq(v int64) int64 { return v * v }

func TestSummarizeAgainstUpright(t *testing.T) {
	a, b := "A", "B"
	control := []docResult{{Index: 1, Useful: true, Matched: 3}, {Index: 2, Useful: true, Matched: 2}, {Index: 3, Useful: true, Matched: 1}}
	control[0].Headers.Merchant, control[0].Headers.Total = &a, &a
	docs := []docResult{{Index: 1, Useful: true, Matched: 3}, {Index: 2, Useful: true, Matched: 1}, {Index: 3, Useful: false}}
	docs[0].Headers.Merchant, docs[0].Headers.Total = &a, &b
	docs[1].Headers.Merchant = &a // a value where upright read none is not equal
	v := summarize(docs, control)
	if v.Empty != 1 || v.AtLeastUpright != 1 || v.Worse != 1 || v.Documents[0].Class != "at_least_upright" || v.Documents[1].Class != "worse" || v.Documents[2].Class != "empty" {
		t.Fatalf("bad classes: %+v", v)
	}
	if !v.Documents[0].MerchantEqual || !v.Documents[0].DateEqual || v.Documents[0].TotalEqual || v.Documents[1].MerchantEqual {
		t.Fatalf("bad header equality: %+v", v.Documents[0])
	}
}

func TestRunOptionsRefusedBeforeAnyIO(t *testing.T) {
	for _, o := range []options{{mode: "other"}, {mode: "items", rotate: 90}, {mode: "items", hint: true}, {mode: "receipt", rotate: 45, control: "x"}, {mode: "receipt", rotate: 90}, {mode: "receipt", hint: true}, {mode: "receipt", control: "x"}} {
		if err := run("missing", "missing", time.Minute, o); err == nil || strings.HasPrefix(err.Error(), "executable_") || strings.HasPrefix(err.Error(), "checkout_provenance_") {
			t.Fatalf("%+v not refused first: %v", o, err)
		}
	}
}
