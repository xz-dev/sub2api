package handler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/bodyspool"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Large-request-capacity ingest (design D2-D4, task 7.2), behind
// gateway.body_spool.enabled. It runs before any stage reads the body: the
// BodySpoolIngest middleware in production, and again (as a no-op once
// done) from the Responses handler's body read.
//
//   - A ticket lease is taken before any byte is read; a body of 64 MiB or
//     more without a ticket, or without a ledger, gets 503
//     capacity_ticket_missing.
//   - Covered paths (bare /v1/responses, /responses, /backend-api/codex/
//     responses of an OpenAI group) spool tier-A media and hand on the
//     skeleton; inline bytes above S get 413.
//   - Every other POST, and every body with a Content-Encoding, is a
//     fallback path: above L it gets a 413 naming the path and L. An
//     encoded body is decoded as it streams; L and k_path apply to its
//     decoded bytes.
//   - The memory charge snapshots the working set before any byte is read
//     and charges k x the real inline (or fallback) bytes in 4 KiB granules,
//     each before its bytes are allocated, against that snapshot. Every
//     request pays its first granule (and, on covered paths, the ingest's
//     32 KiB read buffer) before reading; there is no larger minimum.
//   - Up front, before reading: the ticketed k_mem x N + P_h; on covered
//     paths with a Content-Length of at least 1 MiB, the worst case
//     k_skel x min(N, S) (the skeleton is then preallocated); on fallback
//     paths with a Content-Length, k_path x N (the whole body is read into
//     one buffer, so that is its real size). The charge is released when
//     the handler chain returns.
//   - A memory 503 carries the request's need as limit_bytes
//     (bodyspool.InsufficientMemoryError.Need): the whole up-front charge
//     when it is refused, or, for a body charged as its bytes arrive
//     (chunked, a small covered body, a Content-Encoding body), the bytes
//     charged so far plus the refused step. That is a lower bound: the
//     total of a chunked body is unknown until it ends.

const bodySpoolHop = "sub2api"

// bodySpoolUpfrontMin: a covered body with a Content-Length of at least this
// is charged its worst case once, before reading. Smaller and chunked
// bodies are charged as their bytes arrive.
const bodySpoolUpfrontMin = 1 << 20

type bodySpoolRuntime struct {
	cfg   config.GatewayBodySpoolConfig
	cap   int64
	dir   *bodyspool.Dir
	meter *bodyspool.Meter
	err   error
}

var bodySpoolRuntimes sync.Map // *config.Config -> *bodySpoolRuntime

func bodySpoolRuntimeFor(cfg *config.Config) *bodySpoolRuntime {
	if cfg == nil || !cfg.Gateway.BodySpool.Enabled {
		return nil
	}
	if v, ok := bodySpoolRuntimes.Load(cfg); ok {
		if rt, ok := v.(*bodySpoolRuntime); ok {
			return rt
		}
	}
	rt := &bodySpoolRuntime{cfg: cfg.Gateway.BodySpool.Effective(), cap: gatewayMaxBodySize(cfg)}
	if rt.dir, rt.err = bodyspool.OpenDir(rt.cfg.Dir, rt.cfg.DiskReserve); rt.err == nil {
		// One meter per cgroup in the process: the async prompt audit worker
		// charges the same budget (securityaudit.MemoryBudget).
		rt.meter, rt.err = bodyspool.SharedMeter(rt.cfg.CgroupDir)
	}
	v, _ := bodySpoolRuntimes.LoadOrStore(cfg, rt)
	if stored, ok := v.(*bodySpoolRuntime); ok {
		return stored
	}
	return rt
}

const bodySpoolStateKey = "large_request_body_spool_state"

