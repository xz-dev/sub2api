package service

import (
	"bytes"
	"io"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// contentSessionSeedPrefix prevents collisions between content-derived seeds
// and explicit session IDs (e.g. "sess-xxx" or "compat_cc_xxx").
const contentSessionSeedPrefix = "compat_cs_"

// contentStablePrefixSessionSeedPrefix distinguishes cache identities derived
// only from request fields that remain stable across independent prompts.
const contentStablePrefixSessionSeedPrefix = "compat_csp_"

type openAISessionRootFields struct {
	eventType          gjson.Result
	response           gjson.Result
	promptCacheKey     gjson.Result
	previousResponseID gjson.Result
	model              gjson.Result
	tools              gjson.Result
	functions          gjson.Result
	instructions       gjson.Result
	messages           gjson.Result
	input              gjson.Result
}

// scanOpenAISessionRootFields finds the session derivation's root members
// (the first of each name), reading them raw: a root string is unescaped only
// when the seed is written, within its budget (rr10).
func scanOpenAISessionRootFields(body []byte) (fields openAISessionRootFields, directRoot bool, ok bool) {
	if len(body) == 0 {
		return openAISessionRootFields{}, false, false
	}
	// Match gjson.GetBytes by starting at the first root container, even when
	// malformed input has a non-JSON prefix. directRoot is true only when all
	// leading bytes before '{' are <= ' ', matching gjson.Parse.
	root := body
	foundRoot := false
	directRoot = true
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '{':
			root = body[i:]
			foundRoot = true
		case '[':
			return openAISessionRootFields{}, false, false
		default:
			if body[i] > ' ' {
				directRoot = false
			}
		}
		if foundRoot {
			break
		}
	}
	if !foundRoot {
		return openAISessionRootFields{}, false, false
	}

	const (
		typeBit uint16 = 1 << iota
		responseBit
		promptCacheKeyBit
		previousResponseIDBit
		modelBit
		toolsBit
		functionsBit
		instructionsBit
		messagesBit
		inputBit
		allSessionRootBits = typeBit | responseBit | promptCacheKeyBit | previousResponseIDBit |
			modelBit | toolsBit | functionsBit | instructionsBit | messagesBit | inputBit
	)

	var seen uint16
	nextKeyOffset := 1
	forEachRawJSONMember(parseRawJSONView(root), func(key, value gjson.Result) bool {
		if key.Index < nextKeyOffset || key.Index > len(root) {
			return false
		}
		// Result.ForEach can continue after the root '}' on malformed input.
		// The separator range excludes braces inside the preceding parsed value.
		if bytes.IndexByte(root[nextKeyOffset:key.Index], '}') >= 0 {
			return false
		}
		nextKeyOffset = value.Index + len(value.Raw)

		switch key.Str {
		case "type":
			if seen&typeBit == 0 {
				fields.eventType = value
				seen |= typeBit
			}
		case "response":
			if seen&responseBit == 0 {
				fields.response = value
				seen |= responseBit
			}
		case "prompt_cache_key":
			if seen&promptCacheKeyBit == 0 {
				fields.promptCacheKey = value
				seen |= promptCacheKeyBit
			}
		case "previous_response_id":
			if seen&previousResponseIDBit == 0 {
				fields.previousResponseID = value
				seen |= previousResponseIDBit
			}
		case "model":
			if seen&modelBit == 0 {
				fields.model = value
				seen |= modelBit
			}
		case "tools":
			if seen&toolsBit == 0 {
				fields.tools = value
				seen |= toolsBit
			}
		case "functions":
			if seen&functionsBit == 0 {
				fields.functions = value
				seen |= functionsBit
			}
		case "instructions":
			if seen&instructionsBit == 0 {
				fields.instructions = value
				seen |= instructionsBit
			}
		case "messages":
			if seen&messagesBit == 0 {
				fields.messages = value
				seen |= messagesBit
			}
		case "input":
			if seen&inputBit == 0 {
				fields.input = value
				seen |= inputBit
			}
		}
		return seen != allSessionRootBits
	})
	return fields, directRoot, true
}

