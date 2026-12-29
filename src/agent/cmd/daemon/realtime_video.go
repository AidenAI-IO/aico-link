package main

import (
	"context"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/logging"
)

// Keep frame-service backpressure off the microphone and delegation loop.
// The returned stop waits for the socket to close before provider rotation.
func startRealtimeScreenVideo(parent context.Context, socket string, sender realtimevoice.VideoSender, commentary realtimevoice.CommentarySender, input *agent.SkydiveInput) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if input != nil {
			defer input.Close()
		}
		const fps = 5
		const bitrate = 2_000_000
		var previous uint64
		err := screenprovider.NewFrameService(socket).StreamH264(ctx, fps, bitrate, func(meta *screenprovider.FrameMetadata, unit []byte) error {
			duration := time.Second / fps
			if previous != 0 {
				if meta.CaptureTSNS <= previous {
					return screenprovider.ErrInvalidVideoFrame
				}
				duration = time.Duration(meta.CaptureTSNS - previous)
			}
			previous = meta.CaptureTSNS
			if err := sender.SendVideo(ctx, unit, duration); err != nil {
				return err
			}
			if input != nil {
				input.ObserveFrame(meta)
			}
			return nil
		})
		if ctx.Err() == nil {
			logging.Warnf("agent", "realtime", "Screen video stopped; continuing with voice: %v", err)
			if commentary != nil {
				_, _ = commentary.SendCommentary(ctx, "Live screen video is unavailable. Do not rely on earlier frames. Delegate any screen inspection.", "in_progress", "")
			}
		}
	}()
	return func() { cancel(); <-done }
}
