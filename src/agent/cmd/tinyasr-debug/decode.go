package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const decodeTimeout = 60 * time.Second

type token struct {
	MS   int64  `json:"ms"`
	Text string `json:"text"`
}

type result struct {
	Transcript string   `json:"transcript"`
	Tokens     []token  `json:"tokens,omitempty"`
	Backend    string   `json:"backend,omitempty"`
	AudioS     *float64 `json:"audio_s,omitempty"`
	LoadS      *float64 `json:"load_s,omitempty"`
	DecodeS    *float64 `json:"decode_s,omitempty"`
	RTF        *float64 `json:"rtf,omitempty"`
	PeakKiB    int64    `json:"peak_kib,omitempty"`
	WallMS     int64    `json:"wall_ms"`
	Contexts   int      `json:"contexts,omitempty"`
	CPULayers  int      `json:"cpu_layers,omitempty"`
	CPULayerMS int      `json:"cpu_layers_ms,omitempty"`
	Frontend   string   `json:"frontend,omitempty"`
	Joiner     string   `json:"joiner,omitempty"`
	FrontendMS int      `json:"frontend_ms,omitempty"`
	LayersMS   int      `json:"layers_ms,omitempty"`
	CMAKiB     int      `json:"cma_kib,omitempty"`
}

// The server serializes attempts. A failed or canceled exchange invalidates
// both pipes, so the next attempt must start a fresh worker.
type decoder struct {
	path string
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Reader
}

func (d *decoder) close() {
	if d.cmd != nil {
		_ = d.in.Close()
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
		d.cmd = nil
	}
}

func (d *decoder) start(ctx context.Context) error {
	if d.cmd != nil {
		return nil
	}
	cmd := exec.Command(d.path, "--serve")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	d.cmd, d.in, d.out = cmd, in, bufio.NewReader(out)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	line, err := d.out.ReadString('\n')
	if !stop() || err != nil || line != "READY\n" {
		d.close()
		return errors.New("TinyASR could not start. Check the helper, weights and available CMA.")
	}
	return nil
}

func (d *decoder) decode(parent context.Context, samples []int16, more bool) (result, error) {
	ctx, cancel := context.WithTimeout(parent, decodeTimeout)
	defer cancel()
	if err := d.start(ctx); err != nil {
		return result{}, err
	}
	pcm := make([]byte, 4+2*len(samples))
	header := uint32(len(pcm) - 4)
	if more {
		header |= 1 << 31
	}
	binary.LittleEndian.PutUint32(pcm, header)
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[4+2*i:], uint16(sample))
	}
	process := d.cmd.Process
	stop := context.AfterFunc(ctx, func() { _ = process.Kill() })
	start := time.Now()
	_, err := d.in.Write(pcm)
	var fields [2][]byte
	for i := range fields {
		if err != nil {
			break
		}
		var n uint32
		if err = binary.Read(d.out, binary.LittleEndian, &n); err != nil {
			break
		}
		if n > 1<<20 {
			err = errors.New("invalid TinyASR response length")
			break
		}
		fields[i] = make([]byte, n)
		_, err = io.ReadFull(d.out, fields[i])
	}
	if !stop() || err != nil {
		d.close()
		if ctx.Err() != nil {
			return result{}, ctx.Err()
		}
		return result{}, fmt.Errorf("TinyASR helper failed: %w", err)
	}
	out := parseResult(fields[0], fields[1])
	out.WallMS = time.Since(start).Milliseconds()
	return out, nil
}

func parseResult(stdout, stderr []byte) result {
	out := result{Transcript: strings.TrimRight(string(stdout), "\r\n")}
	lines := bufio.NewScanner(bytes.NewReader(stderr))
	for lines.Scan() {
		line := strings.TrimLeft(lines.Text(), " \t")
		switch {
		case strings.HasPrefix(line, "token "):
			ms, piece, ok := strings.Cut(strings.TrimLeft(line[len("token "):], " \t"), " ")
			if n, err := strconv.ParseInt(ms, 10, 64); ok && err == nil && n >= 0 && piece != "" {
				out.Tokens = append(out.Tokens, token{MS: n, Text: piece})
			}
		case strings.HasPrefix(line, "VmHWM:"):
			fields := strings.Fields(line[len("VmHWM:"):])
			if len(fields) == 2 && fields[1] == "kB" {
				if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil && n > 0 {
					out.PeakKiB = n
				}
			}
		case strings.TrimSpace(line) == "backend=rknn":
			out.Backend = "rknn"
		case strings.TrimSpace(line) == "backend=cpu":
			out.Backend = "cpu"
		case line == "frontend=rknn", line == "frontend=cpu":
			out.Frontend = strings.TrimPrefix(line, "frontend=")
		case line == "joiner=cpu":
			out.Joiner = "CPU"
		case strings.HasPrefix(line, "joiner=rknn "):
			var calls, rechecks int
			if n, _ := fmt.Sscanf(line, "joiner=rknn calls=%d rechecks=%d", &calls, &rechecks); n == 2 && rechecks >= 0 && calls >= rechecks {
				out.Joiner = fmt.Sprintf("RKNN · %d/%d CPU rechecks", rechecks, calls)
			}
		case strings.HasPrefix(line, "contexts="):
			var before, peak, bind int
			if n, _ := fmt.Sscanf(line, "contexts=%d cma_before_kib=%d cma_peak_kib=%d frontend_ms=%d bind_ms=%d layers_ms=%d",
				&out.Contexts, &before, &peak, &out.FrontendMS, &bind, &out.LayersMS); n == 6 {
				out.CMAKiB = peak - before
			}
		case strings.HasPrefix(line, "cpu_layers="):
			var count, ms int
			if n, _ := fmt.Sscanf(line, "cpu_layers=%d cpu_layers_ms=%d", &count, &ms); n == 2 && count > 0 && ms >= 0 {
				out.CPULayers, out.CPULayerMS = count, ms
			}
		case strings.HasPrefix(line, "audio="):
			for _, field := range strings.Fields(line) {
				key, value, _ := strings.Cut(field, "=")
				switch key {
				case "audio":
					out.AudioS = parseNumber(strings.TrimSuffix(value, "s"))
				case "load":
					out.LoadS = parseNumber(strings.TrimSuffix(value, "s"))
				case "decode":
					out.DecodeS = parseNumber(strings.TrimSuffix(value, "s"))
				case "RTF":
					out.RTF = parseNumber(value)
				}
			}
		}
	}
	return out
}

func parseNumber(value string) *float64 {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	return &n
}
