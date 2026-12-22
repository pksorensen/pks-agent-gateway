# ADR 0008: Reading the frames of a WebSocket operation

- Status: **Accepted** 2026-12-22, opt-in per operation
- Extends: [ADR 0007](0007-websocket-operations.md), which stays the default

## Context

ADR 0007 splices the two connections and never reads a frame. A session can then
use any model the credential reaches, runs on after its key is revoked, is charged
for time instead of audio, and is cut without a reason. Unmodified OpenAI SDKs also
fail: the Node SDK always sends `?model=`, and Microsoft's MAI endpoint refuses a
model there for transcription.

## Decision

`"dialect": "openai.realtime.transcription"` on a WebSocket operation makes the
gateway terminate both connections and relay messages. `models` is then required.
Without a dialect nothing changes.

1. **The original bytes are forwarded.** The gateway reads what it must act on and
   never re-serialises, so events it does not know reach the client unchanged.
2. **The upstream is dialed first.** Its refusal is still an HTTP answer. Only a
   session that opened is charged.
3. **The model is checked** in `?model=` and in `session.update`. The upstream gets
   `intent=transcription` and no `model`. Audio needs a model named in
   `session.update` first.
4. **Only the dialect's events pass** (`session.update` of type `transcription`,
   append, commit, clear), and only with the members the dialect lists. Anything
   else gets an `error` event. A message that names a member twice ends the session,
   because the upstream might read the other one. Of the query only `model` and
   `intent` are accepted, and of the headers only `User-Agent` and trace context
   pass, so a caller cannot pick an account or join a call on the shared credential. A transcription
   grant is not a grant for a voice agent.
5. **`"meter": "audio"` counts the audio sent,** rounded up per session, not the
   time. Until the upstream confirms a new format, the lower byte rate counts,
   and a second change has to wait.
   The day's quota is an audio budget and `maxSessionSeconds` still bounds the time.
6. **The grant is checked again every 5 seconds.** A key is checked in full. A
   token may expire during the session, so only what it maps to is re-read.
7. **A cut is an `error` event and then close 1008** with the same code as reason:
   `access_revoked`, `token_limit_exceeded`, `session_expired`, `model_required`,
   `invalid_event`. Usage records it as `endReason`.

## Measured 2026-12-22

Unmodified OpenAI SDKs (Python 3.74.1, Node 6.49.0) ran through the gateway to MAI
on Foundry and to self-hosted SGLang. The gateway's seconds equalled MAI's own usage
(13, 15, 9, 12). A principal disabled during a session was cut about 4 seconds later.
Node needs `options.createConnection` over plain `http`; that is the SDK, not the
gateway.

## Limits

- Audio is charged when the session ends, so parallel sessions can together overrun
  the day by up to `maxStreams` times what was left.
- Text for audio still being processed when a session is cut is lost.
- `runner://` upstreams use the same code but are untested.
- Browsers are not callers: they cannot send the key in a header.
