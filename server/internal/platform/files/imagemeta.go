package files

// The EXIF orientation and the ICC profile of a JPEG, PNG or WebP, and the conversion of RGB pixels from an ICC
// matrix/TRC profile (Display P3, Adobe RGB, sRGB, ...) to sRGB.

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"image"
	"io"
	"math"
	"sort"
)

// exifOrientation is the EXIF orientation (1–8), or 1 when there is none.
func exifOrientation(data []byte, format imageFormat) int {
	var tiff []byte
	switch format {
	case formatJPEG:
		for _, segment := range jpegSegments(data, 0xE1) {
			if rest, found := bytes.CutPrefix(segment, []byte("Exif\x00\x00")); found {
				tiff = rest
				break
			}
		}
	case formatPNG:
		tiff = pngChunk(data, "eXIf")
	case formatWebP:
		tiff = webpChunk(data, "EXIF")
		if rest, found := bytes.CutPrefix(tiff, []byte("Exif\x00\x00")); found {
			tiff = rest
		}
	}
	return tiffOrientation(tiff)
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	offset := int(order.Uint32(tiff[4:8]))
	if offset < 8 || offset+2 > len(tiff) {
		return 1
	}
	count := int(order.Uint16(tiff[offset:]))
	for index := range count {
		entry := offset + 2 + index*12
		if entry+12 > len(tiff) {
			return 1
		}
		if order.Uint16(tiff[entry:]) == 0x0112 && order.Uint16(tiff[entry+2:]) == 3 {
			if value := int(order.Uint16(tiff[entry+8:])); value >= 1 && value <= 8 {
				return value
			}
			return 1
		}
	}
	return 1
}

// iccProfile is the embedded ICC profile; nil when there is none.
func iccProfile(data []byte, format imageFormat) []byte {
	switch format {
	case formatJPEG:
		type part struct {
			sequence int
			data     []byte
		}
		var parts []part
		for _, segment := range jpegSegments(data, 0xE2) {
			if rest, found := bytes.CutPrefix(segment, []byte("ICC_PROFILE\x00")); found && len(rest) >= 2 {
				parts = append(parts, part{int(rest[0]), rest[2:]})
			}
		}
		if len(parts) == 0 {
			return nil
		}
		sort.SliceStable(parts, func(i, j int) bool { return parts[i].sequence < parts[j].sequence })
		var profile []byte
		for _, part := range parts {
			profile = append(profile, part.data...)
		}
		return profile
	case formatPNG:
		chunk := pngChunk(data, "iCCP")
		name := bytes.IndexByte(chunk, 0)
		if name < 0 || name+2 > len(chunk) || chunk[name+1] != 0 {
			return nil
		}
		reader, err := zlib.NewReader(bytes.NewReader(chunk[name+2:]))
		if err != nil {
			return nil
		}
		profile, err := io.ReadAll(io.LimitReader(reader, 16*1024*1024))
		if err != nil {
			return nil
		}
		return profile
	default:
		return webpChunk(data, "ICCP")
	}
}

// jpegSegments is the payload of every marker segment of type marker before the image data.
func jpegSegments(data []byte, marker byte) [][]byte {
	var segments [][]byte
	position := 2
	for position+4 <= len(data) {
		if data[position] != 0xFF {
			return segments
		}
		kind := data[position+1]
		if kind == 0xFF {
			position++
			continue
		}
		if kind == 0xD8 || kind == 0x01 || (kind >= 0xD0 && kind <= 0xD7) {
			position += 2
			continue
		}
		if kind == 0xDA || kind == 0xD9 {
			return segments
		}
		length := int(binary.BigEndian.Uint16(data[position+2:]))
		end := position + 2 + length
		if length < 2 || end > len(data) {
			return segments
		}
		if kind == marker {
			segments = append(segments, data[position+4:end])
		}
		position = end
	}
	return segments
}

