// Package imageproc implements the canonical image-processing pipeline used by
// both the collector and the analyzer.
//
// An input is decoded under explicit byte and pixel limits, its JPEG EXIF
// orientation is applied, transparency is composited over white, and the image
// is aspect-fitted into an opaque 128x128 canvas. The normalized image is
// encoded as a lossless PNG and accompanied by exact and perceptual features.
package imageproc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	stddraw "image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"sort"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// NormalizedSize is the width and height of every canonical image.
	NormalizedSize = 128
	// FeatureVersion must be bumped whenever normalization or feature
	// extraction changes in an incompatible way.
	FeatureVersion = 1
)

var (
	ErrInvalidLimits     = errors.New("imageproc: invalid limits")
	ErrInputTooLarge     = errors.New("imageproc: encoded image exceeds byte limit")
	ErrTooManyPixels     = errors.New("imageproc: decoded image exceeds pixel limit")
	ErrUnsupportedFormat = errors.New("imageproc: unsupported image format")
	ErrInvalidDimensions = errors.New("imageproc: invalid image dimensions")
	ErrNotNormalized     = errors.New("imageproc: image is not 128x128")
	ErrDimensionMismatch = errors.New("imageproc: image dimensions do not match")
)

// Limits bounds work performed on untrusted images. Both fields are required
// and must be positive. MaxBytes applies to the encoded input; MaxPixels
// applies to width*height reported by DecodeConfig before Decode is called.
type Limits struct {
	MaxBytes  int64
	MaxPixels uint64
}

// Feature contains the stable lookup features of a normalized image.
// PixelHash is the lowercase hexadecimal SHA-256 of row-major RGB bytes.
type Feature struct {
	PixelHash string `json:"pixel_hash"`
	PHash     uint64 `json:"phash"`
	DHash     uint64 `json:"dhash"`
}

// Processed is the complete result normally persisted by the collector or
// used as a query by the analyzer. Image and PNG represent the same canonical
// opaque 128x128 pixels.
type Processed struct {
	Image   *image.NRGBA
	PNG     []byte
	Feature Feature
}

// Process reads and processes one untrusted JPEG, PNG, or WebP image.
func Process(r io.Reader, limits Limits) (*Processed, error) {
	data, err := readBounded(r, limits)
	if err != nil {
		return nil, err
	}
	return processBytes(data, limits.MaxPixels)
}

// ProcessBytes is Process for an encoded image already held in memory. The
// byte limit is still enforced.
func ProcessBytes(data []byte, limits Limits) (*Processed, error) {
	if err := validateLimits(limits); err != nil {
		return nil, err
	}
	if uint64(len(data)) > uint64(limits.MaxBytes) {
		return nil, fmt.Errorf("%w: got %d bytes, limit is %d", ErrInputTooLarge, len(data), limits.MaxBytes)
	}
	return processBytes(data, limits.MaxPixels)
}

// Normalize decodes an untrusted image and returns its canonical 128x128
// representation without encoding it again.
func Normalize(r io.Reader, limits Limits) (*image.NRGBA, error) {
	data, err := readBounded(r, limits)
	if err != nil {
		return nil, err
	}
	return normalizeBytes(data, limits.MaxPixels)
}

// NormalizeBytes is Normalize for an encoded image already held in memory.
func NormalizeBytes(data []byte, limits Limits) (*image.NRGBA, error) {
	if err := validateLimits(limits); err != nil {
		return nil, err
	}
	if uint64(len(data)) > uint64(limits.MaxBytes) {
		return nil, fmt.Errorf("%w: got %d bytes, limit is %d", ErrInputTooLarge, len(data), limits.MaxBytes)
	}
	return normalizeBytes(data, limits.MaxPixels)
}

func processBytes(data []byte, maxPixels uint64) (*Processed, error) {
	normalized, err := normalizeBytes(data, maxPixels)
	if err != nil {
		return nil, err
	}

	feature, err := ComputeFeature(normalized)
	if err != nil {
		return nil, err
	}
	encoded, err := EncodePNG(normalized)
	if err != nil {
		return nil, err
	}

	return &Processed{Image: normalized, PNG: encoded, Feature: feature}, nil
}

func validateLimits(limits Limits) error {
	// io.ReadAll and []byte are indexed by int. Reserving one extra byte lets
	// readBounded distinguish an exact-limit input from an oversized input.
	maxInt := uint64(^uint(0) >> 1)
	if limits.MaxBytes <= 0 || limits.MaxPixels == 0 || uint64(limits.MaxBytes) >= maxInt {
		return fmt.Errorf("%w: MaxBytes and MaxPixels must be positive and MaxBytes must be smaller than max int", ErrInvalidLimits)
	}
	return nil
}

