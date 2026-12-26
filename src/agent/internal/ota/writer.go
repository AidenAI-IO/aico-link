package ota

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultBootPartitionSize   int64 = 32 << 20
	DefaultRootFSPartitionSize int64 = 1792 << 20
)

var DefaultProductionPartitionSizes = map[string]int64{
	"boot_a":   DefaultBootPartitionSize,
	"boot_b":   DefaultBootPartitionSize,
	"rootfs_a": DefaultRootFSPartitionSize,
	"rootfs_b": DefaultRootFSPartitionSize,
}

var errPartitionImageSHA256Mismatch = errors.New("partition image sha256 mismatch")

type PartitionWriter struct {
	BlockDir       string
	ActiveSlot     Slot
	PartitionSizes map[string]int64
}

type WriteProgress struct {
	Part      string
	BlockName string
	ImagePath string
	Bytes     int64
	Total     int64
	Complete  bool
}

// WritePart writes an image to the inactive slot without progress notifications.
func (w PartitionWriter) WritePart(part string, targetSlot Slot, imagePath string) error {
	return w.WritePartWithProgress(part, targetSlot, imagePath, nil)
}

// WritePartWithProgress writes a complete partition image and reports byte progress.
func (w PartitionWriter) WritePartWithProgress(part string, targetSlot Slot, imagePath string, progress func(WriteProgress)) error {
	return w.writePartWithProgress(part, targetSlot, imagePath, progress, openPartitionImage)
}

// writePartWithProgressAndVerify hashes the extracted image while writing it.
// The caller must verify the downloaded artifact before calling this method.
// A hash mismatch leaves the inactive target modified but must prevent slot
// activation; this avoids a separate full decompression pass on the device.
func (w PartitionWriter) writePartWithProgressAndVerify(part string, targetSlot Slot, imagePath string, expectedSHA256 string, progress func(WriteProgress)) (int64, error) {
	if expectedSHA256 == "" {
		return 0, errors.New("expected partition image sha256 is required")
	}
	return w.writePart(part, targetSlot, imagePath, progress, openPartitionImageStreaming, expectedSHA256)
}

// writePartWithProgress writes an image using the supplied opener without checking its digest.
func (w PartitionWriter) writePartWithProgress(part string, targetSlot Slot, imagePath string, progress func(WriteProgress), openImage func(string) (io.ReadCloser, int64, error)) error {
	_, err := w.writePart(part, targetSlot, imagePath, progress, openImage, "")
	return err
}

// writePart streams an image to the inactive partition, optionally hashing the
// bytes as written, and returns the uncompressed image size on success.
func (w PartitionWriter) writePart(part string, targetSlot Slot, imagePath string, progress func(WriteProgress), openImage func(string) (io.ReadCloser, int64, error), expectedSHA256 string) (int64, error) {
	blockName, err := w.ResolveBlockName(part, targetSlot)
	if err != nil {
		return 0, err
	}
	if targetSlot == w.ActiveSlot {
		targetSlotName, _ := slotName(targetSlot)
		return 0, fmt.Errorf("refusing to write active slot %s", targetSlotName)
	}
	src, imageSize, err := openImage(imagePath)
	if err != nil {
		return 0, err
	}
	if max, ok := w.partitionSizes()[blockName]; ok && imageSize > max {
		_ = src.Close()
		return 0, fmt.Errorf("image %s size %d is larger than partition %s size %d", imagePath, imageSize, blockName, max)
	}

	dstPath := filepath.Join(w.BlockDir, blockName)
	dst, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		_ = src.Close()
		return 0, fmt.Errorf("open target partition %s: %w", dstPath, err)
	}
	copyErr := error(nil)
	reporter := newWriteProgressReporter(progress, part, blockName, imagePath, imageSize, defaultProgressInterval)
	reader := &cumulativeProgressReader{
		reader: src,
		onRead: reporter.maybeReport,
	}
	var written int64
	var gotSHA256 string
	if expectedSHA256 != "" {
		written, gotSHA256, copyErr = hashImage(io.TeeReader(reader, dst))
	} else {
		written, copyErr = io.Copy(dst, reader)
	}
	if copyErr == nil {
		if written != imageSize {
			copyErr = fmt.Errorf("written bytes %d do not match expected image size %d for %s", written, imageSize, imagePath)
		} else if gotSHA256 != expectedSHA256 {
			copyErr = fmt.Errorf("%w: got %s, want %s", errPartitionImageSHA256Mismatch, gotSHA256, expectedSHA256)
		} else {
			copyErr = dst.Sync()
		}
	}
	srcCloseErr := src.Close()
	closeErr := dst.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if srcCloseErr != nil {
		return 0, srcCloseErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	reporter.complete(written)
	return imageSize, nil
}

