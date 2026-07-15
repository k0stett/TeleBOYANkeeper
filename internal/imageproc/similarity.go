package imageproc

import (
	"fmt"
	"image"
	"math"
	"math/bits"
	"sort"
)

const similarityBlockSize = 8

// Similarity summarizes local structural similarity. Values are in [0,1].
// P10 is the tenth percentile of block scores and makes localized changes
// (notably changed meme text) visible even when the global average stays high.
type Similarity struct {
	Mean    float64
	P10     float64
	Minimum float64
}

// Score combines overall fidelity with the lower tail of block fidelity. It
// is suitable for conservative confirmation after pHash/dHash candidate
// selection; callers should keep the threshold configurable.
func (s Similarity) Score() float64 {
	return clamp01(0.75*s.Mean + 0.25*s.P10)
}

// Hamming returns the Hamming distance between two 64-bit hashes.
func Hamming(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// CompareStructural computes block-wise RGB SSIM. Images may have arbitrary
// origins but must have the same non-zero dimensions. Canonical 128x128 images
// result in 256 independent 8x8 block scores.
func CompareStructural(a, b image.Image) (Similarity, error) {
	if a == nil || b == nil {
		return Similarity{}, fmt.Errorf("%w: nil image", ErrDimensionMismatch)
	}
	ab, bb := a.Bounds(), b.Bounds()
	width, height := ab.Dx(), ab.Dy()
	if width <= 0 || height <= 0 || width != bb.Dx() || height != bb.Dy() {
		return Similarity{}, fmt.Errorf("%w: %dx%d versus %dx%d", ErrDimensionMismatch, width, height, bb.Dx(), bb.Dy())
	}

	blockColumns := (width + similarityBlockSize - 1) / similarityBlockSize
	blockRows := (height + similarityBlockSize - 1) / similarityBlockSize
	scores := make([]float64, 0, blockColumns*blockRows)
	var total float64
	minimum := 1.0
	for y0 := 0; y0 < height; y0 += similarityBlockSize {
		y1 := min(y0+similarityBlockSize, height)
		for x0 := 0; x0 < width; x0 += similarityBlockSize {
			x1 := min(x0+similarityBlockSize, width)
			score := rgbBlockSSIM(a, b, ab.Min, bb.Min, x0, y0, x1, y1)
			scores = append(scores, score)
			total += score
			minimum = min(minimum, score)
		}
	}

	ordered := append([]float64(nil), scores...)
	sort.Float64s(ordered)
	p10Index := int(math.Floor(0.10 * float64(len(ordered)-1)))
	return Similarity{
		Mean:    clamp01(total / float64(len(scores))),
		P10:     ordered[p10Index],
		Minimum: minimum,
	}, nil
}

// ConfirmSimilar computes structural similarity and compares its combined
// score with a caller-selected threshold in [0,1].
func ConfirmSimilar(a, b image.Image, threshold float64) (bool, Similarity, error) {
	if math.IsNaN(threshold) || threshold < 0 || threshold > 1 {
		return false, Similarity{}, fmt.Errorf("imageproc: similarity threshold must be in [0,1]")
	}
	similarity, err := CompareStructural(a, b)
	if err != nil {
		return false, Similarity{}, err
	}
	return similarity.Score() >= threshold, similarity, nil
}

func rgbBlockSSIM(a, b image.Image, aOrigin, bOrigin image.Point, x0, y0, x1, y1 int) float64 {
	var sumA, sumB, squareA, squareB, cross [3]float64
	n := float64((x1 - x0) * (y1 - y0))
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			ar, ag, ab := opaqueRGB(a.At(aOrigin.X+x, aOrigin.Y+y))
			br, bg, bb := opaqueRGB(b.At(bOrigin.X+x, bOrigin.Y+y))
			av := [3]float64{float64(ar), float64(ag), float64(ab)}
			bv := [3]float64{float64(br), float64(bg), float64(bb)}
			for channel := 0; channel < 3; channel++ {
				sumA[channel] += av[channel]
				sumB[channel] += bv[channel]
				squareA[channel] += av[channel] * av[channel]
				squareB[channel] += bv[channel] * bv[channel]
				cross[channel] += av[channel] * bv[channel]
			}
		}
	}

	var score float64
	for channel := 0; channel < 3; channel++ {
		meanA := sumA[channel] / n
		meanB := sumB[channel] / n
		var varianceA, varianceB, covariance float64
		if n > 1 {
			varianceA = (squareA[channel] - sumA[channel]*sumA[channel]/n) / (n - 1)
			varianceB = (squareB[channel] - sumB[channel]*sumB[channel]/n) / (n - 1)
			covariance = (cross[channel] - sumA[channel]*sumB[channel]/n) / (n - 1)
			// Rounding may create tiny negative variances for constant blocks.
			varianceA = max(0, varianceA)
			varianceB = max(0, varianceB)
		}
		const c1 = 6.5025  // (0.01 * 255)^2
		const c2 = 58.5225 // (0.03 * 255)^2
		numerator := (2*meanA*meanB + c1) * (2*covariance + c2)
		denominator := (meanA*meanA + meanB*meanB + c1) * (varianceA + varianceB + c2)
		if denominator == 0 {
			score += 1
		} else {
			score += clamp01(numerator / denominator)
		}
	}
	return score / 3
}

func clamp01(value float64) float64 {
	return min(1, max(0, value))
}