func readBounded(r io.Reader, limits Limits) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("imageproc: nil reader")
	}
	if err := validateLimits(limits); err != nil {
		return nil, err
	}

	lr := &io.LimitedReader{R: r, N: limits.MaxBytes + 1}
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, fmt.Errorf("imageproc: read encoded image: %w", err)
	}
	if int64(len(data)) > limits.MaxBytes {
		return nil, fmt.Errorf("%w: limit is %d bytes", ErrInputTooLarge, limits.MaxBytes)
	}
	return data, nil
}

func normalizeBytes(data []byte, maxPixels uint64) (*image.NRGBA, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("imageproc: decode image config: %w", err)
	}
	if !supportedFormat(format) {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedFormat, format)
	}
	if err := checkDimensions(config.Width, config.Height, maxPixels); err != nil {
		return nil, err
	}

	decoded, decodedFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("imageproc: decode %s image: %w", format, err)
	}
	if decodedFormat != format || !supportedFormat(decodedFormat) {
		return nil, fmt.Errorf("%w: config=%q decode=%q", ErrUnsupportedFormat, format, decodedFormat)
	}
	bounds := decoded.Bounds()
	if err := checkDimensions(bounds.Dx(), bounds.Dy(), maxPixels); err != nil {
		return nil, err
	}

	orientation := 1
	if format == "jpeg" {
		orientation = jpegEXIFOrientation(data)
	}
	opaque := compositeOnWhite(decoded)
	oriented := applyOrientation(opaque, orientation)
	return aspectFit(oriented, NormalizedSize), nil
}

func supportedFormat(format string) bool {
	switch format {
	case "jpeg", "png", "webp":
		return true
	default:
		return false
	}
}

func checkDimensions(width, height int, maxPixels uint64) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("%w: %dx%d", ErrInvalidDimensions, width, height)
	}
	w, h := uint64(width), uint64(height)
	if w > maxPixels/h {
		return fmt.Errorf("%w: %dx%d is more than %d pixels", ErrTooManyPixels, width, height, maxPixels)
	}
	// Prevent stride and backing-slice overflow even if a nonsensically large
	// MaxPixels value was supplied.
	maxInt := uint64(^uint(0) >> 1)
	if w > maxInt/4 || h > maxInt/(w*4) {
		return fmt.Errorf("%w: %dx%d cannot be represented", ErrInvalidDimensions, width, height)
	}
	return nil
}

func compositeOnWhite(src image.Image) *image.NRGBA {
	b := src.Bounds()
	dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	stddraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, stddraw.Src)
	stddraw.Draw(dst, dst.Bounds(), src, b.Min, stddraw.Over)
	return dst
}

func aspectFit(src *image.NRGBA, size int) *image.NRGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	scaledW, scaledH := size, size
	if w > h {
		scaledH = roundedScale(h, size, w)
	} else if h > w {
		scaledW = roundedScale(w, size, h)
	}

	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	stddraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, stddraw.Src)
	x0 := (size - scaledW) / 2
	y0 := (size - scaledH) / 2
	xdraw.CatmullRom.Scale(dst, image.Rect(x0, y0, x0+scaledW, y0+scaledH), src, src.Bounds(), stddraw.Src, nil)
	return dst
}

func roundedScale(value, numerator, denominator int) int {
	n := (uint64(value)*uint64(numerator) + uint64(denominator)/2) / uint64(denominator)
	if n < 1 {
		return 1
	}
	if n > uint64(numerator) {
		return numerator
	}
	return int(n)
}

// EncodePNG losslessly encodes an image. BestSpeed intentionally trades disk
// space (which is cheap for this service) for lower collector CPU use.
func EncodePNG(img image.Image) ([]byte, error) {
	if img == nil {
		return nil, fmt.Errorf("imageproc: encode nil image")
	}
	var buf bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("imageproc: encode normalized PNG: %w", err)
	}
	return buf.Bytes(), nil
}

