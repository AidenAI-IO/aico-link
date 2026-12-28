//go:build ota_native

package ota

/*
#cgo LDFLAGS: -lz -lcrypto
// Use the fixed SHA256 context: linking EVP statically would also pull in the
// provider loader, networking and unrelated compression backends on armhf.
#define OPENSSL_API_COMPAT 0x10100000L
#include <openssl/sha.h>
#include <zlib.h>
*/
import "C"

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"unsafe"
)

// gzdopen owns its descriptor. Keep the caller's file open so the non-streaming
// writer can rewind it after checking the tar entries.
func newImageGzipReader(f *os.File) (io.ReadCloser, error) {
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	mode := [...]C.char{'r', 'b', 0}
	gz := C.gzdopen(C.int(fd), &mode[0])
	if gz == nil {
		syscall.Close(fd)
		return nil, errors.New("gzdopen failed")
	}
	// gzread otherwise silently accepts uncompressed input as a byte stream.
	if C.gzdirect(gz) != 0 {
		C.gzclose_r(gz)
		return nil, errors.New("invalid gzip header")
	}
	return &imageGzipReader{gz}, nil
}

type imageGzipReader struct{ gz C.gzFile }

func (r *imageGzipReader) Read(p []byte) (int, error) {
	if r.gz == nil {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := C.gzread(r.gz, C.voidp(unsafe.Pointer(&p[0])), C.uint(len(p)))
	if n > 0 {
		return int(n), nil
	}
	var code C.int
	msg := C.gzerror(r.gz, &code)
	if code != C.Z_OK {
		return 0, fmt.Errorf("read gzip image: %s", C.GoString(msg))
	}
	return 0, io.EOF
}

func (r *imageGzipReader) Close() error {
	if r.gz == nil {
		return nil
	}
	code := C.gzclose_r(r.gz)
	r.gz = nil
	if code != C.Z_OK {
		return fmt.Errorf("close gzip image: zlib status %d", code)
	}
	return nil
}

type imageDigest struct{ ctx C.SHA256_CTX }

func (d *imageDigest) Write(p []byte) (int, error) {
	if len(p) > 0 && C.SHA256_Update(&d.ctx, unsafe.Pointer(&p[0]), C.size_t(len(p))) != 1 {
		return 0, errors.New("OpenSSL SHA256 update failed")
	}
	return len(p), nil
}

func hashImage(src io.Reader) (int64, string, error) {
	var h imageDigest
	if C.SHA256_Init(&h.ctx) != 1 {
		return 0, "", errors.New("OpenSSL SHA256 initialization failed")
	}
	n, err := io.Copy(&h, src)
	if err != nil {
		return n, "", err
	}
	var sum [sha256.Size]byte
	if C.SHA256_Final((*C.uchar)(&sum[0]), &h.ctx) != 1 {
		return n, "", errors.New("OpenSSL SHA256 finalization failed")
	}
	return n, hex.EncodeToString(sum[:]), nil
}
