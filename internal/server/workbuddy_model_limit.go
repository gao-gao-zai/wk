package server

import (
	"bytes"
	"encoding/json"
	"log"
	"time"
)

type workBuddyModelLimitStore interface {
	RecordModelLimit(uid, model string, observedAt, resetAt int64) error
}

type workBuddyModelLimitObservation struct {
	store      workBuddyModelLimitStore
	uid, model string
}

func (o workBuddyModelLimitObservation) observe(raw []byte, wrappedHTTPError bool) {
	if o.store == nil || !bytes.Contains(raw, []byte("6004")) || !bytes.Contains(raw, []byte(`"code"`)) {
		return
	}
	observedAt := time.Now()
	if wrappedHTTPError {
		// A gateway can prefix the original business envelope with a diagnostic.
		// Only accept a structured code in the enclosed object.
		if start := bytes.IndexByte(raw, '{'); start > 0 {
			raw = raw[start:]
		}
	}
	reset, found := workBuddyModelLimitInfo(raw, observedAt, 8)
	if !found {
		return
	}
	var resetAt int64
	if !reset.IsZero() {
		resetAt = reset.Unix()
	}
	if err := o.store.RecordModelLimit(o.uid, o.model, observedAt.Unix(), resetAt); err != nil {
		log.Print("workbuddy: failed to persist model limit event")
	}
}

// Look only through provider envelope fields. Completion text and tool
// arguments can themselves contain arbitrary JSON and are not error evidence.
func workBuddyModelLimitInfo(raw []byte, observedAt time.Time, depth int) (time.Time, bool) {
	if depth == 0 || len(raw) == 0 {
		return time.Time{}, false
	}
	var envelope struct {
		Code     json.RawMessage `json:"code"`
		Msg      json.RawMessage `json:"msg"`
		Message  json.RawMessage `json:"message"`
		Data     json.RawMessage `json:"data"`
		Error    json.RawMessage `json:"error"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return time.Time{}, false
	}
	var code json.Number
	found := json.Unmarshal(envelope.Code, &code) == nil && code == "6004"
	if !found {
		for _, child := range [...]json.RawMessage{envelope.Data, envelope.Error, envelope.Response} {
			if reset, ok := workBuddyModelLimitInfo(child, observedAt, depth-1); ok {
				if !reset.IsZero() {
					return reset, true
				}
				found = true
			}
		}
	}
	if found {
		for _, field := range [...]json.RawMessage{envelope.Msg, envelope.Message} {
			var message string
			if json.Unmarshal(field, &message) == nil {
				if reset, ok := parseRateLimitResetTime(message, observedAt); ok {
					return reset, true
				}
			}
		}
	}
	return time.Time{}, found
}
