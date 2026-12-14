package securityaudit

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strings"
)

const (
	// promptInlineImagePlaceholder replaces a stripped base64 image payload.
	// The data URI header stays in place so nothing but verified image bytes
	// leaves the scan.
	promptInlineImagePlaceholder = "[image data omitted]"

	// promptInlineImageMinPayloadChars keeps short payloads in the scan. Only
	// large blobs threaten the shared audit deadline, and a short run of
	// base64-alphabet characters is cheap to scan as ordinary text.
	promptInlineImageMinPayloadChars = 256
)

// inlineImageDataURIPattern finds base64 image data URI candidates embedded in
// plain text, including the JSON-escaped form where "/" is written as "\/".
// Only the header is case-insensitive. The payload (group 1) is limited to the
// standard base64 alphabet with padding only at the end, so prose with spaces
// or punctuation is never captured.
var inlineImageDataURIPattern = regexp.MustCompile(
	`(?i:data:image(?:/|\\/)[a-z0-9][a-z0-9.+-]*(?:;[a-z0-9._+-]+=[a-z0-9._+-]*)*;base64,)[ \t\r\n]*((?:[A-Za-z0-9+/]|\\/)+={0,2})`,
)

// sanitizePromptAuditText prepares one extracted text segment for the prompt
// guard. A base64 payload is replaced by a placeholder only when it decodes,
// as a whole, to a complete PNG/JPEG/GIF/WEBP file (signature and trailer).
// Structured input_image parts are already skipped during extraction. The
// data URI header and everything that is not a verified image stays in the
// scan, and the text is never truncated: an over-long prompt keeps the
// existing fail-closed timeout path.
//
// Accepted residual: only the format signature and trailer are verified, not
// the inner structure. A sender can wrap base64-alphabet text (for example
// words joined by "+") in roughly 20 characters of forged framing and hide it
// from the guard. This is accepted because the sender controls the request
// anyway: instructions can already be base64-encoded or sent as structured
// images, which are not audited at all.
func sanitizePromptAuditText(value string) string {
	var out strings.Builder
	last := 0
	changed := false
	forEachVerifiedInlineImagePayload(value, func(payloadStart, payloadEnd int) bool {
		_, _ = out.WriteString(value[last:payloadStart])
		_, _ = out.WriteString(promptInlineImagePlaceholder)
		last = payloadEnd
		changed = true
		return true
	})
	if !changed {
		return value
	}
	_, _ = out.WriteString(value[last:])
	return out.String()
}

// appendSanitizedPromptAuditText is sanitizePromptAuditText written directly
// into dst. Extraction uses it to fill the segment arena: besides that one
// kept copy, neither the payload nor the sanitized text is materialized.
func appendSanitizedPromptAuditText(dst []byte, value string) []byte {
	last := 0
	changed := false
	forEachVerifiedInlineImagePayload(value, func(payloadStart, payloadEnd int) bool {
		dst = append(dst, value[last:payloadStart]...)
		dst = append(dst, promptInlineImagePlaceholder...)
		last = payloadEnd
		changed = true
		return true
	})
	if !changed {
		return append(dst, value...)
	}
	return append(dst, value[last:]...)
}

// sanitizedPromptAuditTextLen is len(sanitizePromptAuditText(value)), without
// building the sanitized text.
func sanitizedPromptAuditTextLen(value string) int {
	length := len(value)
	forEachVerifiedInlineImagePayload(value, func(payloadStart, payloadEnd int) bool {
		length -= payloadEnd - payloadStart - len(promptInlineImagePlaceholder)
		return true
	})
	return length
}

// forEachVerifiedInlineImagePayload calls fn with each base64 payload range
// verified as a complete image. Matches are non-overlapping in the same order
// as regexp FindAll; unverified candidates remain visible to later matches in
// exactly the same way. Only one fixed-size match is held at a time.
func forEachVerifiedInlineImagePayload(value string, fn func(payloadStart, payloadEnd int) bool) {
	if value == "" || !containsASCIIInsensitive(value, ";base64,") {
		return
	}
	searchFrom := 0
	for searchFrom <= len(value) {
		match := inlineImageDataURIPattern.FindStringSubmatchIndex(value[searchFrom:])
		if match == nil {
			return
		}
		matchEnd := searchFrom + match[1]
		payloadStart, payloadEnd := searchFrom+match[2], searchFrom+match[3]
		if payloadStart >= 0 && inlineBase64PayloadIsImage(value[payloadStart:payloadEnd]) {
			if !fn(payloadStart, payloadEnd) {
				return
			}
		}
		if matchEnd <= searchFrom { // the pattern cannot match empty; defensive progress
			searchFrom++
		} else {
			searchFrom = matchEnd
		}
	}
}