// writeOpenAIContentSessionSeedFromFields writes the seed after prefix in
// deriveOpenAIContentSessionSeed's field order and format, and reports
// whether it wrote anything (an empty seed is no seed). Every canonical form
// and unescape is paid from one fresh budget (derivedKeyBudgetBytes); past it
// a field is written "raw:" and as sent. The two passes in
// deriveOpenAIContentSessionSeed each get a fresh budget and make the same
// decisions.
func writeOpenAIContentSessionSeedFromFields(w io.StringWriter, fields openAISessionRootFields, prefix string) bool {
	budget := newDerivedKeyBudget()
	b := &contentSeedWriter{w: w, prefix: prefix}

	writeContentSeedString(b, budget, "model=", fields.model)

	if tools := fields.tools; tools.Exists() && tools.IsArray() && tools.Raw != "[]" {
		_, _ = b.WriteString("|tools=")
		writeContentSeedJSON(b, budget, tools.Raw)
	}

	if funcs := fields.functions; funcs.Exists() && funcs.IsArray() && funcs.Raw != "[]" {
		_, _ = b.WriteString("|functions=")
		writeContentSeedJSON(b, budget, funcs.Raw)
	}

	writeContentSeedString(b, budget, "|instructions=", fields.instructions)

	firstUserCaptured := false

	msgs := fields.messages
	if msgs.Exists() && msgs.IsArray() {
		systemPrefixOpen := true
		forEachRawJSONMember(msgs, func(_, msg gjson.Result) bool {
			role := rawJSONMemberString(firstRawJSONMember(msg, "role"))
			switch role {
			case "system", "developer":
				if systemPrefixOpen {
					_, _ = b.WriteString("|system=")
					if c := firstRawJSONMember(msg, "content"); c.Exists() {
						writeContentSeedJSON(b, budget, c.Raw)
					}
				}
			case "user":
				systemPrefixOpen = false
				if !firstUserCaptured {
					_, _ = b.WriteString("|first_user=")
					if c := firstRawJSONMember(msg, "content"); c.Exists() {
						writeContentSeedJSON(b, budget, c.Raw)
					}
					firstUserCaptured = true
				}
			default:
				systemPrefixOpen = false
			}
			return true
		})
	} else if inp := fields.input; inp.Exists() {
		if inp.Type == gjson.String {
			writeContentSeedString(b, budget, "|input=", inp)
		} else if inp.IsArray() {
			systemPrefixOpen := true
			forEachRawJSONMember(inp, func(_, item gjson.Result) bool {
				role := rawJSONMemberString(firstRawJSONMember(item, "role"))
				switch role {
				case "system", "developer":
					if systemPrefixOpen {
						_, _ = b.WriteString("|system=")
						if c := firstRawJSONMember(item, "content"); c.Exists() {
							writeContentSeedJSON(b, budget, c.Raw)
						}
					}
				case "user":
					systemPrefixOpen = false
					if !firstUserCaptured {
						_, _ = b.WriteString("|first_user=")
						if c := firstRawJSONMember(item, "content"); c.Exists() {
							writeContentSeedJSON(b, budget, c.Raw)
						}
						firstUserCaptured = true
					}
				default:
					// Match Chat: reminders appended after conversation/tool items
					// must not change the identity of an existing session.
					systemPrefixOpen = false
				}
				if !firstUserCaptured && rawJSONMemberString(firstRawJSONMember(item, "type")) == "input_text" {
					_, _ = b.WriteString("|first_user=")
					text := firstRawJSONMember(item, "text")
					if s, ok := budget.stringValue(text); !ok {
						_, _ = b.WriteString("raw:")
						_, _ = b.WriteString(text.Raw)
					} else if s != "" {
						_, _ = b.WriteString(s)
					}
					firstUserCaptured = true
				}
				return true
			})
		}
	}
	return b.wrote
}

// contentSeedWriter writes prefix before the first seed part and notes
// whether anything was written.
type contentSeedWriter struct {
	w      io.StringWriter
	prefix string
	wrote  bool
}

func (c *contentSeedWriter) WriteString(s string) (int, error) {
	if !c.wrote {
		if _, err := c.w.WriteString(c.prefix); err != nil {
			return 0, err
		}
		c.wrote = true
	}
	return c.w.WriteString(s)
}