// VerifyPart reads the bytes written to the target partition back through the
// block-device path and compares them with the signed image digest. The read
// is bounded to the uncompressed image size because production partitions are
// normally larger than their filesystem images.
func (w PartitionWriter) VerifyPart(part string, targetSlot Slot, imagePath string, expectedSHA256 string) error {
	image, imageSize, err := openPartitionImage(imagePath)
	if err != nil {
		return err
	}
	if err := image.Close(); err != nil {
		return err
	}
	return w.verifyPartWithSize(part, targetSlot, imageSize, expectedSHA256)
}

// verifyPartWithSize hashes exactly imageSize bytes from the inactive partition
// and compares the result with expectedSHA256.
func (w PartitionWriter) verifyPartWithSize(part string, targetSlot Slot, imageSize int64, expectedSHA256 string) error {
	blockName, err := w.ResolveBlockName(part, targetSlot)
	if err != nil {
		return err
	}
	if targetSlot == w.ActiveSlot {
		targetSlotName, _ := slotName(targetSlot)
		return fmt.Errorf("refusing to verify active slot %s", targetSlotName)
	}

	dstPath := filepath.Join(w.BlockDir, blockName)
	dst, err := os.Open(dstPath)
	if err != nil {
		return fmt.Errorf("open target partition %s for readback: %w", dstPath, err)
	}
	read, got, copyErr := hashImagePrefix(dst, imageSize)
	closeErr := dst.Close()
	if copyErr != nil {
		return fmt.Errorf("read back target partition %s: read %d of %d bytes: %w", dstPath, read, imageSize, copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if got != expectedSHA256 {
		return fmt.Errorf("target partition %s readback sha256 %s, want %s", blockName, got, expectedSHA256)
	}
	return nil
}

// openPartitionImage validates a complete tar.gz archive before returning its image stream.
func openPartitionImage(path string) (io.ReadCloser, int64, error) {
	if isTarGzImagePath(path) {
		return openTarGzPartitionImage(path)
	}
	src, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := src.Stat()
	if err != nil {
		_ = src.Close()
		return nil, 0, err
	}
	return src, info.Size(), nil
}

// openPartitionImageStreaming opens the image without a full pre-scan. The
// tar reader still validates the archive entries as the caller consumes it.
func openPartitionImageStreaming(path string) (io.ReadCloser, int64, error) {
	if isTarGzImagePath(path) {
		return openTarGzPartitionImageStreaming(path)
	}
	return openPartitionImage(path)
}

func isTarGzImagePath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".tar.gz")
}

func openTarGzPartitionImage(path string) (io.ReadCloser, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	expectedImageName := expectedTarGzImageName(path)
	if !strings.HasSuffix(strings.ToLower(expectedImageName), ".img") {
		_ = file.Close()
		return nil, 0, fmt.Errorf("tar.gz image %s does not name an .img file", path)
	}
	imageSize, err := validateTarGzPartitionImage(file, path, expectedImageName)
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, 0, fmt.Errorf("seek tar.gz image %s: %w", path, err)
	}
	gz, err := newImageGzipReader(file)
	if err != nil {
		_ = file.Close()
		return nil, 0, fmt.Errorf("open gzip image %s: %w", path, err)
	}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s contains no .img file", path)
		}
		if err != nil {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("read tar.gz image %s: %w", path, err)
		}
		if header.FileInfo().IsDir() {
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s contains unsupported entry %q", path, header.Name)
		}
		if filepath.Base(header.Name) != expectedImageName {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s entry %q, want %s", path, header.Name, expectedImageName)
		}
		return &tarGzImageReader{path: path, file: file, gz: gz, tar: tr}, imageSize, nil
	}
}

