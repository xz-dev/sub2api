package bodyspool

import (
	"bytes"
	"io"
	"math"
	"strconv"
	"strings"
	"unsafe"
)

// Reader returns the egress body for a (possibly rewritten) skeleton: each
// escaped marker is replaced by its blob, read from the spool with
// positional reads, so concurrent and repeated attempts are independent.
// The length is exact (for Content-Length). Every occurrence of the nonce
// tag must be a well-formed escaped marker with a known index; otherwise
// ErrMarkerUnresolved is returned and nothing may be sent.
func (s *Spool) Reader(skel []byte) (io.Reader, int64, error) {
	var parts []io.Reader
	var n int64
	err := s.walk(skel, false, func(lit []byte, b *blob, view mediaView) {
		if len(lit) > 0 {
			parts = append(parts, bytes.NewReader(lit))
			n += int64(len(lit))
		}
		if b != nil {
			r, size := s.section(b, view)
			parts = append(parts, r)
			n += size
		}
	})
	if err != nil {
		return nil, 0, err
	}
	return io.MultiReader(parts...), n, nil
}

func (s *Spool) section(b *blob, view mediaView) (io.Reader, int64) {
	n := b.end - b.off
	r := s.file.Section(b.off, n)
	if view == original {
		return r, n
	}
	return &mediaReader{src: r, view: view}, b.views[view]
}

// Contains reports whether text holds a marker of this spool.
func (s *Spool) Contains(text string) bool {
	return s != nil && strings.Contains(text, string(s.tag))
}

// CanonicalIdentitySize accepts only a decoded inline prefix and one terminal
// marker from this spool. Canonical blob bytes need no JSON transcoding.
func (s *Spool) CanonicalIdentitySize(text string) (int64, error) {
	prefix, marker, ok := strings.Cut(text, "\x00")
	if !ok || len(prefix) != DefaultKeepPrefix || !strings.HasPrefix(prefix, "data:") || s.Contains(prefix) {
		return 0, ErrMarkerUnresolved
	}
	// walk accepts at most ten index digits and emits an empty trailing run.
	if len(marker) > len(s.tag)+maxIndexDigits+1 {
		return 0, ErrMarkerUnresolved
	}
	var n int64
	err := s.walk([]byte(text[len(prefix):]), true, func(lit []byte, b *blob, _ mediaView) {
		if len(lit) != 0 || (b != nil && (n != 0 || b.views != nil)) {
			n = -1
		} else if b != nil {
			n = b.end - b.off
		}
	})
	if err != nil || n <= 0 || n > int64(math.MaxInt-len(prefix)) {
		return 0, ErrMarkerUnresolved
	}
	return int64(len(prefix)) + n, nil
}

// WriteExpanded writes text to w with every marker, escaped (\u0000…) or
// decoded (NUL…NUL, as in a Go string taken from the skeleton), replaced by
// its blob in the matching view. Used to
// hash or measure content exactly as the legacy path saw it.
func (s *Spool) WriteExpanded(w io.Writer, text string) error {
	var werr error
	// walk and io.Writer.Write only read the bytes: view text without a copy.
	err := s.walk(unsafe.Slice(unsafe.StringData(text), len(text)), true, func(lit []byte, b *blob, view mediaView) {
		if werr != nil {
			return
		}
		if len(lit) > 0 {
			_, werr = w.Write(lit)
		}
		if b != nil && werr == nil {
			r, _ := s.section(b, view)
			_, werr = io.Copy(w, r)
		}
	})
	if err != nil {
		return err
	}
	return werr
}

// walk splits src into literal runs and blobs. raw also accepts NUL-framed
// markers.
func (s *Spool) walk(src []byte, raw bool, emit func(lit []byte, b *blob, view mediaView)) error {
	i := 0
	for {
		j := bytes.Index(src[i:], s.tag)
		if j < 0 {
			emit(src[i:], nil, original)
			return nil
		}
		j += i
		var open, close string
		switch {
		case j-len(markerEsc) >= i && string(src[j-len(markerEsc):j]) == markerEsc && !oddBackslashes(src[:j-len(markerEsc)]):
			open, close = markerEsc, markerEsc
		case raw && j-1 >= i && src[j-1] == 0:
			open, close = "\x00", "\x00"
		default:
			return ErrMarkerUnresolved
		}
		k := j + len(s.tag)
		e := k
		for e < len(src) && e-k < maxIndexDigits && src[e] >= '0' && src[e] <= '9' {
			e++
		}
		idx, err := strconv.Atoi(string(src[k:e]))
		if err != nil || idx < 0 || idx >= len(s.blobs) {
			return ErrMarkerUnresolved
		}
		b := &s.blobs[idx]
		view := original
		if b.views != nil {
			var size int
			view, size, err = witness(src[e:], open == "\x00")
			if err != nil {
				return err
			}
			e += size
		}
		if !bytes.HasPrefix(src[e:], []byte(close)) {
			return ErrMarkerUnresolved
		}
		emit(src[i:j-len(open)], b, view)
		i = e + len(close)
	}
}

// oddBackslashes reports whether b ends in an odd run of backslashes, which
// means the following \u0000 was itself escaped by a rewrite.
func oddBackslashes(b []byte) bool {
	n := 0
	for i := len(b) - 1; i >= 0 && b[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// Redact returns a copy of skel for inspection outside the hop (content
// moderation and the security audit): every marker is replaced by
// "[spooled media: N bytes]", N being the blob's length, so no marker or
// nonce leaves the hop and all other bytes are unchanged. reserve is called
// with the copy's exact length before the copy is allocated.
func (s *Spool) Redact(skel []byte, reserve func(n int64) error) ([]byte, error) {
	var n int64
	err := s.walk(skel, false, func(lit []byte, b *blob, _ mediaView) {
		n += int64(len(lit))
		if b != nil {
			n += int64(len(appendPlaceholder(nil, b.end-b.off)))
		}
	})
	if err != nil {
		return nil, err
	}
	if reserve != nil {
		if err := reserve(n); err != nil {
			return nil, err
		}
	}
	out := make([]byte, 0, n)
	_ = s.walk(skel, false, func(lit []byte, b *blob, _ mediaView) {
		out = append(out, lit...)
		if b != nil {
			out = appendPlaceholder(out, b.end-b.off)
		}
	})
	return out, nil
}

func appendPlaceholder(dst []byte, n int64) []byte {
	dst = append(dst, "[spooled media: "...)
	dst = strconv.AppendInt(dst, n, 10)
	return append(dst, " bytes]"...)
}
