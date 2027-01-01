package main

import (
	"context"
	"slices"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/khatru"
	"fiatjaf.com/nostr/khatru/policies"
)

const KindGiftWrap = nostr.KindGiftWrap

func hexValues[T interface{ Hex() string }](values []T) []string {
	result := make([]string, len(values))
	for i, v := range values {
		result[i] = v.Hex()
	}
	return result
}

// Stored queries and counts enforce the same recipient check in PostgreSQL
// before applying limits. A connection can authenticate several keys.
func canRead(keys []nostr.PubKey, event nostr.Event) bool {
	if event.Kind != KindGiftWrap {
		return true
	}
	for _, key := range keys {
		if event.Tags.FindWithValue("p", key.Hex()) != nil {
			return true
		}
	}
	return false
}

func checkRecipients(ctx context.Context, f nostr.Filter) (bool, string) {
	if !slices.Contains(f.Kinds, KindGiftWrap) {
		return false, ""
	}
	keys := khatru.GetAllAuthed(ctx)
	if len(keys) == 0 {
		return true, "auth-required: authentication required to query direct messages"
	}
	if recipients, ok := f.Tags["p"]; ok && len(f.Kinds) == 1 {
		for _, key := range keys {
			if slices.Contains(recipients, key.Hex()) {
				return false, ""
			}
		}
		return true, "restricted: you may only query direct messages addressed to you"
	}
	return false, ""
}

func ProtectGiftWraps(r *khatru.Relay) {
	r.OnCount = checkRecipients
	r.OnRequest = func(ctx context.Context, f nostr.Filter) (bool, string) {
		if reject, msg := policies.NoComplexFilters(ctx, f); reject {
			return true, msg
		}
		// Live-only requests are guarded on each broadcast, including after AUTH.
		if f.LimitZero {
			return false, ""
		}
		return checkRecipients(ctx, f)
	}
	r.PreventBroadcast = func(ws *khatru.WebSocket, _ nostr.Filter, e nostr.Event) bool {
		return !canRead(ws.AuthedPublicKeys, e)
	}
}