// openTarGzPartitionImageStreaming opens the named image entry and validates
// remaining archive entries as the returned reader is consumed.
func openTarGzPartitionImageStreaming(path string) (io.ReadCloser, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	expectedImageName := expectedTarGzImageName(path)
	if !strings.HasSuffix(strings.ToLower(expectedImageName), ".img") {
		_ = file.Close()
		return nil, 0, fmt.Errorf("tar.gz image %s does not name an .img file", path)
	}
	gz, err := newImageGzipReader(file)
	if err != nil {
		_ = file.Close()
		return nil, 0, fmt.Errorf("open gzip image %s: %w", path, err)
	}
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s contains no .img file", path)
		}
		if err != nil {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("read tar.gz image %s: %w", path, err)
		}
		if header.FileInfo().IsDir() {
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s contains unsupported entry %q", path, header.Name)
		}
		if filepath.Base(header.Name) != expectedImageName {
			_ = gz.Close()
			_ = file.Close()
			return nil, 0, fmt.Errorf("tar.gz image %s entry %q, want %s", path, header.Name, expectedImageName)
		}
		return &tarGzImageReader{path: path, file: file, gz: gz, tar: tr}, header.Size, nil
	}
}

func validateTarGzPartitionImage(file *os.File, path string, expectedImageName string) (int64, error) {
	gz, err := newImageGzipReader(file)
	if err != nil {
		return 0, fmt.Errorf("open gzip image %s: %w", path, err)
	}
	tr := tar.NewReader(gz)
	imageSize, scanErr := scanTarGzPartitionImage(tr, path, expectedImageName)
	closeErr := gz.Close()
	if scanErr != nil {
		return 0, scanErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return imageSize, nil
}

func scanTarGzPartitionImage(tr *tar.Reader, path string, expectedImageName string) (int64, error) {
	foundImage := false
	var imageSize int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			if !foundImage {
				return 0, fmt.Errorf("tar.gz image %s contains no .img file", path)
			}
			return imageSize, nil
		}
		if err != nil {
			return 0, fmt.Errorf("read tar.gz image %s: %w", path, err)
		}
		if header.FileInfo().IsDir() {
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return 0, fmt.Errorf("tar.gz image %s contains unsupported entry %q", path, header.Name)
		}
		if foundImage {
			return 0, fmt.Errorf("tar.gz image %s contains multiple image files", path)
		}
		if filepath.Base(header.Name) != expectedImageName {
			return 0, fmt.Errorf("tar.gz image %s entry %q, want %s", path, header.Name, expectedImageName)
		}
		foundImage = true
		imageSize = header.Size
	}
}

func expectedTarGzImageName(path string) string {
	base := filepath.Base(path)
	return base[:len(base)-len(".tar.gz")]
}

// verifyPartitionImage hashes the extracted image stream and compares it with the manifest digest.
func verifyPartitionImage(path string, expectedSHA256 string) error {
	src, _, err := openPartitionImageStreaming(path)
	if err != nil {
		return err
	}
	_, got, copyErr := hashImage(src)
	closeErr := src.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if got != expectedSHA256 {
		return fmt.Errorf("image sha256 %s, want %s", got, expectedSHA256)
	}
	return nil
}

type tarGzImageReader struct {
	path       string
	file       *os.File
	gz         io.ReadCloser
	tar        *tar.Reader
	done       bool
	pendingErr error
}

