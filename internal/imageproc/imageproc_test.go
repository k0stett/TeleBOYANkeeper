package imageproc

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

var testLimits = Limits{MaxBytes: 4 << 20, MaxPixels: 4_000_000}

func TestProcessDimensionsPaddingAlphaAndLosslessPNG(t *testing.T) {
	source := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 80; x++ {
			switch {
			case x < 20:
				source.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			case x < 60:
				source.SetNRGBA(x, y, color.NRGBA{G: 160, A: 128})
			default:
				source.SetNRGBA(x, y, color.NRGBA{})
			}
		}
	}

	processed, err := ProcessBytes(mustPNG(t, source), testLimits)
	if err != nil {
		t.Fatalf("ProcessBytes() error = %v", err)
	}
	if got := processed.Image.Bounds(); got != image.Rect(0, 0, NormalizedSize, NormalizedSize) {
		t.Fatalf("normalized bounds = %v", got)
	}
	if len(processed.Feature.PixelHash) != sha256HexLength || strings.ToLower(processed.Feature.PixelHash) != processed.Feature.PixelHash {
		t.Fatalf("PixelHash is not lowercase SHA-256 hex: %q", processed.Feature.PixelHash)
	}

	for y := 0; y < NormalizedSize; y++ {
		for x := 0; x < NormalizedSize; x++ {
			if alpha := processed.Image.NRGBAAt(x, y).A; alpha != 255 {
				t.Fatalf("alpha at (%d,%d) = %d, want 255", x, y, alpha)
			}
		}
	}
	if got := processed.Image.NRGBAAt(64, 0); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("top padding = %v, want opaque white", got)
	}
	if got := processed.Image.NRGBAAt(0, 31); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("last top-padding row = %v, want opaque white", got)
	}
	if got := processed.Image.NRGBAAt(0, 32); got.R < 240 || got.G > 15 || got.B > 15 {
		t.Errorf("first fitted-image row = %v, want red content", got)
	}
	if got := processed.Image.NRGBAAt(0, 96); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("first bottom-padding row = %v, want opaque white", got)
	}
	if got := processed.Image.NRGBAAt(112, 64); got != (color.NRGBA{255, 255, 255, 255}) {
		t.Errorf("transparent source did not composite over white: %v", got)
	}

	decoded, format, err := image.Decode(bytes.NewReader(processed.PNG))
	if err != nil {
		t.Fatalf("decode stored PNG: %v", err)
	}
	if format != "png" || decoded.Bounds() != processed.Image.Bounds() {
		t.Fatalf("stored image: format=%q bounds=%v", format, decoded.Bounds())
	}
	assertSamePixels(t, processed.Image, decoded)
}

const sha256HexLength = 64

func TestFeaturesAndPNGAreDeterministic(t *testing.T) {
	encoded := mustPNG(t, detailedImage(213, 137, false))
	first, err := ProcessBytes(encoded, testLimits)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Process(bytes.NewReader(encoded), testLimits)
	if err != nil {
		t.Fatal(err)
	}

	if first.Feature != second.Feature {
		t.Fatalf("features differ: %+v versus %+v", first.Feature, second.Feature)
	}
	wantFeature := Feature{
		PixelHash: "06d9ceccb54421f5e01a4b20572e897622824af08a789bf8c2e673916b0c5ced",
		PHash:     0x0fd08f5b51adb027,
		DHash:     0x00ce3118c6639800,
	}
	if first.Feature != wantFeature {
		t.Fatalf("feature golden changed without FeatureVersion bump: got %+v, want %+v", first.Feature, wantFeature)
	}
	if !bytes.Equal(first.PNG, second.PNG) {
		t.Fatal("lossless PNG output is not deterministic")
	}
	if first.Feature.PixelHash == strings.Repeat("0", sha256HexLength) {
		t.Fatal("unexpected zero pixel hash")
	}
}

