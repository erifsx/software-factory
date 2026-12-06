// Package redact scrubs secret values from strings and log streams.
package redact

import (
	"io"
	"sort"
	"strings"
	"sync"
)

const (
	mask   = "[REDACTED]"
	minLen = 4
)

// Redactor replaces registered secret values with [REDACTED].
type Redactor struct {
	mu     sync.Mutex
	values []string // sorted longest first
}

// New returns an empty Redactor.
func New() *Redactor { return &Redactor{} }

// Add registers a secret. Values shorter than 4 bytes are ignored.
func (r *Redactor) Add(secret string) {
	if len(secret) < minLen {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range r.values {
		if v == secret {
			return
		}
	}
	r.values = append(r.values, secret)
	sort.SliceStable(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

// String returns s with every registered value replaced, longest first.
func (r *Redactor) String(s string) string {
	r.mu.Lock()
	vals := append([]string(nil), r.values...)
	r.mu.Unlock()
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, mask)
	}
	return s
}

// Writer returns a line-buffered writer that redacts before writing to w.
// A partial line is held until a newline or Flush, so a secret split across
// writes is still caught. The result also has Flush() error.
func (r *Redactor) Writer(w io.Writer) io.Writer { return &writer{r: r, w: w} }

type writer struct {
	mu  sync.Mutex
	r   *Redactor
	w   io.Writer
	buf []byte
}

func (w *writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		line := string(w.buf[:i+1])
		w.buf = w.buf[i+1:]
		if _, err := io.WriteString(w.w, w.r.String(line)); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

// Flush writes any held partial line, redacted.
func (w *writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	s := string(w.buf)
	w.buf = nil
	_, err := io.WriteString(w.w, w.r.String(s))
	return err
}

// Close flushes the held line. It does not close the underlying writer.
func (w *writer) Close() error { return w.Flush() }
