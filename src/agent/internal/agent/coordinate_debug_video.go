package agent

import (
	"net/http"
	"net/textproto"
	"strconv"

	"aico-agent/internal/agent/screenprovider"
)

func (s *Server) handleVideoPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if s.link().active() {
		s.serveIOSPage(w, true)
		return
	}
	_, _ = w.Write([]byte(videoPreviewHTML))
}

func videoFrameHeaders(meta *screenprovider.FrameMetadata, length int) textproto.MIMEHeader {
	headers := textproto.MIMEHeader{
		"Content-Type": {"image/jpeg"}, "Content-Length": {strconv.Itoa(length)},
		"X-Frame-Seq": {strconv.FormatUint(meta.Seq, 10)},
	}
	for name, value := range map[string]uint32{
		"Width": meta.Width, "Height": meta.Height, "Source-Width": meta.SourceWidth, "Source-Height": meta.SourceHeight,
		"Crop-X": meta.CropX, "Crop-Y": meta.CropY, "Crop-Width": meta.CropWidth, "Crop-Height": meta.CropHeight,
	} {
		headers.Set("X-Frame-"+name, strconv.FormatUint(uint64(value), 10))
	}
	if meta.PixelFormat == "h264" || meta.PixelFormat == "h265" {
		headers.Set("Content-Type", "video/"+meta.PixelFormat)
	}
	return headers
}
