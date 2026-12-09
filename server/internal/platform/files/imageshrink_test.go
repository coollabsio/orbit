package files

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/deepteams/webp"
)

func noisyPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			picture.SetNRGBA(x, y, color.NRGBA{uint8(x * 7 % 256), uint8(y * 13 % 256), uint8((x ^ y) % 256), 255})
		}
	}
	// Uncompressed, as a screenshot tool often writes it, so the WebP is smaller.
	var encoded bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func decodeWebP(t *testing.T, data []byte) image.Image {
	t.Helper()
	if guessFormat(data) != formatWebP {
		t.Fatal("not a WebP")
	}
	decoded, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestShrinkSkipsAnImageWhoseHeaderClaimsAHugeSize(t *testing.T) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	// The baseline frame header (FF C0, length, precision) is followed by the height and the width.
	sof := bytes.Index(data, []byte{0xFF, 0xC0})
	copy(data[sof+5:sof+9], []byte{0xFF, 0xFF, 0xFF, 0xFF})
	if _, ok := ShrinkImage(data); ok {
		t.Fatal("shrank a 65535 × 65535 claim")
	}
}

func TestShrinkScalesLargeImagesToWebP(t *testing.T) {
	shrunk, ok := ShrinkImage(noisyPNG(t, 3000, 1500))
	if !ok {
		t.Fatal("not shrunk")
	}
	if size := decodeWebP(t, shrunk).Bounds().Size(); size != (image.Point{2560, 1280}) {
		t.Fatal(size)
	}
	// A second run leaves the result alone.
	if _, ok := ShrinkImage(shrunk); ok {
		t.Fatal("shrank its own result")
	}
}

func TestShrinkKeepsEveryPixelOfAPNG(t *testing.T) {
	original := noisyPNG(t, 400, 300)
	shrunk, ok := ShrinkImage(original)
	if !ok {
		t.Fatal("not shrunk")
	}
	want, _ := png.Decode(bytes.NewReader(original))
	got := toNRGBA(decodeWebP(t, shrunk))
	if !bytes.Equal(got.Pix, toNRGBA(want).Pix) {
		t.Fatal("pixels changed")
	}
}

// displayP3Profile is a matrix/TRC ICC profile with the Display P3 primaries (D50) and the sRGB curve.
func displayP3Profile() []byte {
	fixed := func(value float64) []byte {
		return binary.BigEndian.AppendUint32(nil, uint32(int32(value*65536+0.5*sign(value))))
	}
	xyz := func(x, y, z float64) []byte {
		tag := append([]byte("XYZ \x00\x00\x00\x00"), fixed(x)...)
		return append(append(tag, fixed(y)...), fixed(z)...)
	}
	curve := []byte("para\x00\x00\x00\x00\x00\x03\x00\x00")
	for _, parameter := range []float64{2.4, 1 / 1.055, 0.055 / 1.055, 1 / 12.92, 0.04045} {
		curve = append(curve, fixed(parameter)...)
	}
	tags := []struct {
		name string
		data []byte
	}{
		{"rXYZ", xyz(0.515102, 0.241182, -0.001050)},
		{"gXYZ", xyz(0.291965, 0.692236, 0.041881)},
		{"bXYZ", xyz(0.157153, 0.066582, 0.784378)},
		{"rTRC", curve}, {"gTRC", curve}, {"bTRC", curve},
	}
	header := make([]byte, 128)
	copy(header[12:], "mntr")
	copy(header[16:], "RGB ")
	copy(header[20:], "XYZ ")
	copy(header[36:], "acsp")
	table := binary.BigEndian.AppendUint32(nil, uint32(len(tags)))
	offset := 128 + 4 + 12*len(tags)
	var data []byte
	for _, tag := range tags {
		table = append(table, tag.name...)
		table = binary.BigEndian.AppendUint32(table, uint32(offset+len(data)))
		table = binary.BigEndian.AppendUint32(table, uint32(len(tag.data)))
		data = append(data, tag.data...)
		for len(data)%4 != 0 {
			data = append(data, 0)
		}
	}
	profile := append(append(header, table...), data...)
	binary.BigEndian.PutUint32(profile, uint32(len(profile)))
	return profile
}

func sign(value float64) float64 {
	if value < 0 {
		return -1
	}
	return 1
}

func TestShrinkConvertsDisplayP3ToSRGB(t *testing.T) {
	picture := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for index := 0; index < len(picture.Pix); index += 4 {
		copy(picture.Pix[index:], []byte{200, 100, 60, 255})
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	profile := displayP3Profile()
	segment := []byte{0xFF, 0xE2, 0, 0}
	binary.BigEndian.PutUint16(segment[2:], uint16(2+12+2+len(profile)))
	segment = append(append(append(segment, "ICC_PROFILE\x00"...), 1, 1), profile...)
	data := append(append(append([]byte{}, encoded.Bytes()[:2]...), segment...), encoded.Bytes()[2:]...)

	shrunk, ok := ShrinkImage(data)
	if !ok {
		t.Fatal("not shrunk")
	}
	pixel := toNRGBA(decodeWebP(t, shrunk)).NRGBAAt(32, 32)
	// P3 (200, 100, 60) is about sRGB (215, 92, 47); left unconverted, it would stay (200, 100, 60).
	if pixel.R < 209 || pixel.B > 53 {
		t.Fatal(pixel)
	}
}

func TestShrinkSkipsAnimationsAndOtherFormats(t *testing.T) {
	animated := noisyPNG(t, 64, 64)
	animated = append(append(append([]byte{}, animated[:33]...), "\x00\x00\x00\x08acTL\x00\x00\x00\x02\x00\x00\x00\x00\x00\x00\x00\x00"...), animated[33:]...)
	for _, data := range [][]byte{animated, []byte("GIF89a not really"), []byte("%PDF-1.7")} {
		if _, ok := ShrinkImage(data); ok {
			t.Errorf("shrank %q", data[:8])
		}
	}
}

func TestUploadsShrinkOnlyLargeJPEGPNGAndWebP(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "upload")
	large := noisyPNG(t, 500, 400)
	if uint64(len(large)) < ShrinkMinBytes {
		t.Fatalf("test image is only %d bytes", len(large))
	}
	if err := os.WriteFile(path, large, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mediaType string
		size      uint64
		shrinks   bool
	}{
		{"image/png", ShrinkMinBytes - 1, false},
		{"image/png", ShrinkMinBytes, true},
		{"image/gif", ShrinkMinBytes, false},
		{"application/octet-stream", ShrinkMinBytes, false},
	} {
		smaller, err := shrinkStaged(path, test.mediaType, test.size)
		if err != nil || (smaller != nil) != test.shrinks {
			t.Errorf("%s %d: %d bytes, %v", test.mediaType, test.size, len(smaller), err)
		}
	}
}
