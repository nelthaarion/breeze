package workflow

// codec.go — what an execution carries, and how it reaches the Store.
//
// An execution carries a payload (the event that triggered it, or what [Engine.Run] was
// given) and metadata (what steps put in the context with [Context.Set]). Both are
// persisted with the execution so that [Engine.Resume] can hand them back; this file is the
// part that turns them into bytes and back.

import (
	"context"
	"fmt"
	"time"

	"github.com/nelthaarion/go-json-plus"
)

// PayloadCodec turns the payload and the metadata values of an execution into the bytes the
// [Store] keeps, and back.
//
// The default, [JSONCodec], writes plain JSON — readable by anyone who can read the store.
// That is a decision worth making on purpose: a payload is usually the event that started the
// workflow, and metadata is whatever steps chose to share, so either can hold a token, an
// address, a card number. Supply a codec that encrypts, or redacts, when the store is not
// trusted with that. Returning no bytes from Encode (nil, nil) persists nothing for that
// value, and a resumed execution then simply does not have it.
//
// Encode and Decode must be safe for concurrent use. A panic in either is recovered and
// treated as an error.
type PayloadCodec interface {
	// Encode returns the bytes to persist for v.
	Encode(v any) ([]byte, error)
	// Decode reads data, as produced by Encode, into into, which is a pointer. It is called
	// with the type a step asks for ([Payload]) or with *any (metadata).
	Decode(data []byte, into any) error
}

// JSONCodec is the default [PayloadCodec]: github.com/nelthaarion/go-json-plus.
//
// A value comes back as what JSON makes of it: a payload decodes into the struct a step asks
// for, but a metadata value, whose type is not recorded, comes back as string, bool, float64
// (every number, integers included), []any or map[string]any. A value that JSON cannot
// represent — a channel, a function — cannot be persisted, and is reported through
// [Config.OnStoreError] instead.
type JSONCodec struct{}

// Encode implements [PayloadCodec].
func (JSONCodec) Encode(v any) ([]byte, error) { return json.Marshal(v) }

// Decode implements [PayloadCodec].
func (JSONCodec) Decode(data []byte, into any) error { return json.Unmarshal(data, into) }

// safeEncode calls the codec, turning a panic into an error.
func safeEncode(c PayloadCodec, v any) (b []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			b, err = nil, fmt.Errorf("codec panicked: %v", r)
		}
	}()
	return c.Encode(v)
}

// safeDecode calls the codec, turning a panic into an error.
func safeDecode(c PayloadCodec, data []byte, into any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("codec panicked: %v", r)
		}
	}()
	return c.Decode(data, into)
}

// encodePayload returns the bytes to persist for an execution's payload, or nil. A payload the
// codec cannot encode is reported and not persisted; the execution carries on with it in memory.
func (e *Engine) encodePayload(execID string, payload any) []byte {
	if payload == nil {
		return nil
	}
	b, err := safeEncode(e.codec, payload)
	if err != nil {
		e.storeFailed("encode-payload", execID, err)
		return nil
	}
	return b
}

// encodeMeta returns the metadata in its persisted form: one encoded value per key. A value the
// codec cannot encode is reported and left out, so one bad value does not cost the rest.
func (e *Engine) encodeMeta(execID string, meta map[string]any) map[string]string {
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		b, err := safeEncode(e.codec, v)
		if err != nil {
			e.storeFailed("encode-metadata", execID, fmt.Errorf("%q: %w", k, err))
			continue
		}
		if len(b) == 0 {
			continue
		}
		out[k] = string(b)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// decodeMeta is the inverse of encodeMeta. A value that cannot be decoded is reported and left
// out.
func (e *Engine) decodeMeta(execID string, persisted map[string]string) map[string]any {
	out := make(map[string]any, len(persisted))
	for k, s := range persisted {
		var v any
		if err := safeDecode(e.codec, []byte(s), &v); err != nil {
			e.storeFailed("decode-metadata", execID, fmt.Errorf("%q: %w", k, err))
			continue
		}
		out[k] = v
	}
	return out
}

// persistMetadata writes the metadata to the Store if a step has changed it since it was last
// written, and does nothing — cheaply — if not. It is called as a step finishes, before the step
// is recorded as completed: a step that is recorded as done is never run again, so what it
// stored in the context has to be on disk no later than that fact is.
//
// Parallel steps may call it at once. persistMu makes the last writer the one with the latest
// snapshot, and the engine's main goroutine does not touch rec while steps are running.
func (e *Engine) persistMetadata(ctx context.Context, wctx *Context, rec *WorkflowRecord) {
	if !wctx.dirty.Load() {
		return
	}
	wctx.persistMu.Lock()
	defer wctx.persistMu.Unlock()
	if !wctx.dirty.Swap(false) {
		return // another step wrote it while this one waited
	}
	rec.Metadata = e.encodeMeta(rec.ExecutionID, wctx.metaSnapshot())
	rec.UpdatedAt = time.Now()
	// Detached from the execution's context for the reason setState is: that context is cancelled
	// exactly when the execution is ending.
	if err := e.store.UpdateWorkflow(context.WithoutCancel(ctx), *rec); err != nil {
		e.storeFailed("update-workflow", rec.ExecutionID, err)
		wctx.dirty.Store(true) // try again with the next step
	}
}

// refreshMetadata brings rec.Metadata up to date without a store write of its own, for the
// moments when the engine is about to write rec anyway.
func (e *Engine) refreshMetadata(wctx *Context, rec *WorkflowRecord) {
	if wctx.dirty.Swap(false) {
		rec.Metadata = e.encodeMeta(rec.ExecutionID, wctx.metaSnapshot())
	}
}