// contentSeedLen counts what is written to it.
type contentSeedLen int

func (n *contentSeedLen) WriteString(s string) (int, error) {
	*n += contentSeedLen(len(s))
	return len(s), nil
}

// deriveOpenAIBodySessionHashes extracts an explicit body session key or
// hashes the content fallback in one zero-copy root scan. It is byte
// equivalent to explicitOpenAIRequestSessionID (without headers) followed by
// deriveOpenAIContentSessionSeed and deriveOpenAISessionHashes.
func deriveOpenAIBodySessionHashes(body []byte, isGrok bool) (currentHash string, legacyHash string) {
	return deriveOpenAIBodySessionHashesForRequest(nil, body, isGrok)
}

// deriveOpenAIBodySessionHashesForRequest is deriveOpenAIBodySessionHashes
// with the request's body spool: raw seed fields containing markers are
// expanded as they are hashed, so the skeleton and the whole body agree.
func deriveOpenAIBodySessionHashesForRequest(c *gin.Context, body []byte, isGrok bool) (currentHash string, legacyHash string) {
	fields, directRoot, ok := scanOpenAISessionRootFields(body)
	if !ok {
		return "", ""
	}
	lowerModel := strings.ToLower(strings.TrimSpace(rawJSONMemberString(fields.model)))

	// Explicit prompt_cache_key (including a WS response.* envelope) applies
	// only without non-whitespace leading bytes, as openAIRequestPayloadView.
	var explicitID string
	if directRoot {
		eventType := strings.ToLower(strings.TrimSpace(rawJSONMemberString(fields.eventType)))
		if strings.HasPrefix(eventType, "response.") && fields.response.Exists() && fields.response.IsObject() {
			explicitID = strings.TrimSpace(fields.response.Get("prompt_cache_key").String())
		} else {
			explicitID = strings.TrimSpace(rawJSONMemberString(fields.promptCacheKey))
		}
	}

	// Grok groups fall back to a response previous_response_id.
	if explicitID == "" && isGrok {
		if prevID := strings.TrimSpace(rawJSONMemberString(fields.previousResponseID)); prevID != "" &&
			ClassifyOpenAIPreviousResponseIDKind(prevID) == OpenAIPreviousResponseIDKindResponseID {
			explicitID = "grok-prev-resp:" + prevID
		}
	}

	if explicitID != "" {
		if isGrok {
			explicitID = grokStickyAffinitySeedWithModel(explicitID, lowerModel)
		}
		return deriveOpenAISessionHashesForRequest(c, explicitID)
	}

	prefix := contentSessionSeedPrefix
	if isGrok {
		prefix = grokStickyAffinitySeedWithModel(contentSessionSeedPrefix, lowerModel)
	}
	currentHash, legacyHash, ok = hashOpenAIContentSessionSeedFromFields(c, fields, prefix)
	if !ok {
		return "", ""
	}
	return currentHash, legacyHash
}

func grokStickyAffinitySeedWithModel(sessionID, lowerModel string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	if lowerModel == "" {
		return "grok-affinity:v1:" + sessionID
	}
	return "grok-affinity:v1:" + lowerModel + ":" + sessionID
}

// deriveOpenAIContentSessionSeed builds a stable session seed from an
// OpenAI-format request body. Only fields constant across conversation turns
// are included: model, tools/functions definitions, the leading system/developer
// prompt prefix, instructions (Responses API), and the first user message.
// Supports both Chat Completions (messages) and Responses API (input).
//
// The seed can be as large as the body (raw: fields). It is built in two
// passes, the first only measuring it, so it is allocated once at its exact
// size (rr10: Builder growth cost about 5 x the seed); each pass has its own
// budget and makes the same decisions. GenerateSessionHash hashes the seed
// as it is written instead and never holds it.
func deriveOpenAIContentSessionSeed(body []byte) string {
	fields, _, ok := scanOpenAISessionRootFields(body)
	if !ok {
		return ""
	}
	var n contentSeedLen
	if !writeOpenAIContentSessionSeedFromFields(&n, fields, contentSessionSeedPrefix) {
		return ""
	}
	var b strings.Builder
	b.Grow(int(n))
	writeOpenAIContentSessionSeedFromFields(&b, fields, contentSessionSeedPrefix)
	return b.String()
}

