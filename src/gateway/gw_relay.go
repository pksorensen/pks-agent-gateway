package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// WebSocket operations with a dialect (ADR 0008). The gateway terminates both
// connections and relays messages between them. It reads what it must act on
// (model, audio format, audio length) and forwards the original bytes, so
// events it does not know reach the client unchanged. Message content is
// never logged.

const (
	dialectOpenAITranscription = "openai.realtime.transcription"

	relayReadLimit   = 16 << 20 // the dialect allows 15 MiB in one append
	relayDialTimeout = 15 * time.Second
	defaultPCMRate   = 24000 // the dialect's default until a session says otherwise
)

// transcriptionQuery checks the model a caller names in the URL and returns
// the upstream query. The Node SDK cannot connect without ?model=, while the
// upstreams take intent=transcription and refuse a model there, so the model
// is checked here and dropped. session.update still has to name it.
func transcriptionQuery(q url.Values, models []string) (string, *denial) {
	for k := range q { // call_id, for one, attaches to a call someone else opened
		if k != "model" && k != "intent" {
			return "", &denial{http.StatusBadRequest, "query parameter is not allowed: only model and intent are"}
		}
	}
	for _, m := range q["model"] {
		if !contains(models, m) {
			return "", &denial{http.StatusForbidden, "model is not granted"}
		}
	}
	for _, i := range q["intent"] {
		if i != "transcription" {
			return "", &denial{http.StatusBadRequest, "this operation is transcription only"}
		}
	}
	return "intent=transcription", nil
}

// relayHeaders is what a caller's handshake may pass upstream. Others can
// select an account, project or feature on the shared credential.
func relayHeaders(h http.Header) http.Header {
	out := http.Header{}
	for _, k := range []string{"User-Agent", "Traceparent", "Tracestate"} {
		if v := h.Values(k); len(v) > 0 {
			out[k] = v
		}
	}
	return out
}

// recheckGrant repeats authorization for an open session. A key is checked
// again in full. A token was verified at the start and may expire during the
// session, so only what it maps to is re-read.
func (l *Lane) recheckGrant(st *GatewayStore, r *http.Request, authorize authorizer, g *grant, apiID, opID string) *denial {
	covers := func(b *Bundle) bool { return b.hasApi(apiID) }
	if _, ok := presentedGatewayKey(r); ok {
		if _, d := authorize(covers); d != nil {
			return d
		}
	} else {
		sub, err := st.GetSubscription(g.sub.ID)
		if err != nil {
			return &denial{http.StatusForbidden, "subscription is gone"}
		}
		if _, d := l.checkGrant(st, sub, covers); d != nil {
			return d
		}
	}
	api, err := st.GetApi(apiID)
	if err != nil {
		return &denial{http.StatusForbidden, "api is gone"}
	}
	for i := range api.Operations {
		if api.Operations[i].ID == opID && api.Operations[i].Dialect != "" {
			return nil
		}
	}
	return &denial{http.StatusForbidden, "operation is gone"}
}

// relay is one session.
type relay struct {
	l          *Lane
	op         *Operation
	budget     int64 // audio seconds left today, -1 = no cap
	maxSession time.Duration
	recheck    func() *denial

	opened            time.Time
	bytesIn, bytesOut atomic.Int64
	endReason         string

	modelNamed bool // caller goroutine only

	mu      sync.Mutex
	audio   float64 // seconds sent
	rate    int64   // bytes per second the upstream confirmed
	pending int64   // rate asked for and not yet answered, 0 = none
}

// relayEnd is why a session ends: a cut by the gateway (code set), or one side
// closing (err from that side).
type relayEnd struct {
	code, msg  string
	fromCaller bool
	err        error
}

// serve dials the upstream, accepts the caller and relays until one side
// closes or the gateway cuts. It returns the status to record.
func (rl *relay) serve(w http.ResponseWriter, r, out *http.Request, rt http.RoundTripper) int {
	// The upstream is dialed first, so its refusal is still an HTTP answer.
	dctx, dcancel := context.WithTimeout(r.Context(), relayDialTimeout)
	up, resp, err := websocket.Dial(dctx, out.URL.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		HTTPHeader: out.Header, Host: out.Host,
	})
	dcancel()
	if err != nil {
		// Never log or return err: with query injection it holds the secret.
		log.Printf("lane: op=%s: upstream refused the session", rl.op.ID)
		if resp == nil || resp.StatusCode < 400 {
			jsonError(w, "upstream request failed", http.StatusBadGateway)
			return http.StatusBadGateway
		}
		for _, k := range []string{"Content-Type", "Retry-After"} {
			if v := resp.Header.Get(k); v != "" {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if resp.Body != nil {
			_, _ = io.Copy(w, resp.Body) // Dial keeps the first 1024 bytes
		}
		return resp.StatusCode
	}
	defer up.CloseNow()
	// Callers authenticate with a header, never a cookie, so Origin says nothing.
	cl, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{"realtime"}})
	if err != nil {
		return http.StatusBadRequest
	}
	defer cl.CloseNow()
	up.SetReadLimit(relayReadLimit)
	cl.SetReadLimit(relayReadLimit)
	rl.opened, rl.rate = rl.l.now(), 2*defaultPCMRate

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ends := make(chan relayEnd, 2)
	go func() { ends <- rl.fromCaller(ctx, cl, up) }()
	go func() { ends <- rl.fromUpstream(ctx, up, cl) }()
	limit := time.NewTimer(rl.maxSession)
	defer limit.Stop()
	tick := time.NewTicker(rl.l.recheckEvery)
	defer tick.Stop()
	for {
		var end relayEnd
		select {
		case end = <-ends:
		case <-limit.C:
			end = relayEnd{code: "session_expired", msg: fmt.Sprintf("sessions last at most %d seconds", int(rl.maxSession.Seconds()))}
		case <-tick.C:
			d := rl.recheck()
			if d == nil {
				continue
			}
			end = relayEnd{code: "access_revoked", msg: d.msg}
		}
		rl.finish(end, cl, up)
		return http.StatusSwitchingProtocols
	}
}

