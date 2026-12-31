package bodyspool

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"io"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The escaped A distinguishes a raw copy from a decoded string. The HTML
// characters distinguish encoding/json's two escaping modes, including a
// RawMessage compacted with EscapeHTML. Each occurrence carries its own view.
const (
	rawWitness     = `\u0041<>&`
	htmlWitness    = `\u003c\u003e\u0026`
	maxIndexDigits = 10
	maxMediaMarker = 2*len(markerEsc) + len(markerPrefix) + 2*NonceBytes + 1 + maxIndexDigits + len(`\u0041`+htmlWitness)
)

type mediaView int

const (
	original mediaView = iota
	compactHTML
	plainJSON
	htmlJSON
	decoded
)

type viewSizes [decoded + 1]int64

func witness(src []byte, nul bool) (mediaView, int, error) {
	if nul {
		if bytes.HasPrefix(src, []byte(`A<>&`)) {
			return decoded, len(`A<>&`), nil
		}
	} else {
		for view, text := range [...]string{rawWitness, `\u0041` + htmlWitness, `A<>&`, `A` + htmlWitness} {
			if bytes.HasPrefix(src, []byte(text)) {
				return mediaView(view), len(text), nil
			}
		}
	}
	return 0, 0, ErrMarkerUnresolved
}

// unit reads one complete scalar, never hiding malformed escapes, invalid
// UTF-8 or unpaired surrogates from the original parser. The returned slice
// is valid until the next call.
func unit(r *bufio.Reader) ([]byte, rune, error) {
	p, err := r.Peek(12) // longest unit: two escaped UTF-16 code units
	if len(p) == 0 || (err != nil && err != io.EOF) {
		return nil, 0, err
	}
	c, n := utf8.DecodeRune(p)
	if c < ' ' || c == '"' || (c == utf8.RuneError && n == 1) {
		return nil, 0, io.ErrUnexpectedEOF
	}
	if c == '\\' {
		if len(p) < 2 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n = 2
		switch p[1] {
		case 'u':
			c = codeUnit(p)
			n = 6
			if utf16.IsSurrogate(c) {
				c = utf16.DecodeRune(c, codeUnit(p[6:]))
				if c == utf8.RuneError {
					return nil, 0, io.ErrUnexpectedEOF
				}
				n = 12
			}
			if c < 0 {
				return nil, 0, io.ErrUnexpectedEOF
			}
		default:
			i := bytes.IndexByte([]byte(`"\/bfnrt`), p[1])
			if i < 0 {
				return nil, 0, io.ErrUnexpectedEOF
			}
			c = rune("\"\\/\b\f\n\r\t"[i])
		}
	}
	_, _ = r.Discard(n)
	return p[:n], c, nil
}

func codeUnit(p []byte) rune {
	if len(p) < 6 || p[0] != '\\' || p[1] != 'u' {
		return -1
	}
	var pair [2]byte
	if _, err := hex.Decode(pair[:], p[2:6]); err != nil {
		return -1
	}
	return rune(pair[0])<<8 | rune(pair[1])
}

func (v mediaView) appendUnit(dst, raw []byte, c rune) []byte {
	if v == decoded {
		return utf8.AppendRune(dst, c)
	}
	if v == compactHTML && raw[0] == '\\' {
		return append(dst, raw...)
	}
	if v == htmlJSON || v == compactHTML {
		switch c {
		case '<':
			return append(dst, `\u003c`...)
		case '>':
			return append(dst, `\u003e`...)
		case '&':
			return append(dst, `\u0026`...)
		}
	}
	switch c {
	case '\u2028':
		return append(dst, `\u2028`...)
	case '\u2029':
		return append(dst, `\u2029`...)
	case '"', '\\':
		return append(dst, '\\', byte(c))
	}
	if c < ' ' {
		if i := bytes.IndexByte([]byte("\b\f\n\r\t"), byte(c)); i >= 0 {
			return append(dst, '\\', "bfnrt"[i])
		}
		const digits = "0123456789abcdef"
		return append(dst, '\\', 'u', '0', '0', digits[c>>4], digits[c&15])
	}
	return utf8.AppendRune(dst, c)
}

// measureMedia retains leading and trailing whitespace for TrimSpace users,
// and only cuts at scalar boundaries. No decoded copy is held or written.
func (in *ingest) measureMedia(b *blob) (bool, error) {
	if b.end-b.off <= int64(maxMediaMarker) {
		return false, nil
	}
	r := bufio.NewReader(in.sp.file.Section(in.strStart, b.end-in.strStart))
	var sizes, kept viewSizes
	var scratch [12]byte
	pos, last := in.strStart, in.strStart
	leading := true
	for pos < b.end {
		raw, c, err := unit(r)
		if err == io.ErrUnexpectedEOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		pos += int64(len(raw))
		space := unicode.IsSpace(c)
		if pos-int64(len(raw)) < b.off || (leading && space) {
			b.off = max(b.off, pos)
			leading = leading && space
			continue
		}
		leading = false
		for v := compactHTML; v <= decoded; v++ {
			sizes[v] += int64(len(v.appendUnit(scratch[:0], raw, c)))
		}
		if !space {
			last, kept = pos, sizes
		}
	}
	if last-b.off <= int64(maxMediaMarker) {
		return false, nil
	}
	b.end, b.views = last, &kept
	return true, nil
}

// A fresh positional section per occurrence keeps retries independent. The
// read buffer is allocated only when this occurrence is actually consumed.
type mediaReader struct {
	src     io.Reader
	view    mediaView
	r       *bufio.Reader
	buf     [12]byte
	pending []byte
}

func (r *mediaReader) Read(p []byte) (int, error) {
	if r.r == nil {
		r.r = bufio.NewReader(r.src)
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	for n < len(p) {
		raw, c, err := unit(r.r)
		if err != nil {
			return n, err
		}
		if len(p)-n >= len(r.buf) {
			n += len(r.view.appendUnit(p[n:n], raw, c))
		} else {
			tail := r.view.appendUnit(r.buf[:0], raw, c)
			m := copy(p[n:], tail)
			n += m
			r.pending = tail[m:]
		}
	}
	return n, nil
}