// pngChunk is the data of the first chunk of kind before the image data.
func pngChunk(data []byte, kind string) []byte {
	position := 8
	for position+8 <= len(data) {
		length := int(binary.BigEndian.Uint32(data[position:]))
		name := string(data[position+4 : position+8])
		end := position + 8 + length
		if length < 0 || end > len(data) || name == "IDAT" {
			return nil
		}
		if name == kind {
			return data[position+8 : end]
		}
		position = end + 4
	}
	return nil
}

// webpChunk is the data of the first RIFF chunk of kind.
func webpChunk(data []byte, kind string) []byte {
	position := 12
	for position+8 <= len(data) {
		length := int(binary.LittleEndian.Uint32(data[position+4:]))
		end := position + 8 + length
		if length < 0 || end > len(data) {
			return nil
		}
		if string(data[position:position+4]) == kind {
			return data[position+8 : end]
		}
		position = end + length%2
	}
	return nil
}

// toSRGB converts the pixels from the ICC profile to sRGB. It leaves them as they are when the profile cannot be
// read or is not an RGB matrix/TRC one (a gray or CMYK profile, whose pixels the decoder already made RGB, or a
// LUT-only profile).
func toSRGB(pixels *image.NRGBA, profile []byte) {
	source, ok := parseMatrixProfile(profile)
	if !ok {
		return
	}
	toXYZ := source.matrix
	fromXYZ, ok := invert(srgbD50)
	if !ok {
		return
	}
	transform := multiply(fromXYZ, toXYZ)
	var linear [3][256]float64
	for channel := range 3 {
		for value := range 256 {
			linear[channel][value] = source.curves[channel](float64(value) / 255)
		}
	}
	for offset := 0; offset+3 < len(pixels.Pix); offset += 4 {
		r := linear[0][pixels.Pix[offset]]
		g := linear[1][pixels.Pix[offset+1]]
		b := linear[2][pixels.Pix[offset+2]]
		for channel := range 3 {
			row := transform[channel]
			pixels.Pix[offset+channel] = encodeSRGB(row[0]*r + row[1]*g + row[2]*b)
		}
	}
}

type matrix3 [3][3]float64

// srgbD50 is the sRGB colorants adapted to the D50 profile connection space (the sRGB ICC profile's rXYZ, gXYZ,
// bXYZ as columns).
var srgbD50 = matrix3{
	{0.4360747, 0.3850649, 0.1430804},
	{0.2225045, 0.7168786, 0.0606169},
	{0.0139322, 0.0971045, 0.7141733},
}

func encodeSRGB(linear float64) uint8 {
	linear = min(max(linear, 0), 1)
	var encoded float64
	if linear <= 0.0031308 {
		encoded = 12.92 * linear
	} else {
		encoded = 1.055*math.Pow(linear, 1/2.4) - 0.055
	}
	return uint8(math.Round(min(max(encoded, 0), 1) * 255))
}

type matrixProfile struct {
	matrix matrix3
	curves [3]func(float64) float64
}

func parseMatrixProfile(profile []byte) (matrixProfile, bool) {
	var parsed matrixProfile
	if len(profile) < 132 || string(profile[16:20]) != "RGB " || string(profile[20:24]) != "XYZ " {
		return parsed, false
	}
	tags := map[string][]byte{}
	count := int(binary.BigEndian.Uint32(profile[128:]))
	for index := range count {
		entry := 132 + index*12
		if entry+12 > len(profile) {
			return parsed, false
		}
		offset := int(binary.BigEndian.Uint32(profile[entry+4:]))
		size := int(binary.BigEndian.Uint32(profile[entry+8:]))
		if offset < 0 || size < 0 || offset+size > len(profile) {
			return parsed, false
		}
		tags[string(profile[entry:entry+4])] = profile[offset : offset+size]
	}
	for column, name := range []string{"rXYZ", "gXYZ", "bXYZ"} {
		tag := tags[name]
		if len(tag) < 20 || string(tag[:4]) != "XYZ " {
			return parsed, false
		}
		for row := range 3 {
			parsed.matrix[row][column] = s15Fixed16(tag[8+row*4:])
		}
	}
	for channel, name := range []string{"rTRC", "gTRC", "bTRC"} {
		curve, ok := parseCurve(tags[name])
		if !ok {
			return parsed, false
		}
		parsed.curves[channel] = curve
	}
	return parsed, true
}