func containsASCIIInsensitive(value, lowerASCII string) bool {
	if len(value) < len(lowerASCII) {
		return false
	}
	for i := 0; i+len(lowerASCII) <= len(value); i++ {
		if asciiEqualFold(value[i:i+len(lowerASCII)], lowerASCII) {
			return true
		}
	}
	return false
}

// inlineBase64PayloadIsImage strictly decodes the whole payload and requires a
// binary raster image framed by its format signature and trailer. Text-based
// formats such as SVG are deliberately excluded: their decoded content is
// readable markup and must stay in the audit scan. The decoder keeps only the
// head, a short ring tail and the length, so a multi-MB image payload is
// verified without a multi-MB copy.
func inlineBase64PayloadIsImage(payload string) bool {
	if len(payload) < promptInlineImageMinPayloadChars {
		return false
	}
	var decoded inlineImageDecodeObserver
	if !decodeInlineBase64Payload(payload, &decoded) {
		return false
	}
	return decoded.isImage()
}

type inlineImageDecodeObserver struct {
	head     [12]byte
	headLen  int
	tail     [12]byte
	tailNext int
	tailLen  int
	total    int64
}

func (o *inlineImageDecodeObserver) writeByte(b byte) {
	if o.headLen < len(o.head) {
		o.head[o.headLen] = b
		o.headLen++
	}
	o.tail[o.tailNext] = b
	o.tailNext = (o.tailNext + 1) % len(o.tail)
	if o.tailLen < len(o.tail) {
		o.tailLen++
	}
	o.total++
}

func (o *inlineImageDecodeObserver) tailByteFromEnd(n int) byte {
	index := o.tailNext - n
	for index < 0 {
		index += len(o.tail)
	}
	return o.tail[index]
}

func (o *inlineImageDecodeObserver) hasTailSuffix(want []byte) bool {
	if o.tailLen < len(want) {
		return false
	}
	for i, b := range want {
		if o.tailByteFromEnd(len(want)-i) != b {
			return false
		}
	}
	return true
}

func (o *inlineImageDecodeObserver) isImage() bool {
	head := o.head[:o.headLen]
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return o.hasTailSuffix([]byte("IEND\xaeB`\x82"))
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return o.hasTailSuffix([]byte{0xff, 0xd9})
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return o.tailLen >= 1 && o.tailByteFromEnd(1) == 0x3b
	case len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return int64(binary.LittleEndian.Uint32(head[4:8])) == o.total-8
	default:
		return false
	}
}

func nextInlineBase64PayloadChar(payload string, index int) (byte, int, bool) {
	if index >= len(payload) {
		return 0, index, false
	}
	if payload[index] == '\\' {
		if index+1 >= len(payload) || payload[index+1] != '/' {
			return 0, index, false
		}
		return '/', index + 2, true
	}
	return payload[index], index + 1, true
}

func inlineBase64Value(c byte) (int, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A'), true
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26, true
	case c >= '0' && c <= '9':
		return int(c-'0') + 52, true
	case c == '+':
		return 62, true
	case c == '/':
		return 63, true
	default:
		return 0, false
	}
}

// decodeInlineBase64Payload is base64.StdEncoding.Strict().DecodeString after
// unescaping `\/`, streaming into out. The input length must be a multiple of
// four, padding may only end the final quantum, and Strict's trailing padding
// bits must be zero.
func decodeInlineBase64Payload(payload string, out *inlineImageDecodeObserver) bool {
	logicalLen := 0
	for index := 0; index < len(payload); {
		_, next, ok := nextInlineBase64PayloadChar(payload, index)
		if !ok {
			return false
		}
		logicalLen++
		index = next
	}
	if logicalLen == 0 || logicalLen%4 != 0 {
		return false
	}

	for index := 0; index < len(payload); {
		var chars [4]byte
		var values [4]int
		for i := 0; i < 4; i++ {
			c, next, ok := nextInlineBase64PayloadChar(payload, index)
			if !ok {
				return false
			}
			index = next
			chars[i] = c
			if c != '=' {
				value, valid := inlineBase64Value(c)
				if !valid {
					return false
				}
				values[i] = value
			}
		}

		padding := 0
		if chars[3] == '=' {
			padding = 1
			if chars[2] == '=' {
				padding = 2
			}
		}
		if chars[0] == '=' || chars[1] == '=' || (chars[2] == '=' && chars[3] != '=') {
			return false
		}
		if padding > 0 && index != len(payload) {
			return false
		}
		if padding == 1 && values[2]&0x3 != 0 {
			return false
		}
		if padding == 2 && values[1]&0xf != 0 {
			return false
		}

		quantum := values[0]<<18 | values[1]<<12 | values[2]<<6 | values[3]
		out.writeByte(byte(quantum >> 16))
		if padding < 2 {
			out.writeByte(byte(quantum >> 8))
		}
		if padding < 1 {
			out.writeByte(byte(quantum))
		}
	}
	return true
}
