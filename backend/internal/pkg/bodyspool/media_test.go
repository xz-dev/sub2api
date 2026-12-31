package bodyspool

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMediaWitness(t *testing.T) {
	raw := []byte(`{"image_url":"AAA\ud83d\ude80` + strings.Repeat(`\u0001\b\n\f\r\t\"\\\/\u0041雪<>&`+"\u2028", 8) + `end\t"}`)
	sp, sk := ingestBytes(t, testDir(t), raw, testOpts, nil)
	require.Equal(t, 1, sp.Blobs())
	_, n, err := sp.Reader(sk)
	require.NoError(t, err, string(sk))
	require.EqualValues(t, len(raw), n, "%s %+v", sk, sp.blobs)
	require.Equal(t, raw, splice(t, sp, sk))
	require.Equal(t, goRoundTrip(t, raw), splice(t, sp, goRoundTrip(t, sk)))
	r, _, err := sp.Reader(goRoundTrip(t, sk))
	require.NoError(t, err)
	var single bytes.Buffer
	var p [1]byte
	for {
		n, err := r.Read(p[:])
		written, writeErr := single.Write(p[:n])
		require.NoError(t, writeErr)
		require.Equal(t, n, written)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.Equal(t, goRoundTrip(t, raw), single.Bytes())
	compact := func(b []byte) []byte {
		out, err := json.Marshal(json.RawMessage(b))
		require.NoError(t, err)
		return out
	}
	require.Equal(t, compact(raw), splice(t, sp, compact(sk)))
	var got bytes.Buffer
	require.NoError(t, sp.WriteExpanded(&got, gjson.GetBytes(sk, "image_url").String()))
	require.Equal(t, gjson.GetBytes(raw, "image_url").String(), got.String())
	redacted, err := sp.Redact(sk, nil)
	require.NoError(t, err)
	require.True(t, json.Valid(redacted))
	require.NotContains(t, string(redacted), sp.nonce.Hex())
	_, _, err = sp.Reader(bytes.Replace(sk, []byte(rawWitness), nil, 1))
	require.ErrorIs(t, err, ErrMarkerUnresolved)
}

func TestMediaMarkerSavings(t *testing.T) {
	for _, extra := range []int{0, 1} {
		body := []byte(`{"image_url":"ABCD` + strings.Repeat("x", maxMediaMarker+extra-6) + `\u0041"}`)
		sp, sk := ingestBytes(t, testDir(t), body, testOpts, nil)
		require.Equal(t, extra, sp.Blobs())
		require.Equal(t, body, splice(t, sp, sk))
	}
}

func TestMediaPathsAndIdentity(t *testing.T) {
	value := `"data:,` + strings.Repeat("x", 180) + `\u0041"`
	body := []byte(`{"input":[{"type":"input_file","file_data":` + value + `},{"file_data":` + value + `,"type":"input_file"},{"type":"input_text","file_data":` + value + `}],"image_url":{"url":` + value + `},"source":[{"data":` + value + `}],"text":` + value + `,"prompt_cache_key":` + value + `,"client_metadata":{"session_id":` + value + `}}`)
	sp, sk := ingestBytes(t, testDir(t), body, Options{Threshold: 100, KeepPrefix: DefaultKeepPrefix}, nil)
	require.Equal(t, 2, sp.Blobs())
	for _, key := range []string{"input.0.file_data", "image_url.url"} {
		got := gjson.GetBytes(sk, key).String()
		require.True(t, sp.Contains(got))
		_, err := sp.CanonicalIdentitySize(got)
		require.ErrorIs(t, err, ErrMarkerUnresolved)
	}
	for _, key := range []string{"input.1.file_data", "input.2.file_data", "source.0.data", "text", "prompt_cache_key", "client_metadata.session_id"} {
		require.Equal(t, value, gjson.GetBytes(sk, key).Raw)
	}
	require.Equal(t, body, splice(t, sp, sk))
}

func TestUnsafeMediaStaysInline(t *testing.T) {
	for _, tail := range []string{`\uD800`, `\uDE00`, `\ud800\u0041`, `\u00xz`, `\q`, "\x00", "\xff", `\`} {
		body := []byte(`{"image_url":"` + strings.Repeat("x", 120) + tail + `"}`)
		sp, sk := ingestBytes(t, testDir(t), body, testOpts, nil)
		require.Zero(t, sp.Blobs())
		require.Equal(t, body, sk)
	}
}