// bodySpoolState is one request's spool, lease and charge.
type bodySpoolState struct {
	file     *bodyspool.File // the spool file from creation on, so a panic frees it
	spool    *bodyspool.Spool
	lease    *bodyspool.Lease
	charge   *bodyspool.Charge
	released bool
	// covered: the charge is k_skel × the inline bytes, an envelope measured
	// with the prompt guard on. Fallback paths (k_path) have no such
	// envelope, so the guard's decode is charged on top (chargeGuardDecode).
	covered bool
	// kConv is the request's k_conv, from its charge class (kConvClasses).
	kConv float64
	// chargedAtRelease is the charge's size when it was released; it tells
	// ReleaseLargeRequestState whether this was a large request.
	chargedAtRelease int64
}

// releaseRequestBodySpool closes the spool and drops the lease and the
// charge. Idempotent; the handler and the middleware both call it.
func releaseRequestBodySpool(c *gin.Context) {
	v, ok := c.Get(bodySpoolStateKey)
	if !ok {
		return
	}
	st, ok := v.(*bodySpoolState)
	if !ok || st.released {
		return
	}
	st.released = true
	clearPendingAccountModeration(c)
	if st.spool != nil {
		service.SetRequestIdentityCharge(c, nil)
		_ = st.spool.Close()
	}
	if st.file != nil {
		_ = st.file.Close() // idempotent
	}
	st.lease.Release()
	if st.charge != nil {
		st.chargedAtRelease = st.charge.Bytes()
	}
	st.charge.Release()
}

// ReleaseLargeRequestState must be the outermost gateway middleware (inside
// only Recovery). gin keeps a finished request's Context in a sync.Pool until
// another request reuses it, so its Keys (this state, parsed copies of the
// body) and its Request (the skeleton as Body, the spool in the request
// context) stayed reachable after the request: one GC after a 16 MiB text
// request the live heap was still 41 MiB, and 25 MiB only after a second GC
// emptied the pool's victim cache. After a request whose charge was at least
// bodyspool.ReclaimAfterRelease, once every middleware has returned, it drops
// those references and returns the freed heap to the OS. Smaller requests
// are left as they are.
func ReleaseLargeRequestState(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		v, ok := c.Get(bodySpoolStateKey)
		if !ok {
			return
		}
		st, ok := v.(*bodySpoolState)
		if !ok || !st.released || st.chargedAtRelease < bodyspool.ReclaimAfterRelease {
			return
		}
		if c.Request != nil {
			r := c.Request.WithContext(context.Background())
			r.Body, r.GetBody = http.NoBody, nil
			c.Request = r
		}
		c.Keys = nil
		if rt := bodySpoolRuntimeFor(cfg); rt != nil && rt.meter != nil {
			rt.meter.ReclaimReleased()
		}
	}
}

// BodySpoolIngest is the production entry: it must run before any
// middleware that reads the body.
func BodySpoolIngest(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, done := c.Get(bodySpoolStateKey); !done {
			// Deferred before the ingest, so a panic in it still frees the
			// charge, the lease and the spool.
			defer releaseRequestBodySpool(c)
		}
		if !ingestRequestBody(c, cfg) {
			c.Abort()
			return
		}
		c.Next()
	}
}

type capacityRefusal struct {
	status        int
	code, message string
	// limitBytes, when > 0, is sent as limit_bytes: the exceeded byte limit
	// of a 413, or the bytes a memory 503 needed (design, visible to clients).
	limitBytes int64
}

func capacityRefusalOnResponsesStream(c *gin.Context) bool {
	if !inboundIsResponses(c) {
		return false
	}
	// Stop the compact heartbeat before checking whether it committed the headers.
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		return true
	}
	if !c.Writer.Written() {
		return false
	}
	mediaType, _, _ := mime.ParseMediaType(c.Writer.Header().Get("Content-Type"))
	return mediaType == "text/event-stream"
}

