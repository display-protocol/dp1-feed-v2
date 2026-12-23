package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// A replace that would store the document the feed already holds is not a write.
//
// Why this exists: every committed replace moves the row's generation and ETag and emits
// channel.updated (for a playlist, once per listing channel). A publisher that re-submits its whole
// catalog on a timer therefore made every consumer re-fetch every channel and member, for nothing, on
// every pass. A consumer cannot tell such an event from a real one without doing that fetch, because the
// event carries only the channel URL. The feed is the one place that can see the write changes nothing,
// so it declines it here: no store write, no generation or ETag movement, no event.
//
// "The same document" is identity, not bytes:
//   - the DP-1 §7.1 signing digest (JCS, signatures stripped) is equal, so every signed member is equal;
//   - the signature entries are equal as a multiset once each entry's `ts` is dropped.
//
// `ts` is the single field ignored because §7.1 leaves it outside the cryptography: a publisher that
// re-signs unchanged content moves `ts` and nothing a reader may act on. Everything else on an entry is
// kept, so a signer added or removed, a rotated key, or a changed alg, role or sig is still a real write
// that reaches consumers. Order is ignored because §7.1 gives `signatures` no ordering meaning. This is
// deliberately the rule the catalog consumer already applies to the documents it fetches from this feed,
// so the two cannot disagree about what a change is.
//
// The comparison is made against the document AS THE FEED WOULD STORE IT — after co-signing — rather
// than against the submission. That makes the feed's own entry take part with no special case: the feed
// signs with Ed25519, which is deterministic, so an unchanged payload yields the stored `sig` again and
// only its `ts` differs; a rotated feed key yields a different entry and the write goes through, which
// is how stored documents pick up the new key.
//
// Callers run this only after the request has passed every check a real replace runs (ownership,
// signatures, intent, validation), so a declined write answers exactly the errors a real one would.

// sameDocumentIdentity reports whether cosigned, the document a replace is about to store, has the same
// identity as stored (see above). Any doubt answers false: the caller then performs the ordinary
// conditional write, whose only cost in that case is one redundant event.
func (e *impl) sameDocumentIdentity(stored, cosigned []byte) bool {
	if len(stored) == 0 || len(cosigned) == 0 {
		return false
	}
	storedHash, err := e.dp1.PayloadHash(stored)
	if err != nil {
		return false
	}
	cosignedHash, err := e.dp1.PayloadHash(cosigned)
	if err != nil || storedHash != cosignedHash {
		return false
	}
	storedSigs, err := signatureIdentity(stored)
	if err != nil {
		return false
	}
	cosignedSigs, err := signatureIdentity(cosigned)
	if err != nil {
		return false
	}
	return slices.Equal(storedSigs, cosignedSigs)
}

// signatureIdentity returns the document's signature carriers in a comparable form: every `signatures`
// entry with its `ts` removed, canonically encoded and sorted, preceded by the legacy top-level
// `signature` (DP-1 §7.1.2) under the same treatment. The legacy carrier is included because the signing
// digest excludes it, so nothing else would notice it being added, dropped or changed.
//
// Entries are decoded generically rather than into playlist.Signature so a member that type does not
// model still counts as a difference instead of being silently dropped from the comparison. Numbers are
// kept as their literal text (UseNumber) rather than re-typed through float64.
//
// The only failure is a document whose `signatures` is not an array (or that is not a JSON object at
// all); the caller treats it as "not the same".
func signatureIdentity(raw []byte) ([]string, error) {
	// Members are picked by exact name: a "Signatures" member is content, not a signature carrier.
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, fmt.Errorf("decode signature carriers: %w", err)
	}
	var doc struct {
		Signature  any
		Signatures []any
	}
	for name, dst := range map[string]any{"signature": &doc.Signature, "signatures": &doc.Signatures} {
		if len(members[name]) == 0 {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(members[name]))
		dec.UseNumber()
		if err := dec.Decode(dst); err != nil {
			return nil, fmt.Errorf("decode signature carriers: %w", err)
		}
	}
	entries := make([]string, 0, len(doc.Signatures))
	for _, entry := range doc.Signatures {
		entries = append(entries, canonicalWithoutTS(entry))
	}
	slices.Sort(entries)
	// The legacy carrier leads, outside the sorted run, so it can never be mistaken for an entry. An
	// absent carrier and an explicit null both encode as "null", which is the distinction-free reading
	// the signing digest already takes of them.
	return append([]string{canonicalWithoutTS(doc.Signature)}, entries...), nil
}

// canonicalWithoutTS encodes one decoded signature carrier with object keys sorted (encoding/json sorts
// map keys) and, when it is an object, without its `ts`.
//
// The encoding error is discarded on purpose: v came out of encoding/json's own decoder, so it holds
// only maps, slices, strings, json.Number, bools and nil, none of which Marshal can refuse. Returning an
// error here would add a branch no input can reach.
func canonicalWithoutTS(v any) string {
	if obj, ok := v.(map[string]any); ok {
		delete(obj, "ts")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// channelUnchanged reports whether replacing rec with cosigned and the freshly resolved members would
// change nothing: the document identity is the stored one AND the resolved playlists are the stored
// membership, in order.
//
// Membership is compared after resolution on purpose. A channel document names its members by URL, and a
// remote URL can come to resolve to a different playlist while the document stays identical; re-PUTting
// the document is how a publisher refreshes that, so an identical document alone must not short-circuit.
//
// The membership read is conditional on the generation this request was authorized against. If the
// channel moved since, the store reports no row and this answers false, so the request falls through to
// the conditional write and gets the 409 it would always have had — never a 200 describing a channel
// some other writer has since replaced.
//
// Known gap: declining the write also skips re-recording URI→playlist mappings
// (store.IngestedPlaylist.SourceURI), which a real replace re-asserts for every remote reference. The
// mapping is one row per URI, last writer wins across all channels, and it cascades away with its
// playlist — so it can be stale or missing for a channel whose membership is perfectly current. Example:
// this channel lists U→P; the origin briefly serves Q at U while another channel naming U is written
// (mapping becomes U→Q); the origin reverts. This channel's re-PUT resolves U→P by fetching, matches
// its membership, and is declined, leaving U→Q in the cache. The mapping is only consulted as the
// fallback when an origin is unreachable, so the exposure is: during a later outage of that origin, U
// falls back to Q and the re-PUT becomes a real write to the wrong playlist, corrected by the first
// write after the origin answers again. Closing it means refreshing the mappings on this path too —
// a cache-table write with no generation change and no event — which was left out to keep a declined
// replace free of writes.
func (e *impl) channelUnchanged(ctx context.Context, rec *store.ChannelRecord, cosigned []byte, resolved []store.IngestedPlaylist) bool {
	if !e.sameDocumentIdentity(rec.Raw, cosigned) {
		return false
	}
	members, err := e.store.ChannelMemberIDs(ctx, rec.ID, rec.UpdatedAt)
	if err != nil || len(members) != len(resolved) {
		return false
	}
	for i, id := range members {
		if resolved[i].ID != id {
			return false
		}
	}
	return true
}
