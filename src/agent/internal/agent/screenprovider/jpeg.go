package screenprovider

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
)

// EncodeImageToJPEG re-encodes a PNG or JPEG image as JPEG. A non-positive
// quality uses DefaultJPEGQuality.
func EncodeImageToJPEG(frame []byte, quality int) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(frame))
	if err != nil {
		return nil, fmt.Errorf("decode encoded image: %w", err)
	}
	return EncodeJPEG(img, quality)
}

// EncodeJPEG encodes a screenshot with 4:2:0 chroma subsampling.
func EncodeJPEG(img image.Image, quality int) ([]byte, error) {
	if quality <= 0 {
		quality = DefaultJPEGQuality
	}
	// The JPEG encoder emits one component for *image.Gray. Use the color
	// encoding path so grayscale screenshots also have 4:2:0 sampling.
	if _, ok := img.(*image.Gray); ok {
		img = struct{ image.Image }{img}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("jpeg encode: %w", err)
	}
	return buf.Bytes(), nil
}
