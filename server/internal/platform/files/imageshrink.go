package files

// Makes a large photo or screenshot smaller: long edge at most 2560 px, colors in sRGB, WebP. A
// PNG (most often a screenshot, where lossy artifacts show around text) becomes a lossless WebP; a JPEG becomes a
// lossy one. The upload service runs it on each upload, so a file from a client that did not shrink it (an
// import, the mobile app, an API client) is stored small too. Admin → Storage runs it on files stored before. The
// web client (`apps/web/src/lib/shrinkImage.ts`) shrinks JPEG and WebP the same way before the upload, and leaves
// PNG to this.

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"

	"github.com/deepteams/webp"
	"golang.org/x/image/draw"
)

const (
	maxImageEdge = 2560
	// ShrinkMinBytes: smaller images stay as they are, re-encoding saves little and loses quality.
	ShrinkMinBytes uint64  = 512 * 1024
	quality        float32 = 85
	// losslessQuality is the effort libwebp's WebPEncodeLosslessRGBA uses.
	losslessQuality float32 = 70
	// maxDecodedBytes is the most decoded pixel bytes one image may take. The header sets the size of the decode
	// buffer, so a small file that claims a huge size would otherwise make the allocation fail and stop the
	// whole process.
	maxDecodedBytes = 256 * 1024 * 1024
)

type imageFormat int

const (
	formatOther imageFormat = iota
	formatJPEG
	formatPNG
	formatWebP
)

func guessFormat(data []byte) imageFormat {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return formatPNG
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return formatJPEG
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP":
		return formatWebP
	}
	return formatOther
}

// ShrinkImage re-encodes data as a WebP of at most 2560 px: lossless for a PNG, lossy for a JPEG or WebP. False
// when it is not a still JPEG, PNG or WebP, cannot be decoded, or would not get smaller. CPU-heavy.
func ShrinkImage(data []byte) ([]byte, bool) {
	format := guessFormat(data)
	if format == formatOther || isAnimated(data) {
		return nil, false
	}
	config, pixelBytes, ok := decodeConfig(data, format)
	if !ok || uint64(config.Width)*uint64(config.Height)*pixelBytes > maxDecodedBytes {
		return nil, false
	}
	// Browsers show a photo turned as its EXIF orientation says; the WebP has no EXIF, so turn the pixels.
	orientation := exifOrientation(data, format)
	// The WebP has no color profile either, so a Display P3 photo (an iPhone's) would look dull: convert to sRGB.
	profile := iccProfile(data, format)
	decoded, err := decode(data, format)
	if err != nil {
		return nil, false
	}
	rgba := applyOrientation(toNRGBA(decoded), orientation)
	width, height := rgba.Bounds().Dx(), rgba.Bounds().Dy()
	fits := max(width, height) <= maxImageEdge
	// A WebP that fits is already what this produces: encoding it again only loses quality.
	if fits && format == formatWebP {
		return nil, false
	}
	if !fits {
		rgba = resize(rgba, maxImageEdge, maxImageEdge)
	}
	if profile != nil {
		toSRGB(rgba, profile)
	}
	options := webp.DefaultOptions()
	if format == formatPNG {
		options.Lossless = true
		options.Quality = losslessQuality
	} else {
		options.Quality = quality
	}
	var encoded bytes.Buffer
	if err := webp.Encode(&encoded, rgba, options); err != nil {
		return nil, false
	}
	if encoded.Len() >= len(data) {
		return nil, false
	}
	return encoded.Bytes(), true
}

// decodeConfig is the size and the bytes per pixel of the decoded image, for the maxDecodedBytes limit.
func decodeConfig(data []byte, format imageFormat) (image.Config, uint64, bool) {
	reader := bytes.NewReader(data)
	switch format {
	case formatJPEG:
		config, err := jpeg.DecodeConfig(reader)
		if err != nil {
			return config, 0, false
		}
		if config.ColorModel == color.GrayModel {
			return config, 1, true
		}
		return config, 3, true
	case formatPNG:
		config, err := png.DecodeConfig(reader)
		if err != nil {
			return config, 0, false
		}
		switch model := config.ColorModel.(type) {
		case color.Palette:
			for _, entry := range model {
				if _, _, _, alpha := entry.RGBA(); alpha != 0xffff {
					return config, 4, true
				}
			}
			return config, 3, true
		}
		switch config.ColorModel {
		case color.GrayModel:
			return config, 1, true
		case color.Gray16Model:
			return config, 2, true
		case color.RGBAModel:
			return config, 3, true
		case color.RGBA64Model:
			return config, 6, true
		case color.NRGBA64Model:
			return config, 8, true
		}
		return config, 4, true
	default:
		features, err := webp.GetFeatures(reader)
		if err != nil {
			return image.Config{}, 0, false
		}
		config := image.Config{Width: features.Width, Height: features.Height}
		if features.HasAlpha {
			return config, 4, true
		}
		return config, 3, true
	}
}