func writeCapacityRefusal(c *gin.Context, r *capacityRefusal) {
	typ := "server_error"
	if r.status < http.StatusInternalServerError {
		typ = "invalid_request_error"
	}
	includeLimit := r.limitBytes > 0 || r.status == http.StatusRequestEntityTooLarge
	if capacityRefusalOnResponsesStream(c) {
		c.Abort()
		if service.IsResponseCommitted(c) {
			return
		}
		service.MarkResponseCommitted(c)
		service.MarkOpsStreamError(c, typ, r.message, r.status)
		failure := responsesFailedError{Code: r.code, Message: r.message, Hop: bodySpoolHop}
		if includeLimit {
			failure.LimitBytes = &r.limitBytes
		}
		writeResponsesFailedEvent(c, failure)
		return
	}
	service.MarkResponseCommitted(c)
	body := gin.H{"type": typ, "code": r.code, "hop": bodySpoolHop, "message": r.message}
	if includeLimit {
		body["limit_bytes"] = r.limitBytes
	}
	c.AbortWithStatusJSON(r.status, gin.H{"error": body})
}

// tooLarge is the named 413 for a body above limit bytes.
func tooLarge(limit int64, format string, args ...any) *capacityRefusal {
	return &capacityRefusal{http.StatusRequestEntityTooLarge, "request_too_large", bodySpoolHop + ": " + fmt.Sprintf(format, args...), limit}
}

// refusalFor maps an ingest error to its explicit HTTP refusal.
func refusalFor(err error, inlineLimit int64) *capacityRefusal {
	var lim *bodyspool.InlineLimitError
	var mem *bodyspool.InsufficientMemoryError
	var tick *bodyspool.TicketError
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &lim):
		return tooLarge(inlineLimit, "inline bytes exceed the %d-byte inline-bytes limit (media is spooled, text is not)", inlineLimit)
	case errors.As(err, &mem):
		return &capacityRefusal{http.StatusServiceUnavailable, bodyspool.CodeInsufficientMemory, bodySpoolHop + ": " + mem.Error(), mem.Need}
	case errors.As(err, &tick):
		return &capacityRefusal{http.StatusServiceUnavailable, tick.Code, bodySpoolHop + ": " + tick.Error(), 0}
	case errors.Is(err, bodyspool.ErrInsufficientStorage):
		return &capacityRefusal{http.StatusInsufficientStorage, "insufficient_storage", bodySpoolHop + ": " + err.Error(), 0}
	case errors.Is(err, bodyspool.ErrMarkerCollision):
		return &capacityRefusal{http.StatusInternalServerError, "marker_collision", bodySpoolHop + ": " + err.Error(), 0}
	case errors.As(err, &maxErr):
		return tooLarge(maxErr.Limit, "body exceeds the %d-byte request limit", maxErr.Limit)
	}
	return &capacityRefusal{http.StatusBadRequest, "invalid_request_error", "Failed to read request body", 0}
}

func isBodySpoolCoveredRequest(c *gin.Context) bool {
	if !isBareOpenAIResponsesPath(c) {
		return false
	}
	if requestContentEncoding(c) != "" {
		return false
	}
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	return ok && apiKey != nil && apiKey.Group != nil && apiKey.Group.Platform == service.PlatformOpenAI
}

// readPrereadBody marks c's body as already read (fallback path).
func readPrereadBody(c *gin.Context) ([]byte, error) {
	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		return nil, err
	}
	c.Request.Body = pkghttputil.NewPrereadBody(body)
	c.Request.ContentLength = int64(len(body))
	return body, nil
}

