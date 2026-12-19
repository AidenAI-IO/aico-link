//go:build linux

package mcu

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type serialPort struct {
	*os.File
	mu sync.Mutex
	fd int
}

func OpenSerial(path string) (io.ReadWriteCloser, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (io.ReadWriteCloser, error) { _ = unix.Close(fd); return nil, err }
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fail(err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCEXCL, 0); err != nil {
		return fail(err)
	}
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return fail(err)
	}
	t.Iflag = 0
	t.Oflag = 0
	t.Lflag = 0
	t.Cflag = unix.B115200 | unix.CS8 | unix.CREAD | unix.CLOCAL
	t.Ispeed = unix.B115200
	t.Ospeed = unix.B115200
	// An empty nonblocking read must return EAGAIN, not zero bytes (EOF).
	// os.File can then park the reader on the runtime poller until RX or Close.
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, t); err != nil {
		return fail(err)
	}
	file := os.NewFile(uintptr(fd), path)
	if err := file.SetReadDeadline(time.Time{}); err != nil {
		_ = unix.IoctlSetInt(fd, unix.TIOCNXCL, 0)
		_ = file.Close()
		return nil, err
	}
	return &serialPort{File: file, fd: fd}, nil
}
func (p *serialPort) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd < 0 {
		return nil
	}
	_ = unix.IoctlSetInt(p.fd, unix.TIOCNXCL, 0)
	err := p.File.Close()
	p.fd = -1
	return err
}
func (p *serialPort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd < 0 {
		return 0, io.ErrClosedPipe
	}
	written := 0
	deadline := time.Now().Add(20 * time.Millisecond)
	for written < len(b) {
		n, err := unix.Write(p.fd, b[written:])
		if n > 0 {
			written += n
		}
		if err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return written, err
		}
		if written == len(b) {
			return written, nil
		}
		if time.Now().After(deadline) {
			if written == 0 {
				return 0, ErrTransmitBusy
			}
			return written, errors.New("UART transmit deadline exceeded")
		}
		_, err = unix.Poll([]unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLOUT}}, 1)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return written, err
		}
	}
	return written, nil
}
func DrainSerial(port io.ReadWriteCloser) error {
	p, ok := port.(*serialPort)
	if !ok {
		return errors.New("not a UART")
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		if p.fd < 0 {
			p.mu.Unlock()
			return io.ErrClosedPipe
		}
		count, err := unix.IoctlGetInt(p.fd, unix.TIOCOUTQ)
		p.mu.Unlock()
		if err != nil {
			return err
		}
		if count == 0 {
			time.Sleep(20 * time.Millisecond)
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("UART drain deadline exceeded")
}