// contentSeedDecodeMaxValues: the most JSON values a content-seed field
// may have to be decoded into its canonical form. A decode costs about
// 150 bytes per value (rr6 follow-up: a 16 MiB tools array, or a developer
// message of tiny parts, cost k 22 on the verified-raw path, charged k_skel,
// then 6); 4096 values keep it under about 600 KiB.
const contentSeedDecodeMaxValues = 4096

// contentSeedDecodeMaxBytes: the most bytes one JSON value may have to be
// decoded on the verified-raw path without a charge (content seed,
// transcript, tool schema, turn metadata). The value cap alone let one
// large string through (rr9: a 16 MiB first user message of one escaped
// string cost k 7-8 on the verified-raw path, charged k_skel, then 6; 11 in rr11, 8 again after the rr11 ablation): the
// decode copies the string and the re-encode writes it again, up to 6 x
// for < > & (json.Marshal escapes them). Measured at 32 KiB: about 170 KB
// allocated for escaped text, about 1.2 MB for a string of only '<'. It
// must not exceed bodyspool's threshold T (at least 32 KiB, the smallest
// spooled string), which keeps the decision the same on the skeleton and
// on the whole body; see derivedKeyBudget. The per-value caps do not bound
// a request of many such values: the seed and the transcript also pay
// every decode from a derivedKeyBudget (rr10).
const contentSeedDecodeMaxBytes = 32 << 10

// writeContentSeedJSON writes one field of the content session seed:
// canonical JSON (decoded and re-encoded, keys sorted) when the budget
// allows it (derivedKeyBudget.canonicalJSON), else "raw:" and the field as
// sent, which allocates nothing beyond the copy. The decision is the same
// on the skeleton and on the whole body, and a raw field's markers are
// expanded when the seed is hashed (deriveOpenAISessionHashesForRequest),
// so both give the same hash. A field above a cap or past the budget gets
// a seed part that differs from the old canonical one (one sticky-session
// miss after the upgrade) and that is stable while the client resends the
// same bytes.
func writeContentSeedJSON(b io.StringWriter, budget *derivedKeyBudget, raw string) {
	if canonical, ok := budget.canonicalJSON(raw); ok {
		_, _ = b.WriteString(canonical)
		return
	}
	_, _ = b.WriteString("raw:")
	_, _ = b.WriteString(raw)
}

// writeContentSeedString writes label and the string value of v (gjson's
// String of it) when that is not empty, or label, "raw:" and v as sent
// when the budget does not allow the unescape (derivedKeyBudget.stringValue;
// an escape-free string is a view and always allowed).
func writeContentSeedString(b io.StringWriter, budget *derivedKeyBudget, label string, v gjson.Result) {
	if !v.Exists() {
		return
	}
	s, ok := budget.stringValue(v)
	if ok && s == "" {
		return
	}
	_, _ = b.WriteString(label)
	if !ok {
		_, _ = b.WriteString("raw:")
		s = v.Raw
	}
	_, _ = b.WriteString(s)
}

// rawJSONValuesAbove reports whether the JSON text raw has more than max
// values (rawJSONValueCount).
func rawJSONValuesAbove(raw string, max int) bool {
	return rawJSONValueCount(raw, max) > max
}

// deriveOpenAIAnchoredContentSessionSeed returns the legacy content-derived
// seed only when it contains a meaningful user/input anchor. This preserves
// the existing session derivation while preventing model-only requests from
// becoming a tenant-wide cache routing identity.
func deriveOpenAIAnchoredContentSessionSeed(body []byte) string {
	if !hasOpenAIContentSessionUserAnchor(body) {
		return ""
	}
	return deriveOpenAIContentSessionSeed(body)
}