// ingestRequestBody prepares c's body. It returns false after writing an
// explicit refusal; the caller must stop.
func ingestRequestBody(c *gin.Context, cfg *config.Config) bool {
	rt := bodySpoolRuntimeFor(cfg)
	if rt == nil || c.Request == nil || c.Request.Method != http.MethodPost || c.Request.Body == nil {
		return true
	}
	if _, done := c.Get(bodySpoolStateKey); done {
		return true
	}
	if rt.err != nil {
		writeCapacityRefusal(c, &capacityRefusal{http.StatusInternalServerError, "body_spool_misconfigured", bodySpoolHop + ": " + rt.err.Error(), 0})
		return false
	}
	charge, err := rt.meter.NewCharge() // before any byte of this request exists
	if err != nil {
		writeCapacityRefusal(c, &capacityRefusal{http.StatusInternalServerError, "body_spool_misconfigured", bodySpoolHop + ": " + err.Error(), 0})
		return false
	}
	st := &bodySpoolState{charge: charge}
	c.Set(bodySpoolStateKey, st)
	fail := func(r *capacityRefusal) bool {
		releaseRequestBodySpool(c)
		writeCapacityRefusal(c, r)
		return false
	}

	// The ticket travels in the request context, never as a copied header.
	ticket := strings.TrimSpace(c.GetHeader(bodyspool.TicketHeader))
	c.Request.Header.Del(bodyspool.TicketHeader)
	size := c.Request.ContentLength // -1 when chunked
	var upfront int64
	if ticket != "" || size >= bodyspool.TicketThreshold {
		lease, err := bodyspool.AcquireLease(rt.cfg.LedgerDir, ticket) // before any byte is read
		if err != nil {
			return fail(refusalFor(err, 0))
		}
		st.lease = lease
		n := size
		if n < 0 {
			n = rt.cap // chunked: reserve the cap
		}
		upfront = int64(rt.cfg.KMem*float64(n)) + rt.cfg.PageCacheBound
	}
	covered := isBodySpoolCoveredRequest(c)
	st.covered = covered
	// A Content-Encoding body is never covered (isBodySpoolCoveredRequest);
	// its Content-Length is the compressed size, so it is charged like a
	// chunked body, on its decoded bytes (ingestFallbackBody).
	encoding := requestContentEncoding(c)
	// Fail-safe charge (review rr6, service/request_raw_list.go): only a
	// Responses route is on the verified-raw list. A covered request is
	// charged k_skel and a Responses fallback request (compact, or a
	// Content-Encoding body) the measured k_path; once the body is read,
	// a shape that is not verified takes the k_conv top-up at once, before
	// any decode. Every other route is charged k_conv from the first byte
	// (limit L_conv).
	responsesFallback := !covered && isBodySpoolResponsesFallbackRequest(c)
	switch {
	case covered:
		c.Set(service.LargeRequestRouteClassKey, "responses")
	case responsesFallback && strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/compact"):
		c.Set(service.LargeRequestRouteClassKey, "responses_compact")
	case responsesFallback:
		c.Set(service.LargeRequestRouteClassKey, "responses_encoded")
	}
	st.kConv = kConvFor(rt.cfg, kConvClassFor(c, covered, responsesFallback))
	limit, k := fallbackLimit(rt.cfg, st.charge.Limit()), rt.cfg.KPath
	switch {
	case covered:
		limit, k = rt.cfg.InlineLimit, rt.cfg.KSkel
		if st.lease != nil {
			limit = rt.cfg.TicketedInlineLimit
		}
	case !responsesFallback:
		limit, k = conversionLimit(rt.cfg, st.charge.Limit(), false, false, st.kConv), st.kConv
	}
	// prepaid: inline (or fallback) bytes covered before reading, in whole
	// granules. At least the first granule, so the first buffer is charged
	// before it exists.
	prepaid := int64(bodyspool.DefaultChargeStep)
	var sizeHint int64
	switch {
	case covered && size >= bodySpoolUpfrontMin:
		prepaid = roundUpGranule(min(size, limit))
		sizeHint = prepaid
	case !covered && encoding == "" && size >= 0 && size <= limit:
		prepaid = max(prepaid, roundUpGranule(size+1)) // the reader's buffer is size+1
	}
	upfront += chargeBytes(k, prepaid)
	if covered {
		upfront += bodyspool.ReadBufferBytes
	}
	if err := st.charge.Add(upfront); err != nil {
		return fail(refusalFor(err, 0))
	}

	if !covered {
		if r := ingestFallbackBody(c, rt, st, encoding, size, limit, k, prepaid); r != nil {
			return fail(r)
		}
		setConversionCharge(c, rt, st, k, c.Request.ContentLength) // readPrereadBody set it
		if responsesFallback {
			body, _ := c.Request.Body.(*pkghttputil.PrereadBody)
			return chargeUnlessVerifiedRawShape(c, body.Bytes())
		}
		return true
	}

	inline := limit
	var inlineSeen int64
	f, err := rt.dir.Create()
	if err != nil {
		return fail(&capacityRefusal{http.StatusInternalServerError, "body_spool_unavailable", bodySpoolHop + ": " + err.Error(), 0})
	}
	st.file = f
	sp, skel, err := bodyspool.Ingest(c.Request.Body, f, bodyspool.Options{
		Threshold:   rt.cfg.Threshold,
		KeepPrefix:  bodyspool.DefaultKeepPrefix,
		InlineLimit: inline,
		SizeHint:    sizeHint, // charged up front; 0 means none
		Charge: func(n int64) error {
			prev := inlineSeen
			inlineSeen += n
			if over := inlineSeen - max(prev, prepaid); over > 0 {
				return st.charge.Add(chargeBytes(k, over))
			}
			return nil
		},
		Observe: func(raw int64) error {
			if raw >= bodyspool.TicketThreshold && st.lease == nil {
				return &bodyspool.TicketError{Code: bodyspool.CodeTicketMissing, Reason: fmt.Sprintf("received %d bytes (>= %d) without a capacity ticket", raw, bodyspool.TicketThreshold)}
			}
			return nil
		},
	})
	if err != nil {
		_ = f.Close()
		return fail(refusalFor(err, inline))
	}
	leased := ""
	if st.lease != nil {
		leased = st.lease.ID
	}
	if sp.Blobs() == 0 {
		// Nothing was spooled: the skeleton is the body. No spool travels on,
		// so every request builder can send it; only the ticket does.
		_ = sp.Close()
		sp = nil
	} else {
		st.spool = sp
	}
	c.Request.Body = pkghttputil.NewPrereadBody(skel)
	c.Request.ContentLength = int64(len(skel))
	setConversionCharge(c, rt, st, k, max(inlineSeen, int64(len(skel))))
	if sp != nil || leased != "" {
		c.Request = c.Request.WithContext(service.WithRequestBodySpool(c.Request.Context(), sp, leased))
	}
	return chargeUnlessVerifiedRawShape(c, skel)
}

