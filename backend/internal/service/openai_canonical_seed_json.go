package service

import (
	"bytes"
	"io"
	"unicode"
)

// trimTrailingSpaceWriter 在流式写入哈希器时暂存末尾空白段，仅在后续出现非空白字符时才刷入底层 writer，
// 使流式哈希结果与 strings.TrimSpace(fullSeed) 对齐，且不在内存中拼接整段大字符串。
// 调用方每次 Write 传入完整的 UTF-8 片段，起始前缀已保证不含前导空白。
type trimTrailingSpaceWriter struct {
	dst     io.Writer
	pending []byte
}

func (w *trimTrailingSpaceWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	trimmed := bytes.TrimRightFunc(p, unicode.IsSpace)
	if len(trimmed) == 0 {
		w.pending = append(w.pending, p...)
		return len(p), nil
	}
	if len(w.pending) > 0 {
		if _, err := w.dst.Write(w.pending); err != nil {
			return 0, err
		}
		w.pending = w.pending[:0]
	}
	if _, err := w.dst.Write(trimmed); err != nil {
		return 0, err
	}
	if len(trimmed) < len(p) {
		w.pending = append(w.pending, p[len(trimmed):]...)
	}
	return len(p), nil
}