func hasOpenAIContentSessionUserAnchor(body []byte) bool {
	if len(body) == 0 {
		return false
	}

	root := parseRawJSONView(body)
	if messages := root.Get("messages"); messages.Exists() && messages.IsArray() {
		anchored := false
		messages.ForEach(func(_, message gjson.Result) bool {
			if strings.TrimSpace(message.Get("role").String()) != "user" {
				return true
			}
			anchored = hasMeaningfulOpenAIContent(message.Get("content"))
			return false
		})
		return anchored
	}

	input := root.Get("input")
	if !input.Exists() {
		return false
	}
	if input.Type == gjson.String {
		return strings.TrimSpace(input.String()) != ""
	}
	if !input.IsArray() {
		return false
	}

	anchored := false
	input.ForEach(func(_, item gjson.Result) bool {
		if strings.TrimSpace(item.Get("role").String()) == "user" {
			anchored = hasMeaningfulOpenAIContent(item.Get("content"))
			return false
		}
		if strings.TrimSpace(item.Get("type").String()) == "input_text" {
			anchored = strings.TrimSpace(item.Get("text").String()) != ""
			return false
		}
		return true
	})
	return anchored
}

func hasMeaningfulOpenAIContent(content gjson.Result) bool {
	if !content.Exists() || content.Type == gjson.Null {
		return false
	}
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String()) != ""
	}
	if !content.IsArray() {
		normalized, ok := normalizeNonEmptyCompatSeedJSON(content)
		return ok && strings.TrimSpace(normalized) != ""
	}

	meaningful := false
	content.ForEach(func(_, item gjson.Result) bool {
		if item.Type == gjson.String {
			meaningful = strings.TrimSpace(item.String()) != ""
		} else if text := item.Get("text"); text.Exists() {
			meaningful = strings.TrimSpace(text.String()) != ""
		} else {
			_, meaningful = normalizeNonEmptyCompatSeedJSON(item)
		}
		return !meaningful
	})
	return meaningful
}

// deriveOpenAIStablePrefixSessionSeed builds a seed from the reusable prefix
// of an OpenAI-format request. User and assistant content are deliberately
// excluded so independent prompts with the same system/tool prefix can share
// an upstream prompt-cache routing identity.
//
// An empty result means the request has no meaningful stable prefix. Callers
// must then use a narrower fallback instead of grouping all requests by tenant
// and model alone.
func deriveOpenAIStablePrefixSessionSeed(body []byte) string {
	if len(body) == 0 {
		return ""
	}

	var b strings.Builder
	hasStablePrefix := false
	appendJSON := func(label string, value gjson.Result) {
		normalized, ok := normalizeNonEmptyCompatSeedJSON(value)
		if !ok {
			return
		}
		_, _ = b.WriteString("|")
		_, _ = b.WriteString(label)
		_, _ = b.WriteString("=")
		_, _ = b.WriteString(normalized)
		hasStablePrefix = true
	}

	root := parseRawJSONView(body)
	if tools := root.Get("tools"); tools.Exists() && tools.IsArray() {
		appendJSON("tools", tools)
	}
	if funcs := root.Get("functions"); funcs.Exists() && funcs.IsArray() {
		appendJSON("functions", funcs)
	}
	if instructions := root.Get("instructions"); strings.TrimSpace(instructions.String()) != "" {
		appendJSON("instructions", instructions)
	}

	appendSystemMessages := func(items gjson.Result) {
		items.ForEach(func(_, item gjson.Result) bool {
			role := strings.TrimSpace(item.Get("role").String())
			switch role {
			case "system", "developer":
				appendJSON(role, item.Get("content"))
			}
			return true
		})
	}

	if messages := root.Get("messages"); messages.Exists() && messages.IsArray() {
		appendSystemMessages(messages)
	} else if input := root.Get("input"); input.Exists() && input.IsArray() {
		appendSystemMessages(input)
	}

	if !hasStablePrefix {
		return ""
	}
	return contentStablePrefixSessionSeedPrefix + b.String()
}

func normalizeNonEmptyCompatSeedJSON(value gjson.Result) (string, bool) {
	if !value.Exists() || value.Type == gjson.Null {
		return "", false
	}
	normalized := normalizeCompatSeedJSON(rawJSONView(value.Raw))
	switch normalized {
	case "", `""`, "[]", "{}", "null":
		return "", false
	default:
		return normalized, true
	}
}
