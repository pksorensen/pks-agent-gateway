package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// rtUpstream is a fake transcription server: it records what reaches it,
// answers session.update, and sends one event no SDK knows after each append.
type rtUpstream struct {
	*httptest.Server
	got    chan string
	query  chan string
	closed chan websocket.StatusCode
}

const unknownEvent = `{"type":"conversation.item.input_audio_transcription.intermediate", "intermediate":"hej", "obfuscation":"x"}`

func newRTUpstream(t *testing.T) *rtUpstream {
	u := &rtUpstream{got: make(chan string, 4096), query: make(chan string, 16), closed: make(chan websocket.StatusCode, 16)}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.query <- r.URL.RawQuery + "|" + r.Header.Get("Authorization")
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(-1)
		ctx := context.Background()
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000}}}}}`))
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				u.closed <- websocket.CloseStatus(err)
				return
			}
			u.got <- string(b)
			ev := object(b)
			switch str(ev["type"]) {
			case "session.update":
				_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated","session":`+string(ev["session"])+`}`))
			case "input_audio_buffer.append":
				_ = c.Write(ctx, websocket.MessageText, []byte(unknownEvent))
			case "input_audio_buffer.clear":
				_ = c.Close(4001, "upstream says bye")
				u.closed <- 0
				return
			}
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func relayOp(extra map[string]any) map[string]any {
	op := map[string]any{"id": "realtime", "method": "GET", "path": "/mai/v1/realtime", "websocket": true,
		"meter": "audio", "dialect": dialectOpenAITranscription, "models": []string{"m1"}}
	for k, v := range extra {
		op[k] = v
	}
	return op
}

const update16k = `{"type":"session.update","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcm","rate":16000},"transcription":{"model":"m1"}}}}}`

func appendEvent(seconds float64) string {
	return `{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(make([]byte, int(seconds*32000))) + `"}`
}

func send(t *testing.T, c *websocket.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func (g *gw) dialRelay(key, query string) (*websocket.Conn, *http.Response, error) {
	g.t.Cleanup(func() { // a session writes its usage after the caller has gone
		for i := 0; i < 500; i++ {
			g.lane.limits.mu.Lock()
			n := g.lane.limits.streams["test/site"]
			g.lane.limits.mu.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		g.t.Error("a stream slot leaked")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, g.srv.URL+"/apis/test/speech-stream/mai/v1/realtime"+query,
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
}

// openRelay dials and configures a 16 kHz session.
func openRelay(t *testing.T, g *gw, up *rtUpstream, key string) *websocket.Conn {
	t.Helper()
	c, _, err := g.dialRelay(key, "?intent=transcription")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	readText(t, c) // session.created
	send(t, c, update16k)
	readText(t, c) // session.updated
	if got := <-up.got; got != update16k {
		t.Fatalf("session.update changed: %s", got)
	}
	return c
}

// readCut reads until the session ends: the error code seen and the close.
func readCut(t *testing.T, c *websocket.Conn) (code string, ce websocket.CloseError) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			if !errors.As(err, &ce) {
				t.Fatalf("no close frame: %v", err)
			}
			return code, ce
		}
		if ev := object(b); str(ev["type"]) == "error" {
			code = str(at(ev["error"], "code"))
		}
	}
}

func TestRelayForwardsAndMeters(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), nil)
	c := openRelay(t, g, up, key)
	if q := <-up.query; q != "intent=transcription|Bearer "+canary {
		t.Fatalf("upstream request: %s", q)
	}
	for _, s := range []float64{0.5, 3, 0.7} { // 3 s is 128 KiB, over the library's default limit
		msg := appendEvent(s)
		send(t, c, msg)
		if got := <-up.got; got != msg {
			t.Fatalf("append of %v s changed on the way", s)
		}
		if _, got := readText(t, c); got != unknownEvent {
			t.Fatalf("unknown event changed: %s", got)
		}
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	if code := <-up.closed; code != websocket.StatusNormalClosure {
		t.Fatalf("upstream close: %v", code)
	}
	// 4.2 s of audio in a much shorter session.
	if rec := waitUsage(t, g, 1)[0]; rec.Status != 101 || rec.AudioSeconds != 5 || rec.DurationMs > 3000 || rec.EndReason != "" {
		t.Fatalf("usage: %+v", rec)
	}
}