// chargeUnlessVerifiedRawShape is the request half of the fail-safe
// charge: a Responses body (the skeleton, or the read fallback body) whose
// shape or headers are not on the verified-raw list takes the k_conv
// top-up now. false: the refusal (S_conv / L_conv 413, or 503) is written.
func chargeUnlessVerifiedRawShape(c *gin.Context, body []byte) bool {
	ok, reason := service.VerifiedRawResponsesRequest(body, c.Request.Header)
	if ok {
		return true
	}
	c.Set(bodySpoolRawReasonKey, reason)
	if err := service.ChargeRequestOffList(c, "request", reason); err != nil {
		c.Abort()
		return false
	}
	return true
}

// bodySpoolRawReasonKey holds why a request is not on the verified-raw
// list (tests and logs).
const bodySpoolRawReasonKey = "large_request_raw_reason"

// isBodySpoolResponsesFallbackRequest: a Responses-protocol request on an
// OpenAI group that is not covered: the compact subpath, or a bare path
// with a Content-Encoding body.
func isBodySpoolResponsesFallbackRequest(c *gin.Context) bool {
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformOpenAI {
		return false
	}
	if isBareOpenAIResponsesPath(c) {
		return true
	}
	path := strings.TrimRight(strings.TrimSpace(c.Request.URL.Path), "/")
	for _, base := range []string{EndpointResponses, "/openai/v1/responses", "/responses", "/backend-api/codex/responses"} {
		if path == base+"/compact" {
			return true
		}
	}
	return false
}

