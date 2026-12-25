package agenttask

import (
	"context"
	"encoding/json"
	"sync"
)

// Preview is one result card. It travels in EventResult only, never in the
// task, its history or the finished event the foreground reads.
type Preview struct {
	Source string          `json:"source"`
	Title  string          `json:"title"`
	Data   json.RawMessage `json:"data"`
}

// PreviewBuffer collects one run's previews. Reading sensitive data drops the
// file preview, since a file could carry that data outside the conversation.
// That also holds for later runs of the task, which start with sensitive set.
type PreviewBuffer struct {
	mu        sync.Mutex
	sensitive bool
	rows      []Preview
}

type previewKey struct{}

func Previews(ctx context.Context) *PreviewBuffer {
	b, _ := ctx.Value(previewKey{}).(*PreviewBuffer)
	return b
}

// Record replaces the last query from this source rather than displaying each
// retry. A nil buffer, as in runs without a conversation, ignores the call.
func (b *PreviewBuffer) Record(source string, sensitive bool, rows ...Preview) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sensitive = b.sensitive || sensitive
	kept := b.rows[:0]
	for _, r := range b.rows {
		if r.Source != source && !(b.sensitive && r.Source == "finish") {
			kept = append(kept, r)
		}
	}
	b.rows = kept
	if source == "finish" && b.sensitive {
		return
	}
	for _, r := range rows {
		r.Source = source
		b.rows = append(b.rows, r)
	}
}

func (b *PreviewBuffer) snapshot() []Preview {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Preview(nil), b.rows...)
}

func (b *PreviewBuffer) isSensitive() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sensitive
}