func TestRelayModelInURL(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), nil)
	for q, want := range map[string]int{"?model=other": 403, "?model=m1&model=other": 403, "?model=m1&intent=conversation": 400, "?call_id=rtc_1": 400,
		"?intent=transcription&intent=conversation": 400} {
		if _, resp, err := g.dialRelay(key, q); err == nil || resp == nil || resp.StatusCode != want {
			t.Fatalf("%s: %v %v", q, resp, err)
		}
	}
	if len(up.query) != 0 {
		t.Fatal("refused session reached the upstream")
	}
	c, _, err := g.dialRelay(key, "?model=m1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	if q := <-up.query; !strings.HasPrefix(q, "intent=transcription|") {
		t.Fatalf("upstream query: %s", q)
	}
}

func TestRelayRefusesEventsOutsideTheGrant(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), nil)
	c := openRelay(t, g, up, key)
	for msg, want := range map[string]string{
		`{"type":"response.create","event_id":"e1"}`:                                                                                                    "unsupported_event",
		`{"type":"session.update","event_id":"e1","session":{"type":"realtime"}}`:                                                                       "invalid_value",
		`{"type":"session.update","event_id":"e1","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"big"}}}}}`:              "model_not_allowed",
		`{"type":"session.update","event_id":"e1","Type":"input_audio_buffer.commit","session":{"type":"transcription"}}`:                               "field_not_allowed",
		`{"type":"session.update","event_id":"e1","session":{"type":"transcription","model":"big"}}`:                                                    "field_not_allowed",
		`{"type":"session.update","event_id":"e1","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"m1","Model":"big"}}}}}`: "field_not_allowed",
		`{"type":"input_audio_buffer.append","event_id":"e1","audio":"AAAA","service_tier":"priority"}`:                                                 "field_not_allowed",
	} {
		send(t, c, msg)
		_, out := readText(t, c)
		if e := object([]byte(out))["error"]; str(at(e, "code")) != want || str(at(e, "event_id")) != "e1" {
			t.Fatalf("%s -> %s", msg, out)
		}
	}
	if len(up.got) != 0 {
		t.Fatalf("refused event reached the upstream: %s", <-up.got)
	}
	_ = c.CloseNow()
	for _, msg := range []string{
		"not json",
		`{"type":"response.create","type":"input_audio_buffer.commit"}`,
		`{"type":"input_audio_buffer.append","audio":"` + strings.Repeat("A", 4000) + `","audio":"AAAA"}`,
		`{"type":"input_audio_buffer.append","audio":"AAAA","\u0061udio":"AAAA"}`,
		`{"type":"session.update","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"big","model":"m1"}}}}}`,
	} {
		c := openRelay(t, g, up, key)
		send(t, c, msg)
		if code, ce := readCut(t, c); code != "invalid_event" || ce.Code != 1008 || len(up.got) != 0 {
			t.Fatalf("%.80s: %s %v forwarded=%d", msg, code, ce, len(up.got))
		}
	}
}

func TestRelayAudioNeedsModel(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), nil)
	c, _, err := g.dialRelay(key, "?model=m1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	send(t, c, appendEvent(0.1))
	if code, ce := readCut(t, c); code != "model_required" || ce.Code != 1008 || len(up.got) != 0 {
		t.Fatalf("%s %v", code, ce)
	}
}

func TestRelayQuotaCountsAudioNotTime(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), map[string]any{"audioSecondsPerDay": 2})
	c := openRelay(t, g, up, key)
	for i := 0; i < 5; i++ {
		send(t, c, appendEvent(0.5))
	}
	if code, ce := readCut(t, c); code != "token_limit_exceeded" || ce.Code != 1008 || ce.Reason != "token_limit_exceeded" || len(up.got) != 4 {
		t.Fatalf("%s %v forwarded=%d", code, ce, len(up.got))
	}
	if rec := waitUsage(t, g, 1)[0]; rec.AudioSeconds != 2 || rec.EndReason != "token_limit_exceeded" {
		t.Fatalf("usage: %+v", rec)
	}
	if _, resp, err := g.dialRelay(key, ""); err == nil || resp.StatusCode != 429 {
		t.Fatalf("spent quota admitted: %v", err)
	}
}

// A format the upstream has not confirmed must not make audio cheaper.
func TestRelayUnconfirmedFormat(t *testing.T) {
	rl := &relay{op: &Operation{Models: []string{"m1"}}, budget: -1, rate: 32000}
	rl.inspect(websocket.MessageText, []byte(strings.Replace(update16k, "16000", "1000000", 1)))
	rl.inspect(websocket.MessageText, []byte(appendEvent(3)))
	if n := rl.audioSeconds(); n != 3 {
		t.Fatalf("charged %d s, want 3", n)
	}
	if refuse, _ := rl.inspect(websocket.MessageText, []byte(update16k)); refuse == nil {
		t.Fatal("a second change was let through while the first is unanswered")
	}
}

