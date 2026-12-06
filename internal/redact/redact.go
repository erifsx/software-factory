// Package redact scrubs secret values from strings and log streams.
package redact

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"sync"
)

const (
	mask   = "[REDACTED]"
	minLen = 4
	// maxHold is the longest partial line a Writer buffers before it emits
	// the safe prefix.
	maxHold = 64 << 10
)

// Redactor replaces registered secret values with [REDACTED].
type Redactor struct {
	mu     sync.Mutex
	values []string
	set    map[string]bool
	maxLen int
}

// New returns an empty Redactor.
func New() *Redactor { return &Redactor{set: map[string]bool{}} }

// Add registers a secret. Values shorter than 4 bytes are ignored silently
// (they would mask too much ordinary text). For a multi-line value, each line
// of at least 4 bytes is registered too (a PEM key is often logged line by
// line). The JSON-escaped form of the value and of each line is registered as
// well, so a secret embedded in a JSON string is still caught.
func (r *Redactor) Add(secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addLocked(secret)
	if strings.Contains(secret, "\n") {
		for _, line := range strings.Split(secret, "\n") {
			r.addLocked(strings.TrimSuffix(line, "\r"))
		}
	}
}

func (r *Redactor) addLocked(v string) {
	if len(v) < minLen {
		return
	}
	r.put(v)
	for _, esc := range []bool{true, false} {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(esc)
		if enc.Encode(v) != nil {
			continue
		}
		s := strings.TrimSuffix(b.String(), "\n")
		if len(s) >= 2 {
			if j := s[1 : len(s)-1]; j != v {
				r.put(j)
			}
		}
	}
}

func (r *Redactor) put(v string) {
	if r.set[v] {
		return
	}
	r.set[v] = true
	r.values = append(r.values, v)
	sort.SliceStable(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
	if len(v) > r.maxLen {
		r.maxLen = len(v)
	}
}

func (r *Redactor) snapshot() ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.values...), r.maxLen
}

type span struct{ start, end int }

// spans returns the merged match intervals of every value in s, so
// overlapping secrets are masked as one block.
func spans(s string, vals []string) []span {
	var all []span
	for _, v := range vals {
		for off := 0; ; {
			i := strings.Index(s[off:], v)
			if i < 0 {
				break
			}
			all = append(all, span{off + i, off + i + len(v)})
			off += i + 1
		}
	}
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	merged := all[:1]
	for _, sp := range all[1:] {
		last := &merged[len(merged)-1]
		if sp.start <= last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

func apply(s string, sps []span) string {
	if len(sps) == 0 {
		return s
	}
	var b strings.Builder
	pos := 0
	for _, sp := range sps {
		b.WriteString(s[pos:sp.start])
		b.WriteString(mask)
		pos = sp.end
	}
	b.WriteString(s[pos:])
	return b.String()
}

// String returns s with every registered value replaced. Matches are found on
// the original text and merged, so overlapping secrets never leave a fragment.
func (r *Redactor) String(s string) string {
	vals, _ := r.snapshot()
	return apply(s, spans(s, vals))
}

// Contains reports whether s holds any registered value, in any of its
// registered forms (whole, per line, JSON-escaped).
func (r *Redactor) Contains(s string) bool {
	vals, _ := r.snapshot()
	for _, v := range vals {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}

// Writer returns a redacting writer over w. It holds a partial line until a
// newline, Flush or Close, so a secret split across writes is caught. A
// partial line longer than 64 KiB is emitted, except for the trailing bytes
// that could still begin a secret.
func (r *Redactor) Writer(w io.Writer) *Writer { return &Writer{r: r, w: w} }

// Writer is a line-buffered redacting writer.
type Writer struct {
	mu  sync.Mutex
	r   *Redactor
	w   io.Writer
	buf []byte
}

// Write buffers p and writes out every complete line, redacted.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if i := bytes.LastIndexByte(w.buf, '\n'); i >= 0 {
		chunk := string(w.buf[:i+1])
		w.buf = append([]byte(nil), w.buf[i+1:]...)
		if err := w.emit(chunk); err != nil {
			return len(p), err
		}
	}
	for len(w.buf) > maxHold {
		vals, maxLen := w.r.snapshot()
		s := string(w.buf)
		cut := len(s) - (maxLen - 1)
		if maxLen == 0 {
			cut = len(s)
		}
		if cut <= 0 {
			break
		}
		sps := spans(s, vals)
		var keep []span
		for _, sp := range sps {
			if sp.start < cut && cut < sp.end {
				cut = sp.start
			}
		}
		for _, sp := range sps {
			if sp.end <= cut {
				keep = append(keep, sp)
			}
		}
		if cut <= 0 {
			break
		}
		out := apply(s[:cut], keep)
		w.buf = append([]byte(nil), w.buf[cut:]...)
		if _, err := io.WriteString(w.w, out); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (w *Writer) emit(chunk string) error {
	_, err := io.WriteString(w.w, w.r.String(chunk))
	return err
}

// Flush writes any held partial line, redacted.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	s := string(w.buf)
	w.buf = nil
	return w.emit(s)
}

// Close flushes the held line. It does not close the underlying writer.
func (w *Writer) Close() error { return w.Flush() }
