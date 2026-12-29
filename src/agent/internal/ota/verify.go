package ota

import (
	"fmt"
	"io"
	"os"
)

func VerifyFile(path string, expectedSize int64, expectedSHA256 string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return VerifyReader(f, expectedSize, expectedSHA256)
}

func VerifyReader(r io.Reader, expectedSize int64, expectedSHA256 string) error {
	n, got, err := hashImage(r)
	if err != nil {
		return err
	}
	if expectedSize >= 0 && n != expectedSize {
		return fmt.Errorf("size %d, want %d", n, expectedSize)
	}
	if got != expectedSHA256 {
		return fmt.Errorf("sha256 %s, want %s", got, expectedSHA256)
	}
	return nil
}

// Partitions may be larger than their images. Never include the unused tail
// in a digest or accept EOF before the end of the image.
func hashImagePrefix(r io.Reader, length int64) (int64, string, error) {
	n, sum, err := hashImage(io.LimitReader(r, length))
	if err == nil && n != length {
		err = io.ErrUnexpectedEOF
	}
	return n, sum, err
}