func TestUniqueKeys(t *testing.T) {
	for in, want := range map[string]bool{
		`{"a":1,"b":{"a":1},"c":[{"a":1},{"a":2},"a","a"]}`: true,
		`{"a":"a","b":["b"],"c":null}`:                      true,
		`{"a":1,"a":1}`:                                     false,
		`{"x":[1,{"a":[],"b":{},"a":2}]}`:                   false,
		`{"x":{},"y":[],"x":0}`:                             false,
	} {
		if uniqueKeys([]byte(in)) != want {
			t.Errorf("%s: want %v", in, want)
		}
	}
}

func TestRelayRevokedMidSession(t *testing.T) {
	for _, sending := range []bool{false, true} {
		up := newRTUpstream(t)
		g := newTestGateway(t, nil)
		g.lane.recheckEvery = 50 * time.Millisecond
		key := provisionStream(g, up.URL, relayOp(nil), nil)
		c := openRelay(t, g, up, key)
		time.Sleep(200 * time.Millisecond) // several re-checks pass while the grant holds
		if sending {
			go func() {
				for c.Write(context.Background(), websocket.MessageText, []byte(appendEvent(0.1))) == nil {
					time.Sleep(5 * time.Millisecond)
				}
			}()
		}
		st, _ := g.lane.root.Owner("test")
		p, err := st.GetPrincipal("site")
		if err != nil {
			t.Fatal(err)
		}
		p.Disabled = true
		if err := st.put(kindPrincipal, p.ID, p); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if code, ce := readCut(t, c); code != "access_revoked" || ce.Code != 1008 || ce.Reason != "access_revoked" {
			t.Fatalf("sending=%v: %s %v", sending, code, ce)
		}
		if el := time.Since(started); el > time.Second {
			t.Fatalf("sending=%v: cut after %v", sending, el)
		}
		select {
		case <-up.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream left open")
		}
		if rec := waitUsage(t, g, 1)[0]; rec.EndReason != "access_revoked" {
			t.Fatalf("usage: %+v", rec)
		}
	}
}

func TestRelaySessionExpiryAndUpstreamClose(t *testing.T) {
	up := newRTUpstream(t)
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(map[string]any{"maxSessionSeconds": 1}), nil)
	if code, ce := readCut(t, openRelay(t, g, up, key)); code != "session_expired" || ce.Code != 1008 {
		t.Fatalf("%s %v", code, ce)
	}
	c := openRelay(t, g, up, key)
	send(t, c, `{"type":"input_audio_buffer.clear"}`)
	if _, ce := readCut(t, c); ce.Code != 4001 || ce.Reason != "upstream says bye" {
		t.Fatalf("upstream close not passed on: %v", ce)
	}
}

// The upstream's refusal reaches the caller as HTTP; the secret, here in the
// upstream URL, reaches neither the caller nor the log.
func TestRelayUpstreamRefusal(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(io.Discard)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("k") != canary {
			t.Error("credential not injected")
		}
		w.Header().Set("Retry-After", "7")
		jsonError(w, "upstream is full", http.StatusTooManyRequests)
	}))
	g := newTestGateway(t, nil)
	key := provisionStream(g, up.URL, relayOp(nil), nil)
	st, _ := g.lane.root.Owner("test")
	cred, err := st.GetCredential("foundry")
	if err != nil {
		t.Fatal(err)
	}
	cred.Inject = Injection{Query: "k"}
	if err := st.put(kindCredential, cred.ID, cred); err != nil {
		t.Fatal(err)
	}
	_, resp, err := g.dialRelay(key, "")
	if err == nil || resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("%v %v", resp, err)
	}
	if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), "upstream is full") {
		t.Fatalf("body: %s", b)
	}
	up.Close()
	_, resp, err = g.dialRelay(key, "")
	if err == nil || resp.StatusCode != 502 {
		t.Fatalf("%v %v", resp, err)
	}
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b)+logs.String(), canary) {
		t.Fatalf("secret leaked: %s %s", b, logs.String())
	}
	for _, rec := range waitUsage(t, g, 2) {
		if rec.AudioSeconds != 0 {
			t.Fatalf("refused session charged: %+v", rec)
		}
	}
}

func TestRelayOperationValidation(t *testing.T) {
	g := newTestGateway(t, nil)
	provisionStream(g, "http://127.0.0.1:1", relayOp(nil), nil)
	for _, extra := range []map[string]any{{"models": nil}, {"models": []string{""}}, {"dialect": "x"}, {"dialect": ""}, {"websocket": false}} {
		if c, out := g.do("PUT", "/api/v1/owners/test/apis/speech-stream/operations/realtime", relayOp(extra), nil); c != 400 {
			b, _ := json.Marshal(extra)
			t.Fatalf("%s: %d %s", b, c, out)
		}
	}
}