func decode(data []byte, format imageFormat) (image.Image, error) {
	reader := bytes.NewReader(data)
	switch format {
	case formatJPEG:
		return jpeg.Decode(reader)
	case formatPNG:
		return png.Decode(reader)
	default:
		return webp.Decode(reader)
	}
}

func toNRGBA(source image.Image) *image.NRGBA {
	if nrgba, ok := source.(*image.NRGBA); ok && nrgba.Rect.Min == (image.Point{}) {
		return nrgba
	}
	bounds := source.Bounds()
	nrgba := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(nrgba, nrgba.Bounds(), source, bounds.Min, draw.Src)
	return nrgba
}

// applyOrientation turns the pixels as EXIF orientation 1–8 says.
func applyOrientation(source *image.NRGBA, orientation int) *image.NRGBA {
	if orientation < 2 || orientation > 8 {
		return source
	}
	width, height := source.Rect.Dx(), source.Rect.Dy()
	outWidth, outHeight := width, height
	if orientation >= 5 {
		outWidth, outHeight = height, width
	}
	out := image.NewNRGBA(image.Rect(0, 0, outWidth, outHeight))
	for y := range height {
		for x := range width {
			var dx, dy int
			switch orientation {
			case 2: // flip horizontally
				dx, dy = width-1-x, y
			case 3: // rotate 180
				dx, dy = width-1-x, height-1-y
			case 4: // flip vertically
				dx, dy = x, height-1-y
			case 5: // rotate 90 and flip horizontally (transpose)
				dx, dy = y, x
			case 6: // rotate 90
				dx, dy = height-1-y, x
			case 7: // rotate 270 and flip horizontally (transverse)
				dx, dy = height-1-y, width-1-x
			case 8: // rotate 270
				dx, dy = y, width-1-x
			}
			copy(out.Pix[out.PixOffset(dx, dy):out.PixOffset(dx, dy)+4], source.Pix[source.PixOffset(x, y):source.PixOffset(x, y)+4])
		}
	}
	return out
}

// lanczos3 is the image crate's FilterType::Lanczos3.
var lanczos3 = &draw.Kernel{Support: 3, At: func(t float64) float64 {
	if t < 0 {
		t = -t
	}
	if t >= 3 {
		return 0
	}
	return sinc(t) * sinc(t/3)
}}

func sinc(t float64) float64 {
	if t == 0 {
		return 1
	}
	t *= math.Pi
	return math.Sin(t) / t
}

// resize keeps the aspect ratio and fits the image in maxWidth × maxHeight (image crate resize_dimensions).
func resize(source *image.NRGBA, maxWidth, maxHeight int) *image.NRGBA {
	width, height := float64(source.Rect.Dx()), float64(source.Rect.Dy())
	ratio := min(float64(maxWidth)/width, float64(maxHeight)/height)
	outWidth := max(int(math.Round(width*ratio)), 1)
	outHeight := max(int(math.Round(height*ratio)), 1)
	out := image.NewNRGBA(image.Rect(0, 0, outWidth, outHeight))
	lanczos3.Scale(out, out.Bounds(), source, source.Bounds(), draw.Src, nil)
	return out
}

// isAnimated: animated PNG (an `acTL` chunk) and animated WebP (an `ANIM` chunk) would lose all frames but the
// first. Both chunks come before the image data, near the start of the file.
func isAnimated(data []byte) bool {
	header := data[:min(len(data), 4096)]
	return bytes.Contains(header, []byte("acTL")) || bytes.Contains(header, []byte("ANIM"))
}