func (rl *relay) finish(end relayEnd, cl, up *websocket.Conn) {
	switch {
	case end.code != "":
		rl.endReason = end.code
		_ = up.CloseNow() // stop the cost before talking to the caller
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = cl.Write(ctx, websocket.MessageText, errorEvent(end.code, end.msg, ""))
		_ = cl.Close(websocket.StatusPolicyViolation, end.code) // a sending caller may only see this
	case end.fromCaller:
		relayClose(up, end.err)
	default:
		relayClose(cl, end.err)
	}
}

// relayClose passes one side's close on to the other. A connection that broke
// without a close frame becomes 1011.
func relayClose(c *websocket.Conn, err error) {
	var ce websocket.CloseError
	switch {
	case !errors.As(err, &ce):
		_ = c.Close(websocket.StatusInternalError, "peer connection lost")
	case ce.Code == websocket.StatusNoStatusRcvd:
		_ = c.Close(websocket.StatusNormalClosure, "")
	default:
		_ = c.Close(ce.Code, ce.Reason)
	}
}

func (rl *relay) fromCaller(ctx context.Context, cl, up *websocket.Conn) relayEnd {
	for {
		typ, b, err := cl.Read(ctx)
		if err != nil {
			return relayEnd{fromCaller: true, err: err}
		}
		rl.bytesIn.Add(int64(len(b)))
		refuse, end := rl.inspect(typ, b)
		if end != nil {
			return *end
		}
		if refuse != nil {
			if err := cl.Write(ctx, websocket.MessageText, refuse); err != nil {
				return relayEnd{fromCaller: true, err: err}
			}
			continue
		}
		if err := up.Write(ctx, typ, b); err != nil {
			// The upstream reader usually has the close code; let it report.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			return relayEnd{err: err}
		}
	}
}

func (rl *relay) fromUpstream(ctx context.Context, up, cl *websocket.Conn) relayEnd {
	for {
		typ, b, err := up.Read(ctx)
		if err != nil {
			return relayEnd{err: err}
		}
		if bytes.Contains(b, []byte(`"session.`)) || bytes.Contains(b, []byte(`"error"`)) {
			ev := object(b)
			switch str(ev["type"]) {
			case "error": // a refused format is no longer pending
				rl.mu.Lock()
				rl.pending = 0
				rl.mu.Unlock()
			case "session.created", "session.updated":
				if bps := formatRate(at(ev["session"], "audio", "input", "format")); bps > 0 {
					rl.mu.Lock()
					rl.rate, rl.pending = bps, 0
					rl.mu.Unlock()
				}
			}
		}
		rl.bytesOut.Add(int64(len(b)))
		if err := cl.Write(ctx, typ, b); err != nil {
			return relayEnd{fromCaller: true, err: err}
		}
	}
}