func TestHamming(t *testing.T) {
	tests := []struct {
		a, b uint64
		want int
	}{
		{0, 0, 0},
		{0, ^uint64(0), 64},
		{0b1010, 0b0011, 2},
		{0xaaaaaaaaaaaaaaaa, 0x5555555555555555, 64},
	}
	for _, test := range tests {
		if got := Hamming(test.a, test.b); got != test.want {
			t.Errorf("Hamming(%#x, %#x) = %d, want %d", test.a, test.b, got, test.want)
		}
	}
}

func TestStructuralSimilarityRecompressionAndDifferentImage(t *testing.T) {
	original, err := ProcessBytes(mustPNG(t, detailedImage(256, 192, false)), testLimits)
	if err != nil {
		t.Fatal(err)
	}

	var jpegBuffer bytes.Buffer
	if err := jpeg.Encode(&jpegBuffer, original.Image, &jpeg.Options{Quality: 62}); err != nil {
		t.Fatal(err)
	}
	recompressed, err := ProcessBytes(jpegBuffer.Bytes(), testLimits)
	if err != nil {
		t.Fatal(err)
	}
	different, err := ProcessBytes(mustPNG(t, detailedImage(256, 192, true)), testLimits)
	if err != nil {
		t.Fatal(err)
	}

	sameScore, err := CompareStructural(original.Image, original.Image)
	if err != nil {
		t.Fatal(err)
	}
	if sameScore.Mean != 1 || sameScore.P10 != 1 || sameScore.Minimum != 1 || sameScore.Score() != 1 {
		t.Fatalf("self similarity = %+v (score %.6f), want exactly 1", sameScore, sameScore.Score())
	}
	recompressedScore, err := CompareStructural(original.Image, recompressed.Image)
	if err != nil {
		t.Fatal(err)
	}
	differentScore, err := CompareStructural(original.Image, different.Image)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("similarity: recompressed=%+v score=%.4f different=%+v score=%.4f", recompressedScore, recompressedScore.Score(), differentScore, differentScore.Score())
	if recompressedScore.Score() < 0.80 {
		t.Errorf("recompressed similarity too low: %+v (score %.4f)", recompressedScore, recompressedScore.Score())
	}
	if differentScore.Score() >= recompressedScore.Score()-0.15 {
		t.Errorf("different image not separated: recompressed=%.4f different=%.4f", recompressedScore.Score(), differentScore.Score())
	}

	matched, score, err := ConfirmSimilar(original.Image, recompressed.Image, 0.80)
	if err != nil || !matched || score != recompressedScore {
		t.Errorf("ConfirmSimilar() = %v, %+v, %v", matched, score, err)
	}
	if Hamming(original.Feature.PHash, recompressed.Feature.PHash) > 12 {
		t.Errorf("recompressed pHash distance too large: %d", Hamming(original.Feature.PHash, recompressed.Feature.PHash))
	}
}

func TestPixelLimitCheckedBeforeDecode(t *testing.T) {
	encoded := mustPNG(t, image.NewNRGBA(image.Rect(0, 0, 20, 20)))
	_, err := ProcessBytes(encoded, Limits{MaxBytes: int64(len(encoded)), MaxPixels: 399})
	if !errors.Is(err, ErrTooManyPixels) {
		t.Fatalf("ProcessBytes() error = %v, want ErrTooManyPixels", err)
	}
	_, err = Process(bytes.NewReader(encoded), Limits{MaxBytes: int64(len(encoded)) - 1, MaxPixels: 400})
	if !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("Process() error = %v, want ErrInputTooLarge", err)
	}

	// A PNG containing only the complete IHDR is sufficient for DecodeConfig
	// but cannot be decoded. The pixel-limit error proves Decode was not called.
	truncatedAfterIHDR := encoded[:33]
	_, err = ProcessBytes(truncatedAfterIHDR, Limits{MaxBytes: int64(len(truncatedAfterIHDR)), MaxPixels: 399})
	if !errors.Is(err, ErrTooManyPixels) {
		t.Fatalf("truncated ProcessBytes() error = %v, want DecodeConfig pixel-limit error", err)
	}
}