// fallbackLimit is L as design D2 defines it: the largest body whose worst
// charge on a fallback path fits, beside the idle working set and the
// 32 MiB margin, under memory.max, and never above the configured limit
// (at most 16 MiB). The worst charge is k_path × the body, plus the prompt
// guard's decode (guardDecodeK × the body + guardFixedBytes; the guard can
// be switched on at any time), plus the largest Content-Encoding decoder,
// plus 24 KiB of granule and read-ahead rounding at each factor. So a body
// at or below L fits on an idle hop; with other requests in flight it can
// still get the D4 503 insufficient_memory, which carries the bytes needed
// (review a4a7d843 minor: with L fixed at 16 MiB, bodies from 12.6 MiB got
// that 503 on an idle 320m hop). Above L: 413 with limit_bytes = L.
func fallbackLimit(cfg config.GatewayBodySpoolConfig, memoryMax int64) int64 {
	return fallbackLimitFor(cfg, memoryMax, cfg.KPath)
}

// fallbackLimitFor is fallbackLimit for a path factor kPath (k_conv gives
// L_conv, the limit of a converted fallback request).
func fallbackLimitFor(cfg config.GatewayBodySpoolConfig, memoryMax int64, kPath float64) int64 {
	k := kPath + guardDecodeK
	room := memoryMax - bodyspool.ChargeMargin - cfg.IdleBaseline - guardFixedBytes - pkghttputil.MaxRequestBodyDecoderState
	derived := int64(float64(room)/k) - 24<<10
	derived -= derived % bodyspool.DefaultChargeStep
	return max(0, min(cfg.FallbackLimit, derived))
}

// requestContentEncoding is the lower-cased Content-Encoding, "" for none
// or identity.
func requestContentEncoding(c *gin.Context) string {
	enc := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Encoding")))
	if enc == "identity" {
		return ""
	}
	return enc
}

// ingestFallbackBody reads a fallback body into memory, charging k x its
// bytes before they are handed on, and refuses it above L. A body with a
// Content-Encoding is decoded here, as it streams (review a4a7d843 blocker
// 1): L and the charge apply to the decoded bytes, the compressed size
// never counts, and the decoder's own state is charged before it exists.
// The handlers then see the decoded body with no Content-Encoding.
func ingestFallbackBody(c *gin.Context, rt *bodySpoolRuntime, st *bodySpoolState, encoding string, size, limit int64, k float64, prepaid int64) *capacityRefusal {
	path := c.Request.URL.Path
	src := c.Request.Body
	decoded := ""
	if encoding != "" {
		// The decoder's state is charged before it is allocated (review rr3:
		// gzip's ~40 KB were allocated first).
		var chargeErr error
		dec, err := pkghttputil.NewChargedRequestBodyDecoder(encoding, http.MaxBytesReader(c.Writer, c.Request.Body, rt.cap), func(n int64) error {
			chargeErr = st.charge.Add(n)
			return chargeErr
		})
		if chargeErr != nil {
			return refusalFor(chargeErr, 0)
		}
		if err != nil {
			return decodeRefusal(encoding, err)
		}
		defer func() { _ = dec.Close() }()
		c.Request.Header.Del("Content-Encoding")
		c.Request.Header.Del("Content-Length")
		c.Request.ContentLength = -1
		src = dec
		decoded = " after " + encoding + " decoding"
	} else if size > limit {
		return tooLarge(limit, "%s is a fallback path; its limit is %d bytes and the body has %d", path, limit, size)
	}
	c.Request.Body = &chargingReader{r: http.MaxBytesReader(c.Writer, src, limit), charge: st.charge, k: k, charged: prepaid}
	if _, err := readPrereadBody(c); err != nil {
		var maxErr *http.MaxBytesError
		switch {
		case errors.As(err, &maxErr) && maxErr.Limit == limit:
			return tooLarge(limit, "%s is a fallback path; its limit is %d bytes%s", path, limit, decoded)
		case encoding != "" && !errors.As(err, &maxErr) && !errors.As(err, new(*bodyspool.InsufficientMemoryError)):
			return decodeRefusal(encoding, err)
		}
		return refusalFor(err, 0)
	}
	return nil
}