// inspect decides one caller message: forward (nil, nil), answer with an error
// event, or end the session. Only events of the dialect pass, because a grant
// for transcription is not a grant for a voice agent.
func (rl *relay) inspect(typ websocket.MessageType, b []byte) (refuse []byte, end *relayEnd) {
	ev := object(b)
	if typ != websocket.MessageText || ev == nil || !uniqueKeys(b) {
		return nil, &relayEnd{code: "invalid_event", msg: "messages must be JSON objects in text frames, without duplicate members"}
	}
	id := str(ev["event_id"])
	switch t := str(ev["type"]); t {
	case "input_audio_buffer.commit", "input_audio_buffer.clear":
		if k := unlisted(b, "type", "event_id"); k != "" {
			return errorEvent("field_not_allowed", k+" is not allowed", id), nil
		}
	case "session.update":
		s := ev["session"]
		for _, m := range []struct {
			raw  json.RawMessage
			keys []string
		}{
			{b, []string{"type", "event_id", "session"}},
			{s, []string{"type", "audio", "include"}},
			{at(s, "audio"), []string{"input"}},
			{at(s, "audio", "input"), []string{"format", "transcription", "noise_reduction", "turn_detection"}},
			{at(s, "audio", "input", "format"), []string{"type", "rate"}},
			{at(s, "audio", "input", "transcription"), []string{"model", "language", "prompt"}},
		} {
			if k := unlisted(m.raw, m.keys...); k != "" {
				return errorEvent("field_not_allowed", k+" is not allowed", id), nil
			}
		}
		if k := str(at(s, "type")); k != "transcription" {
			return errorEvent("invalid_value", "session.type must be transcription", id), nil
		}
		model := at(s, "audio", "input", "transcription", "model")
		named := model != nil && string(model) != "null"
		if named && !contains(rl.op.Models, str(model)) {
			return errorEvent("model_not_allowed", "model is not granted", id), nil
		}
		if f := at(s, "audio", "input", "format"); f != nil && string(f) != "null" {
			bps := formatRate(f)
			if bps == 0 {
				return errorEvent("invalid_value", "audio format is not supported", id), nil
			}
			rl.mu.Lock()
			busy := rl.pending != 0 && rl.pending != bps
			if !busy {
				rl.pending = bps
			}
			rl.mu.Unlock()
			if busy { // one unanswered change at a time, or the count loses track
				return errorEvent("invalid_value", "wait for session.updated before changing the audio format again", id), nil
			}
		}
		rl.modelNamed = rl.modelNamed || named
	case "input_audio_buffer.append":
		if k := unlisted(b, "type", "event_id", "audio"); k != "" {
			return errorEvent("field_not_allowed", k+" is not allowed", id), nil
		}
		if !rl.modelNamed {
			return nil, &relayEnd{code: "model_required", msg: "name a model in session.update before sending audio"}
		}
		if !rl.spend(base64Len(ev["audio"])) {
			return nil, &relayEnd{code: "token_limit_exceeded", msg: "audio seconds per day exceeded"}
		}
	default:
		return errorEvent("unsupported_event", "event is not part of "+dialectOpenAITranscription, id), nil
	}
	return nil, nil
}

// spend counts n bytes of audio and reports whether they fit the budget.
// Until the upstream confirms a new format the lower rate counts, so asking
// for a format it will refuse does not make audio cheaper.
func (rl *relay) spend(n int64) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	bps := rl.rate
	if rl.pending > 0 && rl.pending < bps {
		bps = rl.pending
	}
	secs := float64(n) / float64(bps)
	if rl.budget >= 0 && rl.audio+secs > float64(rl.budget)+1e-6 {
		return false
	}
	rl.audio += secs
	return true
}

// audioSeconds rounds up: a started second is a second.
func (rl *relay) audioSeconds() int64 {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	n := int64(rl.audio)
	if rl.audio-float64(n) > 1e-6 {
		n++
	}
	return n
}

// object decodes a JSON object with exact key names. A struct would also match
// "Type" for "type" and could read another event than the upstream does.
func object(b []byte) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// uniqueKeys reports whether no object in b names a member twice. Parsers
// disagree on which one counts, and the bytes are forwarded as they came, so a
// duplicate could show the upstream something other than what was checked.
func uniqueKeys(b []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(b))
	var seen []map[string]bool // one per open container, nil for an array
	key := false               // the next string is a member name
	for {
		tok, err := dec.Token()
		if err != nil {
			return errors.Is(err, io.EOF)
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				seen, key = append(seen, map[string]bool{}), true
				continue
			case '[':
				seen, key = append(seen, nil), false
				continue
			}
			seen = seen[:len(seen)-1]
		case string:
			if key {
				if seen[len(seen)-1][v] {
					return false
				}
				seen[len(seen)-1][v], key = true, false
				continue
			}
		}
		key = len(seen) > 0 && seen[len(seen)-1] != nil
	}
}

// unlisted returns a member of b that is not in keys, or "".
func unlisted(b json.RawMessage, keys ...string) string {
	for k := range object(b) {
		if !contains(keys, k) {
			return k
		}
	}
	return ""
}

func at(b json.RawMessage, path ...string) json.RawMessage {
	for _, k := range path {
		b = object(b)[k]
	}
	return b
}

func str(b json.RawMessage) string {
	var s string
	_ = json.Unmarshal(b, &s)
	return s
}

// formatRate is the bytes per second of an audio format, 0 if unknown.
func formatRate(f json.RawMessage) int64 {
	switch str(at(f, "type")) {
	case "audio/pcm":
		var rate int64 = defaultPCMRate
		if raw := at(f, "rate"); raw != nil && json.Unmarshal(raw, &rate) != nil || rate <= 0 || rate > 1<<20 {
			return 0
		}
		return 2 * rate
	case "audio/pcmu", "audio/pcma":
		return 8000
	}
	return 0
}

// base64Len is the decoded length of a base64 JSON string.
func base64Len(raw json.RawMessage) int64 {
	s := bytes.TrimRight(bytes.Trim(raw, `"`), "=")
	return int64(len(s)) * 3 / 4
}

func errorEvent(code, msg, causedBy string) []byte {
	e := map[string]any{"type": "invalid_request_error", "code": code, "message": msg, "param": nil, "event_id": nil}
	if causedBy != "" {
		e["event_id"] = causedBy
	}
	b, _ := json.Marshal(map[string]any{"type": "error", "event_id": "event_gw_" + code, "error": e})
	return b
}
