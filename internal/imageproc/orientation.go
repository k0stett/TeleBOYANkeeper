package imageproc

import (
	"encoding/binary"
	"image"
)

// jpegEXIFOrientation extracts only TIFF tag 0x0112 from a JPEG APP1 Exif
// segment. Malformed or unsupported metadata is deliberately ignored: image
// pixels remain usable and orientation 1 is the safe fallback.
func jpegEXIFOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}

	for offset := 2; offset < len(data); {
		if data[offset] != 0xff {
			return 1
		}
		for offset < len(data) && data[offset] == 0xff {
			offset++
		}
		if offset >= len(data) {
			return 1
		}
		marker := data[offset]
		offset++

		switch {
		case marker == 0xd9 || marker == 0xda: // EOI or start of scan
			return 1
		case marker == 0x01 || marker >= 0xd0 && marker <= 0xd7:
			continue // standalone marker without a length
		}
		if offset+2 > len(data) {
			return 1
		}
		length := int(binary.BigEndian.Uint16(data[offset : offset+2]))
		if length < 2 || length > len(data)-offset {
			return 1
		}
		segment := data[offset+2 : offset+length]
		if marker == 0xe1 && len(segment) >= 6 && string(segment[:6]) == "Exif\x00\x00" {
			if orientation, ok := tiffOrientation(segment[6:]); ok {
				return orientation
			}
		}
		offset += length
	}
	return 1
}

func tiffOrientation(tiff []byte) (int, bool) {
	if len(tiff) < 8 {
		return 1, false
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1, false
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 1, false
	}
	ifdOffset := uint64(order.Uint32(tiff[4:8]))
	if ifdOffset > uint64(len(tiff))-2 {
		return 1, false
	}
	entryCount := uint64(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	entriesStart := ifdOffset + 2
	if entryCount > (uint64(len(tiff))-entriesStart)/12 {
		return 1, false
	}

	for i := uint64(0); i < entryCount; i++ {
		entryOffset := entriesStart + i*12
		entry := tiff[entryOffset : entryOffset+12]
		if order.Uint16(entry[:2]) != 0x0112 {
			continue
		}
		if order.Uint16(entry[2:4]) != 3 || order.Uint32(entry[4:8]) < 1 { // SHORT
			return 1, false
		}

		var value uint16
		count := uint64(order.Uint32(entry[4:8]))
		if count == 1 {
			value = order.Uint16(entry[8:10])
		} else {
			valueOffset := uint64(order.Uint32(entry[8:12]))
			if valueOffset > uint64(len(tiff))-2 || count > (uint64(len(tiff))-valueOffset)/2 {
				return 1, false
			}
			value = order.Uint16(tiff[valueOffset : valueOffset+2])
		}
		if value >= 1 && value <= 8 {
			return int(value), true
		}
		return 1, false
	}
	return 1, false
}

func applyOrientation(src *image.NRGBA, orientation int) *image.NRGBA {
	if orientation < 2 || orientation > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	outW, outH := w, h
	if orientation >= 5 {
		outW, outH = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, outW, outH))

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch orientation {
			case 2: // mirror horizontally
				dx, dy = w-1-x, y
			case 3: // rotate 180 degrees
				dx, dy = w-1-x, h-1-y
			case 4: // mirror vertically
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90 degrees clockwise
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 270 degrees clockwise
				dx, dy = y, w-1-x
			}
			srcOffset := src.PixOffset(x, y)
			dstOffset := dst.PixOffset(dx, dy)
			copy(dst.Pix[dstOffset:dstOffset+4], src.Pix[srcOffset:srcOffset+4])
		}
	}
	return dst
}