// decodeRefusal: a Content-Encoding body that cannot be decoded.
func decodeRefusal(encoding string, err error) *capacityRefusal {
	return &capacityRefusal{http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("%s: decode Content-Encoding %q: %v", bodySpoolHop, encoding, err), 0}
}

func roundUpGranule(n int64) int64 {
	const g = bodyspool.DefaultChargeStep
	return (n + g - 1) / g * g
}

// chargeBytes is k x n, rounded up.
func chargeBytes(k float64, n int64) int64 { return int64(math.Ceil(k * float64(n))) }

// chargingReadMax bounds one Read, so the charge runs at most this far
// ahead of the bytes read.
const chargingReadMax = 16 << 10

// chargingReader charges k x the bytes past charged, in whole granules,
// before handing them on.
type chargingReader struct {
	r       interface{ Read([]byte) (int, error) }
	charge  *bodyspool.Charge
	k       float64
	read    int64
	charged int64
}

func (r *chargingReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return r.r.Read(p)
	}
	if need := r.read + int64(min(len(p), chargingReadMax)) - r.charged; need > 0 {
		g := roundUpGranule(need)
		if err := r.charge.Add(chargeBytes(r.k, g)); err != nil {
			return 0, err
		}
		r.charged += g
	}
	if room := r.charged - r.read; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := r.r.Read(p)
	r.read += int64(n)
	return n, err
}

func (r *chargingReader) Close() error { return nil }

const bodySpoolAuditRefusalKey = "large_request_body_spool_audit_refusal"

// codeSpooledMediaModerationUnsupported names the refusal of a request with
// spooled media while legacy content moderation would inspect it.
const codeSpooledMediaModerationUnsupported = "spooled_media_moderation_unsupported"

// auditBodyForSpool prepares body for content moderation and the security
// audit (review major 3). Without spooled blobs it returns body unchanged:
// the skeleton is then the body. With blobs:
//   - when legacy content moderation would inspect this request, it refuses
//     with 422 spooled_media_moderation_unsupported before any moderation
//     call: that engine moderates images, and spooled images cannot be
//     handed to it within the memory rules;
//   - when the prompt guard is on, the audit gets a copy, charged before it
//     is allocated, with each marker replaced by "[spooled media: N bytes]".
//     The guard reads only text, so it audits what it audited before, and no
//     marker or nonce reaches it, its store or its upstream;
//   - when neither engine reads the body, it gets none (nil): no copy is
//     made or charged. If an admin turns an engine on between this check
//     and the engine's own, that one request is audited without its body,
//     never with a marker.
func auditBodyForSpool(c *gin.Context, legacyModerates, promptReads func() bool, body []byte) ([]byte, *capacityRefusal) {
	v, ok := c.Get(bodySpoolStateKey)
	if !ok {
		return body, nil
	}
	st, ok := v.(*bodySpoolState)
	if !ok || st.released || st.spool == nil {
		return body, nil
	}
	if legacyModerates() {
		return nil, &capacityRefusal{http.StatusUnprocessableEntity, codeSpooledMediaModerationUnsupported,
			bodySpoolHop + ": content moderation is enabled for this request and cannot inspect spooled media (strings of 64 KiB or more); nothing was sent", 0}
	}
	if !promptReads() {
		return nil, nil
	}
	redacted, err := st.spool.Redact(body, st.charge.Add)
	if err != nil {
		if errors.Is(err, bodyspool.ErrMarkerUnresolved) {
			return nil, &capacityRefusal{http.StatusInternalServerError, "marker_unresolved", bodySpoolHop + ": " + err.Error(), 0}
		}
		return nil, refusalFor(err, 0)
	}
	return redacted, nil
}