func TestSupportedFormats(t *testing.T) {
	source := detailedImage(32, 24, false)
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, source, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}

	paletted := image.NewPaletted(source.Bounds(), []color.Color{color.White, color.Black})
	for y := 0; y < paletted.Bounds().Dy(); y++ {
		for x := 0; x < paletted.Bounds().Dx(); x++ {
			paletted.SetColorIndex(x, y, uint8((x/4+y/4)%2))
		}
	}
	var gifData bytes.Buffer
	if err := gif.Encode(&gifData, paletted, nil); err != nil {
		t.Fatal(err)
	}

	webpData, err := base64.StdEncoding.DecodeString(tinyWebPBase64)
	if err != nil {
		t.Fatal(err)
	}
	formats := map[string][]byte{
		"png":  mustPNG(t, source),
		"jpeg": jpegData.Bytes(),
		"webp": webpData,
	}
	for name, encoded := range formats {
		t.Run(name, func(t *testing.T) {
			got, err := ProcessBytes(encoded, testLimits)
			if err != nil {
				t.Fatalf("ProcessBytes(%s): %v", name, err)
			}
			if got.Image.Bounds() != image.Rect(0, 0, NormalizedSize, NormalizedSize) {
				t.Fatalf("bounds = %v", got.Image.Bounds())
			}
		})
	}
	if _, err := ProcessBytes(gifData.Bytes(), testLimits); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("ProcessBytes(gif) error = %v, want ErrUnsupportedFormat", err)
	}
}

func TestEXIFOrientationParserAndTransforms(t *testing.T) {
	for orientation := 1; orientation <= 8; orientation++ {
		jpegWithEXIF := appendEXIFOrientation([]byte{0xff, 0xd8, 0xff, 0xd9}, orientation)
		if got := jpegEXIFOrientation(jpegWithEXIF); got != orientation {
			t.Errorf("jpegEXIFOrientation(%d) = %d", orientation, got)
		}
	}
	if got := jpegEXIFOrientation([]byte("not a jpeg")); got != 1 {
		t.Errorf("malformed JPEG orientation = %d, want 1", got)
	}
	if got, ok := tiffOrientation(bigEndianOrientationTIFF(8)); !ok || got != 8 {
		t.Errorf("big-endian TIFF orientation = %d, %v; want 8, true", got, ok)
	}

	source := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 3; x++ {
			source.SetNRGBA(x, y, color.NRGBA{R: uint8(1 + y*3 + x), A: 255})
		}
	}
	want := map[int][][]uint8{
		1: {{1, 2, 3}, {4, 5, 6}},
		2: {{3, 2, 1}, {6, 5, 4}},
		3: {{6, 5, 4}, {3, 2, 1}},
		4: {{4, 5, 6}, {1, 2, 3}},
		5: {{1, 4}, {2, 5}, {3, 6}},
		6: {{4, 1}, {5, 2}, {6, 3}},
		7: {{6, 3}, {5, 2}, {4, 1}},
		8: {{3, 6}, {2, 5}, {1, 4}},
	}
	for orientation, matrix := range want {
		t.Run(string(rune('0'+orientation)), func(t *testing.T) {
			got := applyOrientation(source, orientation)
			if got.Bounds().Dx() != len(matrix[0]) || got.Bounds().Dy() != len(matrix) {
				t.Fatalf("bounds = %v", got.Bounds())
			}
			for y, row := range matrix {
				for x, value := range row {
					if actual := got.NRGBAAt(x, y).R; actual != value {
						t.Errorf("pixel (%d,%d) = %d, want %d", x, y, actual, value)
					}
				}
			}
		})
	}
}