func s15Fixed16(data []byte) float64 {
	return float64(int32(binary.BigEndian.Uint32(data))) / 65536
}

func parseCurve(tag []byte) (func(float64) float64, bool) {
	if len(tag) < 12 {
		return nil, false
	}
	switch string(tag[:4]) {
	case "curv":
		count := int(binary.BigEndian.Uint32(tag[8:]))
		if count == 0 {
			return func(value float64) float64 { return value }, true
		}
		if len(tag) < 12+2*count {
			return nil, false
		}
		if count == 1 {
			gamma := float64(binary.BigEndian.Uint16(tag[12:])) / 256
			return func(value float64) float64 { return math.Pow(value, gamma) }, true
		}
		table := make([]float64, count)
		for index := range table {
			table[index] = float64(binary.BigEndian.Uint16(tag[12+2*index:])) / 65535
		}
		return func(value float64) float64 {
			position := value * float64(count-1)
			low := int(math.Floor(position))
			if low >= count-1 {
				return table[count-1]
			}
			fraction := position - float64(low)
			return table[low]*(1-fraction) + table[low+1]*fraction
		}, true
	case "para":
		kind := int(binary.BigEndian.Uint16(tag[8:]))
		counts := [...]int{1, 3, 4, 5, 7}
		if kind >= len(counts) || len(tag) < 12+4*counts[kind] {
			return nil, false
		}
		var p [7]float64
		for index := range counts[kind] {
			p[index] = s15Fixed16(tag[12+4*index:])
		}
		g, a, b, c, d, e, f := p[0], p[1], p[2], p[3], p[4], p[5], p[6]
		power := func(base float64) float64 {
			if base <= 0 {
				return 0
			}
			return math.Pow(base, g)
		}
		switch kind {
		case 0:
			return func(x float64) float64 { return power(x) }, true
		case 1:
			return func(x float64) float64 {
				if x >= -b/a {
					return power(a*x + b)
				}
				return 0
			}, true
		case 2:
			return func(x float64) float64 {
				if x >= -b/a {
					return power(a*x+b) + c
				}
				return c
			}, true
		case 3:
			return func(x float64) float64 {
				if x >= d {
					return power(a*x + b)
				}
				return c * x
			}, true
		default:
			return func(x float64) float64 {
				if x >= d {
					return power(a*x+b) + e
				}
				return c*x + f
			}, true
		}
	}
	return nil, false
}

func multiply(left, right matrix3) matrix3 {
	var product matrix3
	for row := range 3 {
		for column := range 3 {
			for k := range 3 {
				product[row][column] += left[row][k] * right[k][column]
			}
		}
	}
	return product
}

func invert(m matrix3) (matrix3, bool) {
	determinant := m[0][0]*(m[1][1]*m[2][2]-m[1][2]*m[2][1]) -
		m[0][1]*(m[1][0]*m[2][2]-m[1][2]*m[2][0]) +
		m[0][2]*(m[1][0]*m[2][1]-m[1][1]*m[2][0])
	if math.Abs(determinant) < 1e-12 {
		return matrix3{}, false
	}
	inverse := matrix3{
		{m[1][1]*m[2][2] - m[1][2]*m[2][1], m[0][2]*m[2][1] - m[0][1]*m[2][2], m[0][1]*m[1][2] - m[0][2]*m[1][1]},
		{m[1][2]*m[2][0] - m[1][0]*m[2][2], m[0][0]*m[2][2] - m[0][2]*m[2][0], m[0][2]*m[1][0] - m[0][0]*m[1][2]},
		{m[1][0]*m[2][1] - m[1][1]*m[2][0], m[0][1]*m[2][0] - m[0][0]*m[2][1], m[0][0]*m[1][1] - m[0][1]*m[1][0]},
	}
	for row := range 3 {
		for column := range 3 {
			inverse[row][column] /= determinant
		}
	}
	return inverse, true
}
