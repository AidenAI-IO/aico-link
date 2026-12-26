//go:build !ota_native

package ota

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
)

func newImageGzipReader(f *os.File) (io.ReadCloser, error) {
	return gzip.NewReader(f)
}

func hashImage(src io.Reader) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(h, src)
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}