func TestEXIFOrientationAppliedByProcess(t *testing.T) {
	source := detailedImage(90, 45, false)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, source, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	rawJPEG := encoded.Bytes()
	withEXIF := appendEXIFOrientation(rawJPEG, 6)
	processed, err := ProcessBytes(withEXIF, testLimits)
	if err != nil {
		t.Fatal(err)
	}

	decoded, err := jpeg.Decode(bytes.NewReader(rawJPEG))
	if err != nil {
		t.Fatal(err)
	}
	want := aspectFit(applyOrientation(compositeOnWhite(decoded), 6), NormalizedSize)
	wantFeature, err := ComputeFeature(want)
	if err != nil {
		t.Fatal(err)
	}
	if processed.Feature.PixelHash != wantFeature.PixelHash {
		t.Fatal("Process did not apply JPEG EXIF orientation")
	}
}

func TestCompareStructuralRejectsDimensionMismatch(t *testing.T) {
	_, err := CompareStructural(image.NewNRGBA(image.Rect(0, 0, 8, 8)), image.NewNRGBA(image.Rect(0, 0, 9, 8)))
	if !errors.Is(err, ErrDimensionMismatch) {
		t.Fatalf("error = %v, want ErrDimensionMismatch", err)
	}
	if _, _, err := ConfirmSimilar(image.NewNRGBA(image.Rect(0, 0, 8, 8)), image.NewNRGBA(image.Rect(0, 0, 8, 8)), 1.01); err == nil {
		t.Fatal("ConfirmSimilar accepted threshold > 1")
	}
}

func detailedImage(width, height int, alternate bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			var c color.NRGBA
			if alternate {
				c = color.NRGBA{
					R: uint8((x*7 + y*11 + 91) & 255),
					G: uint8((x*3 + y*17 + 37) & 255),
					B: uint8((x*19 + y*5 + 173) & 255),
					A: 255,
				}
			} else {
				c = color.NRGBA{
					R: uint8((x*5 + y*2) & 255),
					G: uint8((x*2 + y*7) & 255),
					B: uint8((x*3 + y*3) & 255),
					A: 255,
				}
				if (x/16+y/12)%2 == 0 {
					c.R, c.B = 255-c.R, 255-c.B
				}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func mustPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func appendEXIFOrientation(jpegData []byte, orientation int) []byte {
	tiff := []byte{
		'I', 'I', 42, 0,
		8, 0, 0, 0, // first IFD offset
		1, 0, // entry count
		0x12, 0x01, // orientation tag
		3, 0, // SHORT
		1, 0, 0, 0, // count
		byte(orientation), 0, 0, 0, // inline value
		0, 0, 0, 0, // next IFD
	}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := make([]byte, 4+len(payload))
	segment[0], segment[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(segment[2:4], uint16(len(payload)+2))
	copy(segment[4:], payload)
	result := make([]byte, 0, len(jpegData)+len(segment))
	result = append(result, jpegData[:2]...)
	result = append(result, segment...)
	result = append(result, jpegData[2:]...)
	return result
}

func bigEndianOrientationTIFF(orientation int) []byte {
	return []byte{
		'M', 'M', 0, 42,
		0, 0, 0, 8,
		0, 1,
		0x01, 0x12,
		0, 3,
		0, 0, 0, 1,
		0, byte(orientation), 0, 0,
		0, 0, 0, 0,
	}
}

func assertSamePixels(t *testing.T, a, b image.Image) {
	t.Helper()
	if a.Bounds().Dx() != b.Bounds().Dx() || a.Bounds().Dy() != b.Bounds().Dy() {
		t.Fatalf("bounds differ: %v and %v", a.Bounds(), b.Bounds())
	}
	for y := 0; y < a.Bounds().Dy(); y++ {
		for x := 0; x < a.Bounds().Dx(); x++ {
			ar, ag, ab, aa := a.At(a.Bounds().Min.X+x, a.Bounds().Min.Y+y).RGBA()
			br, bg, bb, ba := b.At(b.Bounds().Min.X+x, b.Bounds().Min.Y+y).RGBA()
			if ar != br || ag != bg || ab != bb || aa != ba {
				t.Fatalf("pixel (%d,%d) differs: %v and %v", x, y, a.At(x, y), b.At(x, y))
			}
		}
	}
}

// 442-byte lossless WebP from golang.org/x/image's BSD-licensed testdata.
const tinyWebPBase64 = "UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA=="