// ComputeFeature calculates exact, pHash, and dHash features. img must be the
// canonical 128x128 image returned by Normalize or Process.
func ComputeFeature(img image.Image) (Feature, error) {
	if img == nil {
		return Feature{}, fmt.Errorf("%w: nil image", ErrNotNormalized)
	}
	b := img.Bounds()
	if b.Dx() != NormalizedSize || b.Dy() != NormalizedSize {
		return Feature{}, fmt.Errorf("%w: got %dx%d", ErrNotNormalized, b.Dx(), b.Dy())
	}

	rgb := rgbBytes(img)
	pixelSum := sha256.Sum256(rgb)
	gray := grayImage(rgb, NormalizedSize, NormalizedSize)
	return Feature{
		PixelHash: hex.EncodeToString(pixelSum[:]),
		PHash:     perceptualHash(gray),
		DHash:     differenceHash(gray),
	}, nil
}

func rgbBytes(img image.Image) []byte {
	b := img.Bounds()
	width, height := b.Dx(), b.Dy()
	result := make([]byte, width*height*3)
	i := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl := opaqueRGB(img.At(x, y))
			result[i], result[i+1], result[i+2] = r, g, bl
			i += 3
		}
	}
	return result
}

func opaqueRGB(c color.Color) (uint8, uint8, uint8) {
	r, g, b, a := c.RGBA()
	// Color.RGBA returns alpha-premultiplied channels. Compositing over white
	// in 16-bit space avoids losing faint translucent colors.
	inv := uint32(0xffff - a)
	rr := min(uint32(r)+inv, uint32(0xffff))
	gg := min(uint32(g)+inv, uint32(0xffff))
	bb := min(uint32(b)+inv, uint32(0xffff))
	return uint8((rr + 128) / 257), uint8((gg + 128) / 257), uint8((bb + 128) / 257)
}

func grayImage(rgb []byte, width, height int) *image.Gray {
	gray := image.NewGray(image.Rect(0, 0, width, height))
	for p, i := 0, 0; p < width*height; p, i = p+1, i+3 {
		// Integer BT.601 luma is stable across Go versions and platforms.
		y := (299*uint32(rgb[i]) + 587*uint32(rgb[i+1]) + 114*uint32(rgb[i+2]) + 500) / 1000
		gray.Pix[p] = uint8(y)
	}
	return gray
}

var dctCosine = func() [8][32]float64 {
	var table [8][32]float64
	for frequency := 0; frequency < 8; frequency++ {
		for sample := 0; sample < 32; sample++ {
			table[frequency][sample] = math.Cos(math.Pi * float64((2*sample+1)*frequency) / 64)
		}
	}
	return table
}()

func perceptualHash(src *image.Gray) uint64 {
	small := image.NewGray(image.Rect(0, 0, 32, 32))
	xdraw.CatmullRom.Scale(small, small.Bounds(), src, src.Bounds(), stddraw.Src, nil)

	// A separable 32x32 DCT computes only the low-frequency 8x8 block.
	var rows [8][32]float64
	for u := 0; u < 8; u++ {
		for y := 0; y < 32; y++ {
			var sum float64
			row := small.Pix[y*small.Stride : y*small.Stride+32]
			for x, value := range row {
				sum += float64(value) * dctCosine[u][x]
			}
			rows[u][y] = sum
		}
	}

	var coefficients [64]float64
	const invSqrt32 = 0.1767766952966369 // sqrt(1/32)
	const sqrt2Over32 = 0.25             // sqrt(2/32)
	for v := 0; v < 8; v++ {
		alphaV := sqrt2Over32
		if v == 0 {
			alphaV = invSqrt32
		}
		for u := 0; u < 8; u++ {
			var sum float64
			for y := 0; y < 32; y++ {
				sum += rows[u][y] * dctCosine[v][y]
			}
			alphaU := sqrt2Over32
			if u == 0 {
				alphaU = invSqrt32
			}
			coefficients[v*8+u] = sum * alphaU * alphaV
		}
	}

	ordered := coefficients
	sort.Float64s(ordered[:])
	median := (ordered[31] + ordered[32]) / 2
	var hash uint64
	for bit, coefficient := range coefficients {
		if coefficient > median {
			hash |= uint64(1) << uint(bit)
		}
	}
	return hash
}

func differenceHash(src *image.Gray) uint64 {
	small := image.NewGray(image.Rect(0, 0, 9, 8))
	xdraw.CatmullRom.Scale(small, small.Bounds(), src, src.Bounds(), stddraw.Src, nil)

	var hash uint64
	for y := 0; y < 8; y++ {
		row := small.Pix[y*small.Stride : y*small.Stride+9]
		for x := 0; x < 8; x++ {
			if row[x] > row[x+1] {
				hash |= uint64(1) << uint(y*8+x)
			}
		}
	}
	return hash
}