// guardDecodeK and guardFixedBytes bound the prompt guard's work on the
// request goroutine (validating the body, the in-place extraction that keeps
// the texts once plus 5 bytes per segment, the scan text, the preview head
// and the stored prompt, and in blocking mode the chunks): guardDecodeK ×
// body + guardFixedBytes. Measured in-process with GC off (allocated bytes,
// an upper bound of the peak) after follow-up 6 replaced the json-into-any
// decode (12.6 × on 16 MiB of ~85-byte items, d10-small-items-16) with the
// in-place read: at most 3.07 × over the shapes of
// securityaudit.TestPromptSnapshotShapeCostBounded (distinct media prompts;
// bare one-letter strings 2.17 ×, wide System One objects 2.41 ×), 1.83 ×
// on the text-heavy corpus d10-utext-16, 0.64 × on d10-small-items-16; plus
// about 0.33 MiB at any size, for the 16 KiB preview head and the stored
// prompt (at most 65,536 runes).
const (
	guardDecodeK    = 3.5
	guardFixedBytes = 512 << 10
)

// chargeGuardDecode charges the prompt guard's decode before it allocates,
// when the guard reads this request's body and the request has no k_skel
// envelope (a fallback path). The guard decodes on the request's goroutine
// in both modes and keeps only its bounded snapshot afterwards, so the
// charge is held with the request's and released at chain return.
//
// Invalid UTF-8 is charged on top, also under a k_skel envelope (k_skel is
// measured on valid text): the guard decodes each invalid byte to U+FFFD, as
// json.Unmarshal does, so its copies of the kept text grow by
// securityaudit.InvalidUTF8ChargeK bytes per invalid byte at most (review
// rr3 blocker 1).
func chargeGuardDecode(c *gin.Context, promptReads func() bool, body []byte) *capacityRefusal {
	v, ok := c.Get(bodySpoolStateKey)
	if !ok || len(body) == 0 {
		return nil
	}
	st, ok := v.(*bodySpoolState)
	if !ok || st.released || !promptReads() {
		return nil
	}
	n := int64(securityaudit.InvalidUTF8ChargeK) * int64(securityaudit.InvalidUTF8Bytes(body))
	if !st.covered {
		n += chargeBytes(guardDecodeK, roundUpGranule(int64(len(body)))) + guardFixedBytes
	}
	if n == 0 {
		return nil
	}
	if err := st.charge.Add(n); err != nil {
		return refusalFor(err, 0)
	}
	return nil
}

// retainRequestMemory lets the async prompt audit keep part of this
// request's charge for the snapshot it hands to its commit goroutine, which
// may outlive the request (review a4a7d843 major). The bytes move out of the
// request's charge, so the request's release no longer frees them; the
// goroutine's release does. nil when the request is not charged.
func retainRequestMemory(c *gin.Context) func(int64) func() {
	v, ok := c.Get(bodySpoolStateKey)
	if !ok {
		return nil
	}
	st, ok := v.(*bodySpoolState)
	if !ok || st.released || st.charge == nil {
		return nil
	}
	return func(n int64) func() { return st.charge.Detach(roundUpGranule(n)) }
}

// writeBodySpoolAuditRefusal writes the refusal auditBodyForSpool returned
// for this request, if any.
func writeBodySpoolAuditRefusal(c *gin.Context) bool {
	v, ok := c.Get(bodySpoolAuditRefusalKey)
	if !ok {
		return false
	}
	refusal, ok := v.(*capacityRefusal)
	if !ok {
		return false
	}
	writeCapacityRefusal(c, refusal)
	return true
}
