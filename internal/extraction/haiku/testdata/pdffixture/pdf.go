// Package pdffixture builds small synthetic PDFs for tests and the authorized
// one-call contract smoke. It is not a PDF reader, renderer, or runtime parser.
package pdffixture

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
)

// Text has two pages with synthetic receipt text only.
func Text() []byte { return makePDF(false) }

// Scanned has two image-only pages, representing synthetic scanned marks.
func Scanned() []byte { return makePDF(true) }

func makePDF(scanned bool) []byte {
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] /Resources 5 0 R /Contents 6 0 R >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 400] /Resources 5 0 R /Contents 7 0 R >>",
	}
	stream := func(b []byte) string { return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(b), b) }
	if scanned {
		objects = append(objects, "<< /XObject << /Scan 8 0 R >> >>")
		for i := 0; i < 2; i++ {
			objects = append(objects, stream([]byte("q 240 0 0 240 30 100 cm /Scan Do Q")))
		}
		img := image.NewGray(image.Rect(0, 0, 100, 100))
		for y := 0; y < 100; y++ {
			for x := 0; x < 100; x++ {
				v := uint8(255)
				if y > 10 && y < 85 && y%12 < 3 && x > 8 && x < 80 {
					v = 0
				}
				img.SetGray(x, y, color.Gray{Y: v})
			}
		}
		var jpg bytes.Buffer
		_ = jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 80})
		objects = append(objects, fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 100 /Height 100 /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n%s\nendstream", jpg.Len(), jpg.Bytes()))
	} else {
		objects = append(objects, "<< /Font << /F1 8 0 R >> >>")
		objects = append(objects, stream([]byte("BT /F1 14 Tf 20 360 Td (Synthetic Shop) Tj 0 -25 Td (2026-11-03) Tj 0 -25 Td (Apples 1 x 2.00 = 2.00 EUR) Tj ET")))
		objects = append(objects, stream([]byte("BT /F1 14 Tf 20 360 Td (Synthetic Shop - continued) Tj 0 -25 Td (Bread 1 x 3.00 = 3.00 EUR) Tj 0 -25 Td (Total 5.00 EUR) Tj ET")))
		objects = append(objects, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := []int{0}
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, off := range offsets[1:] {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xref)
	return b.Bytes()
}