func (r *tarGzImageReader) Read(p []byte) (int, error) {
	if r.pendingErr != nil {
		err := r.pendingErr
		r.pendingErr = nil
		return 0, err
	}
	if r.done {
		return 0, io.EOF
	}
	n, err := r.tar.Read(p)
	if err != io.EOF {
		return n, err
	}
	r.done = true
	if tailErr := r.ensureNoExtraRegularFiles(); tailErr != nil {
		if n > 0 {
			r.pendingErr = tailErr
			return n, nil
		}
		return 0, tailErr
	}
	if n > 0 {
		return n, nil
	}
	return 0, io.EOF
}

func (r *tarGzImageReader) Close() error {
	gzipErr := r.gz.Close()
	fileErr := r.file.Close()
	if gzipErr != nil {
		return gzipErr
	}
	return fileErr
}

func (r *tarGzImageReader) ensureNoExtraRegularFiles() error {
	for {
		header, err := r.tar.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar.gz image %s: %w", r.path, err)
		}
		if header.FileInfo().IsDir() {
			continue
		}
		if header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA {
			return fmt.Errorf("tar.gz image %s contains multiple image files", r.path)
		}
		return fmt.Errorf("tar.gz image %s contains unsupported entry %q", r.path, header.Name)
	}
}

func (w PartitionWriter) partitionSizes() map[string]int64 {
	sizes := map[string]int64{}
	for name, size := range DefaultProductionPartitionSizes {
		sizes[name] = size
	}
	for name, size := range w.PartitionSizes {
		sizes[name] = size
	}
	return sizes
}

func (w PartitionWriter) ResolveBlockName(part string, targetSlot Slot) (string, error) {
	if targetSlot != SlotA && targetSlot != SlotB {
		return "", fmt.Errorf("invalid target slot %d", targetSlot)
	}
	if part != "boot" && part != "rootfs" {
		return "", fmt.Errorf("unknown part %q", part)
	}
	targetSlotName, err := slotName(targetSlot)
	if err != nil {
		return "", err
	}
	return part + "_" + targetSlotName, nil
}

type writeProgressReporter struct {
	progress    func(WriteProgress)
	part        string
	blockName   string
	imagePath   string
	total       int64
	interval    time.Duration
	lastReport  time.Time
	nextPercent int64
}

func newWriteProgressReporter(progress func(WriteProgress), part string, blockName string, imagePath string, total int64, interval time.Duration) *writeProgressReporter {
	if interval <= 0 {
		interval = defaultProgressInterval
	}
	return &writeProgressReporter{
		progress:    progress,
		part:        part,
		blockName:   blockName,
		imagePath:   imagePath,
		total:       total,
		interval:    interval,
		lastReport:  time.Now(),
		nextPercent: 10,
	}
}

func (r *writeProgressReporter) maybeReport(bytes int64) {
	if r.progress == nil {
		return
	}
	now := time.Now()
	shouldReport := now.Sub(r.lastReport) >= r.interval
	if r.total > 0 {
		percent := bytes * 100 / r.total
		if percent >= r.nextPercent && percent < 100 {
			shouldReport = true
			for r.nextPercent <= percent {
				r.nextPercent += 10
			}
		}
	}
	if !shouldReport {
		return
	}
	r.lastReport = now
	reportWriteProgress(r.progress, r.part, r.blockName, r.imagePath, bytes, r.total, false)
}

func (r *writeProgressReporter) complete(bytes int64) {
	reportWriteProgress(r.progress, r.part, r.blockName, r.imagePath, bytes, r.total, true)
}

func reportWriteProgress(progress func(WriteProgress), part string, blockName string, imagePath string, bytes int64, total int64, complete bool) {
	if progress == nil {
		return
	}
	progress(WriteProgress{
		Part:      part,
		BlockName: blockName,
		ImagePath: imagePath,
		Bytes:     bytes,
		Total:     total,
		Complete:  complete,
	})
}
