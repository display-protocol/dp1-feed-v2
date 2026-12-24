# API Design

**Normative contract:** [`api/openapi.yaml`](../api/openapi.yaml). Handlers, DTOs, status codes, and error bodies must stay aligned with that spec; drift is a bug.

**Companion:** [`docs/architecture.md`](architecture.md) describes process and package boundaries; this document covers the public HTTP surface only.

---

## Base URL and versioning

- All product routes live under **`/api/v1`** (plus root **`/health`** and **`/api/v1/health`** for liveness).
- **`GET /api/v1`** returns deployment metadata (name, version, `extensionsEnabled`, endpoint map).
- Version bumps are explicit path changes (e.g. a future `/api/v2`); do not overload semantics under `v1` without updating the spec and clients.

---

## Resource naming and URL shape

- **Plural resource segments:** `/api/v1/playlists`, `/api/v1/channels`, `/api/v1/playlist-items`, `/api/v1/profiles`.
- **Multi-word segments** use **kebab-case** (e.g. `playlist-items`).
- **Single resource:** `/api/v1/playlists/{id}` where `{id}` is UUID or **slug** (same pattern for channels).

**Playlist-groups are gone.** DP-1 removed the beta Playlist-Group (Exhibition) object on 2026-07-31;
Channels supersede it. Every `/api/v1/playlist-groups` route (list, read, create, replace, delete) is
unregistered and answers the generic **`404` `not_found`** through the router's NoRoute handler — no
`410` and no bespoke handler, so a removed route reads exactly like any other missing endpoint. The one
remaining trace is the `playlist-group` list filter: a non-empty `?playlist-group=` on
`GET /api/v1/playlists` or `GET /api/v1/playlist-items` is a **`400` `bad_request`** whose message points
at `channel`. It is refused rather than ignored because an ignored filter would hand back the unfiltered
list with a `200` that looks correct. Rows already stored in `playlist_groups` / `playlist_group_members`
stay in the database for storage only: the application never reads or writes them, though deleting a
playlist still cascades its membership rows out of `playlist_group_members` (see `docs/architecture.md`).

**Profiles are keyed by the person's `entity.id`** (a UUID, never a slug): `/api/v1/profiles/{id}`, one
stored Profile per (id, signer). `GET /api/v1/profiles/{did}` remains as a read-only alias for the
Profiles published before ids. See *Profiles* below.

Path parameter name in OpenAPI for collections is `id` (UUID or slug), not two separate path params.
**Feed-wide resolution rule:** a value that parses as a UUID is an id and is looked up by id only;
anything else is a slug. There is no fallback from a missing id to a slug of the same text, on
lookups or on list filters, so a slug that is itself a UUID string is reachable only through the
resource's id. The alternative — try the id, then the slug — would make the meaning of one request
change the moment a resource with that id is created (create is open and ids are client-chosen), and
would let a lookup resolve a value a filter could not, or vice versa.

---

## JSON and content type

- Requests and responses use **`application/json`** unless otherwise noted.
- Response field naming follows the **Go/json tags** used in handlers and DP-1-aligned bodies (e.g. list envelope uses **`items`**, **`hasMore`**, optional **`cursor`**). Follow existing OpenAPI schemas and `internal/httpserver` DTOs when adding fields.
- **Document bodies are decoded strictly** (`EnableDecoderDisallowUnknownFields`, recursively), so the member set the feed accepts is exactly what the request schemas declare — a member the schema omits is a **`400`**, not a silently dropped field, because dropping it would change the bytes the client signed. The accepted set therefore tracks the `dp1-go` version in `go.mod`, and the two move together: a dependency bump that widens a document struct is also a change to `api/openapi.yaml`. With the members below — which arrived with dp1#55, in dp1-go v0.7.0 and v0.7.2, and were not widened again through v0.10.0 — that set includes a playlist's **`openAt`** and **`links`**, a note's **`title`** and **`author`** on the playlist and on its items, the full identity-extension **`Entity`** — `id`, `role`, `location`, `addresses`, `avatar`, `biographies`, `links` — on `curators[]`, `publisher` and a note's `author`, and, since v0.7.3 (dp1-go#17, playlists extension §3.8, dp1#63), a playlist's **`satellites[]`**. dp1-go is currently pinned (`go.mod` `replace`, until it is tagged) to display-protocol/dp1-go#23, which adds **`ref`** to the `Entity` — an absolute URI of the entity's signed Profile, which requires `key` — so `curators[].ref`, `publisher.ref` and a note author's `ref` are now accepted members.

---

## ETag and conditional GET (single resources)

**Scope (API v1):** Strong **ETag** support applies only to **GET** of a **single** resource by path:

- `GET /api/v1/playlists/{id}`
- `GET /api/v1/channels/{id}` (when extensions are enabled)
- `GET /api/v1/playlist-items/{id}`

**Not in scope for v1:** Paginated **list** GETs (`/playlists`, `/channels`, `/playlist-items`) and metadata endpoints (`/health`, **`GET /api/v1`**) do **not** send `ETag`. Clients should not rely on conditional requests for those routes until explicitly documented in a future revision.

**Semantics:**

- **`ETag` response header:** Strong entity-tag, a quoted **SHA-256** hexadecimal digest.
  - For **playlists and playlist-items** it is computed over the **exact UTF-8 JSON bytes** of the response body, so it changes exactly when the encoded JSON would change.
  - For **channels** it is computed over those bytes **plus the channel's current member state** — each listed playlist's id and stored generation, in membership order. A channel document lists its members by URL only and is served byte-for-byte as signed, so the bytes alone cannot reflect a member being replaced or deleted; the tag does. Consequence: after a member `PUT` or `DELETE`, a conditional `GET` with the old tag returns **`200`** with a **byte-identical** body and a **new** tag. That `200` is the signal to re-check the channel's members; do not treat an unchanged body as "nothing changed". The channel's own `updated_at`-based generation (the `409` check and the membership cursor) does **not** move on a member edit.
- **`If-None-Match` request header (optional):** If the value matches the current ETag for that resource, the server responds with **`304 Not Modified`** and an **empty** body. This avoids re-downloading unchanged documents.
- **`If-None-Match: *`** does not produce 304 when a representation exists (normal HTTP semantics).

**Compatibility:** ETag values are opaque; clients should store and resend them verbatim and must not recompute them from the body. Future list-ETag support, if added, will be documented separately in OpenAPI and this document.

---

## Channel notifications (webhooks)

When notification clients are configured (see `DEVELOPMENT.md`), the feed delivers a signed `channel.added`, `channel.updated` or `channel.deleted` event carrying the canonical channel URL after the mutation commits. Events are best-effort and request-path only.

**A member playlist write is a channel change.** `PUT` or `DELETE` of a playlist emits **`channel.updated` once for every channel that lists it**, in addition to changing each such channel's `ETag` (above). The event does not say which member changed or whether the channel document itself changed — the document bytes may be identical — so a consumer should re-fetch the channel and its members rather than short-circuit on a document hash. After a member `DELETE` the channel keeps listing the deleted URI, which now resolves to `404` (see "Reference-only ingest"). Fan-out is paced, not capped: with many listing channels, delivery proceeds a few at a time within the request's remaining deadline, and channels not reached in time are not notified — the same best-effort posture every channel event has.

**A `PUT` that changes nothing is not a write.** When the submitted document is the one already stored, the feed answers **`200`** with the stored document and does nothing else: the stored bytes, the generation behind the `409` check, the `ETag` (the playlist's, and that of every channel listing it) and the feed's own signature all stand, and **no `channel.updated` is emitted**. A publisher may therefore re-submit its whole catalog on a schedule without making consumers re-fetch it.

- **What "the same document" means.** The DP-1 §7.1 signing digest is equal — so every signed member is equal — and the `signatures` entries are equal as a multiset once each entry's **`ts`** is ignored (a legacy top-level `signature` is compared the same way). `ts` is the one field ignored because §7.1 leaves it outside the cryptography: re-signing unchanged content moves `ts` and nothing a reader may act on. Anything else is a real write that reaches consumers: a signer added or removed, a different key, or a changed `alg`, `role` or `sig`. Entry order is not a difference. The feed's own signature does not make a submission "changed": submitting a document back exactly as a `GET` served it is a no-op too. The one exception is deliberate — after the operator **rotates the feed's signing key**, the first `PUT` of each document is a real write, so stored documents pick up the new key's signature; consumers see one `channel.updated` per document as publishers next re-submit, then quiet again.
- **Channels also compare membership.** A channel document names its members by URL, and a URL can come to resolve to a different playlist while the document stays identical. A channel `PUT` therefore still resolves every reference, exactly as before, and is a no-op only when the document **and** the resolved playlists, in order, are what is stored. Re-submitting an unchanged channel remains the way to pick up a reference that now resolves elsewhere.
- **Every check still runs first.** Ownership, signatures, the `authorization` intent (freshness and `payloadHash` included), validation and reference resolution are all applied before the comparison, so an unchanged `PUT` answers exactly the errors a changed one would. It is not a way to probe a resource without authority over it.
- **The response is the stored document**, which carries the signature `ts` values from the write that stored it, not the ones just submitted. The response does not say whether a write happened; compare `ETag`s across a `GET` if you need to know.

---

**Playlists extension fields:**

- **`note`** — optional text note with display duration at both **playlist level** and **playlist item level**. When present, contains `text` (required) and optional `duration` (seconds, defaults to 20), `title` (a heading above the text) and `author` (an identity `Entity`; absent means the curators wrote it). Part of the DP-1 playlists extension (`extension/playlists`).
- **`displayAt`** — optional ISO 8601 datetime on a playlist item (same level as `source`, not inside `display`). Under playlist extension validation, accepted wire forms per §3.5.2 are local datetime with seconds and no timezone (`2026-07-21T00:00:00`, display-locale local), or absolute RFC 3339 date-time with `Z`/colon offset. Date-only (`YYYY-MM-DD`) and compact offset without colon are **not** accepted by that extension validator. This feed stores and returns the item metadata; it does not compute playback eligibility.
- **`inlineManifest`** — optional complete Ref Manifest carried on a playlist item (same level as `source`) instead of behind `ref`, per §3.6. Under playlist extension validation it is checked against the unmodified ref-manifest schema, so a malformed manifest fails the whole write with **`400`**. With extensions **off**, the core schema does not describe the field and core DP-1 tolerates unknown ones, so the manifest is stored and returned **unchecked** (same posture as `displayAt`). The manifest is **not** returned byte-identical to the one submitted — signing and JSONB storage re-encode it — so do not hash, diff, or cache the returned blob. The feed does not fetch `ref`, merge the two, or apply the §3.6 precedence (a fetched `ref` manifest wins, the inline copy is the offline fallback) — that resolution belongs to players. The manifest is part of the signed payload, with no `refHash` counterpart of its own.
- **`contentRating` / `contentReasons`** — optional Content Rating Extension v0.1.0 members on a playlist item (same level as `source`). Open vocabulary: `general` and `mature` are defined, an unrecognised value reads as unrated. Declared by the request models since the dp1-go v0.6.2 bump; before it the strict decoder answered them with **`400`** naming the member, so a publisher that signs them (dp1-publisher#26) could not publish a labelled item at all. Stored and returned as sent. Every playlist write (and every playlist fetched by URL during ingest) is validated against the content-rating overlay whether or not `extensions.enabled` is set, so a wrong-typed `contentRating` or an empty `contentReasons` entry is a **`400`**. The feed still does not check the label against the defined vocabulary (an unrecognised label is valid and reads as unrated) and applies no content policy — players do, on the signed document.
  - **Two size limits apply.** Inbound bodies are capped by `server.max_request_bytes` (default 5 MiB, **`413`** beyond it), and a playlist fetched *by URL* during channel ingest is capped by `playlist.fetch_max_body_bytes` (default 4 MiB). A playlist carrying large inline manifests can therefore be publishable directly yet un-ingestable by another deployment. `playlist_item_index` also holds a second full copy of each manifest, which `GET /api/v1/playlist-items` returns up to 100 rows at a time. Size inline manifests with all three in mind.

---

## Authentication and authorization

**Signatures only. There is no API key.** Every mutating request is authorized by the cryptographic
signatures it carries; the middleware (`RequireSignatures`) rejects any POST/PUT/DELETE whose body has no
`signatures` array, and the executor verifies authenticity and ownership. The feed **always adds** its own
`feed` signature after verification (JCS canonicalization, SHA-256 payload hash, Ed25519). Each signature
carries `alg`, `kid`, `ts`, `payload_hash`, `role`, `sig` (see the `Signature` schema in OpenAPI).
On the feed's own entry, `ts` is the time the feed signed, on create and on replace — not the document's
`created` (DP-1 §7.1).

**Who owns a document.** DP-1 core has no signed owner field, only a signature chain whose entries carry
a `role`; the extensions add optional entity fields whose `key`s are identity claims. The feed derives
one **owner set** per document with a single rule, applied to every resource kind:

- **Declared owners win.** When the signed document declares owners — `curators[].key` on a playlist,
  `publisher.key` on a channel — those keys are the owner set. The shared `Entity` schema requires only
  `name`, because the same shape also credits authors on a `links[]` entry, where no producer holds a
  DID; an entity declared as an **owner** must still carry `key`, and one that does not simply never
  matches a signature's `kid`. They sit inside the signed bytes, so no
  relayer can change who owns the document without breaking every signature.
- **Otherwise the single owner-role signer owns it.** A document with no declaration is accepted only when
  it carries **exactly one** signature in the **owner role** (`curator` for playlists,
  `publisher` for channels), and that key is its sole owner. Two or more owner-role signatures with no
  declaration are refused (**`400` `bad_request`**). The reason is that signing is permissionless and
  `signatures` sits outside the signed bytes: anyone who sees a document before this feed does can append
  a valid owner-role signature of their own, and if every such signer became an owner the relayer would
  gain delete and veto authority over the author's document. Without a declaration the feed cannot tell a
  co-author from that relayer, so it does not guess. Co-ownership is available only through the
  declaration, which is the one place it is tamper-proof. This is what lets core-only documents through,
  as the spec allows.

An **authorizing signature** must be *declared* (kid in the owner set), *proven* (verifies
cryptographically) **and** *acting as owner* (`role` equals the owner role). The role check is what stops
a licensor, institution or agent key that happens to be listed in `curators` from being treated as the
author: DP-1 assigns authorship to the `curator` role signature, not to any signature. `agent` never owns
implicitly — an agent signs on behalf of a principal, and its key is usually a shared service key; to give
one authority, list it in `curators` and have it sign as `curator`. Signatures in other roles are verified
and stored but grant nothing.

**Accepted limit — the role check is not a cryptographic boundary.** `role` is **not** covered by the
signature (`sig` is over the JCS document with `signatures` stripped), so a relayer can relabel any
signature entry without breaking it. What the signature binds is the content, including the declared
owners. Two consequences:

- For a document that declares no owners, a relayer can strip or relabel entries before this feed first
  sees it and reshuffle authority among the actual co-signers. Declaring `curators`/`publisher` fixes the
  *set of keys* inside the signed bytes and closes that move.
- For any document, a relayer can relabel an owner key's non-owner-role signature to the owner role, so a
  declared curator that signed only as `licensor` can be made to authorize. Declaring owners does not
  prevent this.

Nobody who did not sign the content gains authority either way. What the role rule buys is spec
conformance (players **MUST** verify a `curator`/`publisher`-role signature, which a kid-only feed did not
guarantee) and detection of honest mislabeling by client tooling. It cannot defend against a relayer until
DP-1 covers `role` in the signed bytes; the integration test
`TestIntegration_Ownership_RelabeledRoleIsNotDetected` pins this so the claim cannot silently drift.

Three postures, by verb:

1. **POST (create) — open.** Any client may create. The body must include `id` (UUID), `created`
   (RFC3339, not in the future), `slug`, and a non-empty `signatures` array with an authorizing signature
   as defined above (**`400` `signature_verification_failed`** otherwise; when an owner key did sign but
   under another role, the message names the role required). `curators` (playlists) and `publisher`
   (channels) are optional, as in the extensions. These are all part of the signed document and are stored
   **verbatim** — the feed does not derive a slug or mint item ids after signing, so every playlist item
   must already carry a UUID `id` (missing slug or item id → **`400` `bad_request`**). The owner set at
   creation is the resource's **owners**.

2. **PUT (replace) — owner-bound, signed owners permanent, replay-bound.** The body is a route-specific replace envelope
   (**`PlaylistReplaceRequest`**, **`ChannelReplaceRequest`**): `{ "document": <full re-signed document>, "authorization": <signed intent> }`. Both halves
   are verified independently — one without the other authorizes nothing.
   - **Document:** **identity is immutable and validated, not substituted** — the submitted `id`, `slug`,
     and document `created` must **equal** the stored resource's, else **`400`** (`created` is compared as
     an instant, since formatting may differ). For **playlists** (channels are strictly single-owner, see below) **an owner who has signed is permanent**: every stored
     owner that has signed the playlist as `curator` must still be in the incoming owner set (**`403` `forbidden`**
     otherwise — removal would let one co-owner evict another; see **Who can be removed** below), and **every key entering the owner set must sign the incoming document in the
     owner role** (**`403`** otherwise — that proves key possession and consent, so an owner cannot attribute
     the document to an arbitrary public key). **Once declared, always declared:** a document whose stored
     version declares `curators`/`publisher` may not omit it on `PUT` (**`403`**), so a document cannot
     slide from the signed-owner regime to the label-derived one. A declared channel `publisher` is
     therefore a single owner that cannot change, and an undeclared channel is equally single-owner (its
     one `publisher`-role signer; a second is **`400`**), so a channel's owner can never change or be
     joined; channel `curators` are attribution and may change
     freely. All signatures must cryptographically verify (**`400`**) and at least one must be an
     authorizing signature from a **stored** owner (**`403`**). A signed owner is permanent, and
     a deleted id cannot be re-created, so key rotation is "add the new key" only; self-removal via the
     intent is the natural extension and is not built.
   - **Who can be removed.** A declared playlist curator that has **never signed** the playlist in the
     `curator` role may be removed by any stored owner — a publisher can list other people's keys without
     their signature, and must be able to correct that list. Until removed, such a key is an owner like any
     other: it may replace and delete, and the first time it signs a stored version it becomes permanent.
     "Has signed" means a `curator`-role entry in the `signatures` of a version this feed stored; a
     signature on the `authorization` intent alone does not count. The feed remembers it per playlist, so a
     later version that carries only another owner's signature does not make a signer removable. Versions
     overwritten before the feed recorded signers are not recoverable: for those playlists only the signers
     of the version stored at upgrade time are known. Where no declared curator has signed, any one of them
     may remove the others. This is feed policy; DP-1 states no rule for who may edit or remove. Because `role` is
     not covered by the signature (see **Accepted limit** above), a signature a declared curator made in
     another role over the same document can be relabeled `curator` and resubmitted by an owner, which
     makes that curator permanent. This is accepted: the worst case is a key that cannot be removed.
   - **Adding a co-owner to an undeclared playlist means declaring.** An undeclared document has exactly
     one owner, and a replacement with two owner-role signatures and no declaration is ambiguous
     (**`400`**). The owner adds a co-owner with a `PUT` that declares `curators` naming both keys, signed
     by the owner (as the stored owner acting as owner) and by the new key (consent). Once declared,
     either owner may edit alone and further owners are added the same way. The feed also requires every
     stored owner to sign the `PUT` that first declares owners; under the single-owner invariant that is
     the same key, and the check is kept as defense in depth for any stored row that predates the rule.
   - **Consent is a replace-time rule only (interim assumption).** A `POST` declaring `curators` `[A, B]`
     signed by A alone is accepted and B owns without having signed; the same document as a `PUT` adding B
     is refused. Create is open and trusts the document's own claims; replace is the feed guarding a change
     to an authorization state it already enforces, and additions are permanent. Requiring every declared
     owner to sign at creation would make multi-curator publishing an N-of-N ceremony, so it is not done.
   - **Authorization intent:** `action` must be `"replace"`, `target` must name this resource,
     `payloadHash` must equal the DP-1 signing digest of the submitted `document` (binding the intent to
     that exact content), `created` must fall within `auth.intent_max_clock_skew`, and the intent's own
     signatures must verify and include a **stored owner signing in the owner role** (**`403`** otherwise).
   - The write is persisted by stored UUID, conditional on the generation observed at authorization
     (**`409`** if the resource changed in between). The feed then co-signs and stores the document with
     no field added, dropped or rewritten (see the note on content vs. bytes below).

   **Why the intent exists:** an owner's signatures live *inside* the document and are public via `GET`,
   so a previously published document could be replayed to roll a resource back. The per-signature `ts`
   cannot bound that — it is **not** covered by the signature (`sig` is over the JCS document with
   `signatures` stripped), so it can be rewritten on a replayed body. The intent's `created` *is* inside a
   signed payload, and because the bound is wall-clock rather than per-feed bookkeeping, a stale intent is
   stale on **every** feed — which is what makes this hold for documents mirrored across feeds.

3. **DELETE — owner-bound, signed delete-intent.** The body is a route-specific delete intent
   (`PlaylistDeleteRequest`, `ChannelDeleteRequest`)
   (`{ action: "delete", target: { type, id, slug }, created, signatures }`). The intent must target the
   exact stored resource (`id` and `slug`), its `created` must fall within the server's freshness window
   (`auth.intent_max_clock_skew`, default 5m — bounds replay after a same-id re-create), its signatures
   must verify over the intent bytes (JCS, `signatures` stripped), and at least one signer must be an owner
   of the stored resource signing in the owner role. DP-1 defines no delete document; this envelope is
   feed-local. The delete is
   conditional on the generation observed at authorization (**`409`** if the resource changed in between),
   and it **tombstones the id** in the same transaction.
   - **A third party cannot block it.** Creation is open, so anyone may publish a channel
     referencing a playlist they do not own. Those references do **not** prevent the playlist owner's
     delete: the membership links are removed with the playlist. Otherwise a stranger could veto an
     owner's deletion indefinitely, since only that stranger may edit their own document.
   - The referencing documents are **not** modified — they are signed, and the feed does not own them. They
     keep listing the deleted playlist's URI (now a **`404`**), and a later `PUT` of one will fail to
     resolve that reference until its owner publishes an updated document. Membership rows are a derived
     index over those documents, not content in their own right: a channel is served from its stored
     document, and the rows only back the `?channel=` list filters and the channel's member state.

**Membership ingestion is reference-only.** When a channel names a playlist URL, the feed
**links** that playlist but never modifies it. A referenced id already stored here is linked as-is —
whatever the remote document says is ignored, and its stored bytes, slug, owner and item index are
untouched. Identity is resolved **before** the fetched body is judged, so this holds even when the origin
has since rotted, rotated keys, or started serving something malformed: the id is enough to link the
stored playlist, and a member's origin can never retroactively block channels that reference it.

If the origin is **unreachable**, a remote URI falls back to the playlist it last resolved to, recorded at
ingest. Unreachable means no usable answer — DNS failure, refused connection, timeout, or a `5xx`/`429`.
An origin that *answers* is authoritative even when the answer is a rejection: a `404`, `410` or `403`,
and a `200` whose body exceeds `playlist.fetch_max_body_bytes`, fail the write rather than reusing the
cache, because a publisher withdrawing a playlist must not leave
the old reference alive indefinitely. A destination the SSRF guard refuses is likewise not a fallback: the
URL now means somewhere this feed will not contact. That extends the guarantee above to an outage: since a stored member is never refreshed, the fetch
that failed could only have rediscovered an id already held here, so failing the write would let someone
else's downtime block a mutation whose content could not change. The fallback is consulted **only** on
fetch failure — a reachable origin stays authoritative, so a publisher re-pointing their URL to a
different playlist is picked up normally, and each successful resolution refreshes the record. It is
dropped when the playlist is deleted, so a retired id cannot be relinked. Reference URIs are capped at
2048 bytes (**`400`** beyond that). A
referenced id that is *new* to this feed is being created, so it is held to the same bar as
`POST`: the fetched document must carry a verifying `curator`-role signature from one of its owners, and
must not name a tombstoned id. Consequently **a member playlist only ever changes through its own owner's `PUT`** —
re-ingesting a channel does not refresh member bodies. (Without this, any client able to create a channel
could host a document reusing another owner's playlist id and overwrite it; verifying signatures alone
would not help, since an attacker self-signs the spoof with their own key.) Cross-feed propagation is the
webhook path's job, not ingestion's.

That bar does not include the request-body member rule: a fetched playlist is validated against the DP-1
schemas, which are open, so a member `POST /api/v1/playlists` would refuse as `unknown_member` is stored and
served when it arrives by reference.

After the schema check the fetched playlist is decoded into the dp1-go types, which match known member names
regardless of case for most of them. A case variant such as `Title` is therefore not simply unknown: with another JSON type it
can fail the decode (`500`), and with the same type it may be read as the known member, `id` and `slug`
included, leaving the stored row's identity different from the document's. The exceptions, which dp1-go reads by
exact spelling, are `dpVersion`, `items`, `satellites`; an item's `display`, `provenance`, `override`,
`inlineManifest`, `renditions`, `contentRating` and `contentReasons`; and the members inside `display` and
`provenance`. A non-string item `refHash`, which the schema does not check, fails the decode the same way.

The order of checks differs too. A direct write checks required members, member types and identity
(`id`, `created`, `slug`, item ids, the presence of `signatures`) before the schema; a fetched playlist is checked against the schema first, so a
value the schema refuses is `schema_invalid` there and carries its own `reason` on a direct write. The
Channel references row of the DP-1 scope table lists the cases.

**Inputs that fail as server errors today.** A playlist that repeats an item `id` (`409` when it arrives by
reference, `500` otherwise), and U+0000 in a playlist or channel string (`500`). Both are listed in the DP-1
scope table of `api/openapi.yaml`, as is a referenced playlist the feed cannot decode.

**Deleted ids are not reusable.** A successful DELETE records a tombstone, and a later `POST` naming that
id is refused with **`409` `conflict`**. This is what stops a captured, still-valid document from being
replayed to resurrect a deleted resource — while leaving `POST` itself open, so cross-feed mirroring of
documents this feed has never seen keeps working. An owner who deletes and later wants the resource back
must create it under a **new id**.

**Documents are stored and served without content changes.** DP-1 §7.1 binds every signature to the JCS
form of the whole document, so the feed verifies over the bytes it received and appends its `feed` entry
to `signatures` over that same payload. It never derives a slug, mints item ids, re-formats `created`,
injects defaults (the channel `version` is now required), drops or adds a field, or strips a legacy
top-level `signature`. Every field the document needs must therefore be present and signed by the client.
Row `id`/`slug`/`created` are read-only projections of the document.

**What is preserved is the content, not the byte sequence.** Appending the feed signature re-encodes the
document, and the `jsonb` column re-orders keys and normalises numeric text. All of that is JCS-neutral,
so every signature — yours and the feed's — still verifies against what you get back, and the signing
digest is unchanged. It does mean a `GET` is *not* guaranteed byte-identical to what you submitted:
compare or re-verify via JCS canonicalisation (or the signing digest), never by hashing the raw response
body or diffing it against your request.

**Request bodies are decoded strictly.** An unknown or misspelled JSON member, or a body holding more
than one JSON value, is a **`400`** naming the field — never silently dropped, because a dropped member
changes the bytes the client signed. Every request schema in OpenAPI therefore declares
`additionalProperties: false`, so a generated client cannot construct a body the server will reject.

**Strict decoding is recursive, and that is deliberate.** An unknown or misspelled JSON member is a
**`400`** naming the field — at the top level *and* inside nested DP-1 objects such as `defaults`,
`dynamicQuery`, `display`, and each playlist item. The reason is signatures: a member the feed silently
dropped would change the bytes the client signed, so a document that looked accepted would fail
verification later, far from the cause (this is the ff-cli#107 failure, pinned by
`TestIntegration_SignedPlaylist_UnknownFieldRejected`). Rejecting up front, naming the member, is the
whole point.

This makes the request models in `internal/models` the effective schema for signed submissions, which
carries an obligation: they must describe every member the dp1-go document structs do, or a dp1-go upgrade
that adds a member becomes a `400` for every client sending it. `internal/models/coverage_test.go` fails
the build the moment that stops being true.

Because the feed is deliberately stricter here than DP-1 itself (whose core schema leaves
`additionalProperties` open), `api/openapi.yaml` does not restate dp1-go's nested member sets — it would
drift from a schema this service does not own. Those sub-objects are published as `type: object` with the
constraint stated in prose: **the member set is dp1-go's, and members outside it are rejected**. Treat the
DP-1 schemas as the source of truth for what may appear inside them.

**Integer spellings and `seriesId`.** A thumbnail's `w` / `h` is accepted in any spelling
the schema's `integer` accepts (`100`, `100.0`, `1e2`); a fraction is still a **`400`**. Documents are
stored and served from the submitted content, so nothing there is rewritten beyond `jsonb`'s numeric
normalisation. `GET /api/v1/playlist-items` and `GET /api/v1/playlist-items/{id}` follow the same rule:
they serve the item as the index stores it, never decoded and re-encoded through dp1-go, so
`provenance.contract.seriesId` keeps the form the document used (core §6 allows both) and members the
pinned dp1-go does not model survive. Do not verify a signature against an item alone; signatures cover
the playlist document.

**`alias` and `renditions` (DP-1 dp1#66).** An Entity may carry `alias`, the display name (Ref Manifest
§4.2: display `alias`, else `name`, else `key`), and an item may carry `renditions[]`, alternative
deliveries of the work `source` presents (Playlist Extension §3.9). Both are accepted and returned on
every read. The feed does not index or interpret either.

**`chainId` (dp1-go v0.10.0, DP-1 v1.2.0).** `provenance.contract.chainId` and
`provenance.dependencies[].chainId` name the network a contract is on, as a CAIP-2 chain id
(`eip155:42161`, `tezos:NetXdQprcVkpaWU`). Before dp1-go v0.10.0 neither struct had the member, so a
signed document carrying it was a **`400`** `json: unknown field "chainId"` and the item endpoints
dropped it; both now accept and serve it. The DP-1 schema refuses a `chainId` that is not CAIP-2, one with
no `chain` beside it, one whose namespace disagrees with `chain` (`eip155` with `evm`, `tezos` with
`tezos`), and any `chainId` under `bitmark`; those are a **`400`**. Case variants (`ChainID`) stay
unknown members and a **`400`**: dp1-go v0.10.0 gives the provenance structs their own `UnmarshalJSON`,
which escapes the decoder's `DisallowUnknownFields`, so inside provenance the guarantee rests on
`checkExactMembers` (pinned by `TestDecodeDocument_chainID`). The feed does not enforce the v1.2.0
producer rule (a `dpVersion` ≥ 1.2.0 document must give every `evm` contract a `chainId`): it never
edits a signed document, the schema does not check the rule, and a legacy-style 1.2.0 document still
plays. It adds no network to a document that omits one.

Values carried as raw JSON — `inlineManifest`, and `display.margin` — are the one exception: nothing
inspects them here at all. With extensions **enabled**, dp1-go validates `inlineManifest` against the
ref-manifest schema, so a malformed manifest still fails the write; with extensions **disabled**, the core
schema does not describe the field and DP-1 tolerates unknown members, so it is stored and returned
unchecked. Either way the value is part of the signed payload and is preserved as sent.

Bodies are also capped by `server.max_request_bytes` (default 5 MiB); exceeding it is **`413`**
`payload_too_large`, enforced before the body is buffered for authentication. The server buffers at most
one byte past the cap before answering, and closes the connection after the `413` (`Connection: close`):
the remainder is discarded, never buffered — at most 256 KiB of it is read, or none when the declared
`Content-Length` leaves more than that — and the connection is not reused.

- **Reads** are unauthenticated by default (health, lists, gets). Deployment may still restrict network access.
- **No global allowlist.** "Owner" is derived from the document itself (its declared curators/publisher, else its owner-role signers), not a configured key list: anyone can create (and thereby own) new resources, but only an owner can replace or delete one. Front with a gateway if you need to restrict who may create.
- **Per-user or OAuth** is out of scope for this service; front with a gateway if needed.

---

## Profiles

A **DP-1 Profile** (core `profile.md`, display-protocol/dp1#68; identity design 2026-12-15) is a signed,
updatable description of one named person — an individual, a group or an organization:
`{profileVersion, updated, entity, signatures}`, where `entity.id` is the person's identity (a UUID) and
`entity.key`, when present, is the key the subject signs with. A document names someone inline and may
add `ref` pointing at their profile. This feed hosts profiles so `ref` has a stable, updatable URL:

```text
{public_base_url}/api/v1/profiles/{entity.id}[?signer=<kid>]
```

That URL is stable per id for the life of the deployment. The slug is a label of the host's own page,
not an identity, and the feed does not index it.

**Routes.**

- `PUT /api/v1/profiles/{id}` — store a signer's Profile of `id`.
- `GET /api/v1/profiles/{id}` — the default winner (below); `GET …/{id}?signer=<kid>` — that signer's.
- `GET /api/v1/profiles/{id}/signers` — `[{kid, trust, updated}]`, default winner first.
- `GET /api/v1/profiles?key=<did>` — the ids of the Profiles that key signed as itself (below).
- `GET /api/v1/profiles/{did}` — **legacy alias**, read-only: the Profiles published before ids, served
  byte for byte from the old per-DID table (migration 000010), which nothing writes any more.

No POST (the id in the path is the identity), no DELETE (withdrawal is undefined in `profile.md` §1.2), no
list of all ids, no other filters. Not behind `extensions.enabled`: the Profile is core DP-1.

**Lookup by key.** `GET /api/v1/profiles?key=<did>` answers "which ids did this key register?", so a
returning person gets their existing `id` back instead of minting a second one. It returns
`{"items":[{"id":"<uuid>"}],"hasMore":false}`, matching only **self-signed** rows: the key is the kid that
signed as the Profile's own `entity.key`. A publisher-signed Profile is never returned, even when it names
the key or its wallet. The key is compared as `signer` is. Zero, one or several ids can match (nothing
stops a key from self-signing several); no match is `200` with empty `items`, and a missing or non-DID
`key` is `400`. Order is earliest stored first, then `id`; at most **100** items, with `hasMore` set when
more exist and no cursor (only the key's holder can create matching rows). The answer is this feed's own
rows only; the legacy per-DID table has no `id` to return. Read a result with `…/{id}?signer=<key>`.

**Id form.** `{id}` must be a UUID and is compared lower-cased (`profile.NormalizeID` in dp1-go); nothing
else (no `urn:uuid:`, no braces, no slug). A path starting `did:` is the legacy alias on GET and `400` on
PUT or `/signers`. A `signer` kid is matched in the feed's key form (`executor.NormalizeProfileKey`: the
address of a `did:pkh:eip155` DID lower-cased, everything else as written).

**What is accepted (PUT).** The body is the bare profile: no `{document, authorization}` envelope and no
signed intent. `executor.PutProfile` runs dp1-go `profile.Accept` with the entry `{id: path id, key:
the profile's own entity.key}` — the feed has no referring document, so "the key declared" is the key the
Profile declares for itself — then adds the host's own rules:

1. schema-valid; at least one signature verifies; `entity.id` equals the path id;
2. a verifying signer is the Profile's own `entity.key` (**self-signed**; `kid` = `entity.key`) or a
   **publisher on this feed's allowlist** (`profiles.trusted_publishers`, env
   `DP1_FEED_PROFILE_TRUSTED_PUBLISHERS`; a publisher-signed Profile needs no `entity.key`). Trust goes
   by `kid`; the declared `role` is outside the signed bytes and is not consulted;
3. `updated` no more than five minutes ahead of server time;
4. **every** signature verifies — stricter than §5.1, which lets a consumer ignore one it cannot
   verify, and consistent with how this feed treats playlists and channels;
5. against the row stored for the same (id, signer): identical bytes → `200`, nothing written;
   otherwise `updated` must be **strictly newer** (`409`, `ErrProfileStale`). Other signers' rows are
   never read or changed: a publisher-signed Profile and a self-signed one of one id coexist, and neither
   can lock out the other (there is no "subject beats publisher" rule any more);
6. a new self-signed signer must not take the id past `profiles.max_signers_per_id` (default 16, env
   `DP1_FEED_PROFILE_MAX_SIGNERS_PER_ID`) → `409` (`ErrProfileSignerLimit`). Publisher-signed rows are not
   counted, so squatters cannot crowd the publisher out; a stored signer can always replace its own row.

Why an allowlist: signing is permissionless, so without one any key could sign a profile for someone
else's `id` with a newer `updated`, overwrite the profile a publisher keeps here, and make every consumer
fall back to the inline entity. Why a cap: for the same reason any key may add a self-signed row to any id;
the cap bounds what that fills (design §11). The link between an `id` and its key is the claimant's own
statement (design decision 3, risk accepted): another key can publish a Profile for the same `id`, and the
two are told apart by signer. Why no signed intent: a profile's `updated` is inside its signed bytes, so
monotonic `updated` already blocks rollback and replay, which is all the playlist/channel intent exists for.

**Which signer a bare GET returns.** The feed holds no declared key to compare with, so this is only a
default for readers that do nothing else: (1) the trusted-publisher Profile, if one is stored; else (2) the
earliest-stored self-signed one. It prefers the operator's publisher on purpose: the feed cannot tell the
real subject from someone who signed first with another key. The normative choice is the consumer's
(`profile.md` §4.3); a consumer with a declared key asks `?signer=<declared key>`. "Trusted publisher" is
the trust recorded when the row was written, so a row stored under a publisher later removed from the
allowlist stays preferred until replaced.

**What is served (GET).** The stored bytes, verbatim (the column is `BYTEA`, not `jsonb`), under a strong
`ETag` with `If-None-Match` → `304`. The feed **never co-signs a profile**: a `feed` signature would make
any consumer that lists the feed's key as a trusted publisher accept every profile hosted here. Hosting
confers no trust — each consumer still applies §4.2 itself, with its own publisher list.

**Stored state.** One row per (id, signer) in `profiles_by_id` (migration 000011): the accepted bytes,
whether the signer's own key or a publisher made it acceptable, the signer's kid, and the Profile's
`entity.key` when it has one. Migration 000011 copies each row of the old `profiles` table into it by the
body's `entity.id`; a row whose body has no UUID `entity.id` is not copied and stays reachable by the
legacy alias only. The old table is kept and never modified, and no row is deleted.

**Not here:** `did:web` and Tezos signers (dp1-go verifies `ed25519` `did:key` and `eip191`
`did:pkh:eip155` only, so a profile signed only by another method is refused), revocation, linking keys,
profile webhooks.

---

## Pagination, sorting, and filtering

**Lists** (`playlists`, `channels`, `playlist-items`) share the parameters below. The
playlist and playlist-item lists also leave out playlists that are not listed (see *Playlist visibility*).

| Query param | Meaning |
| ----------- | ------- |
| **`limit`** | Page size, integer **1–100**, default **100**. |
| **`cursor`** | Opaque cursor from the previous response’s `cursor` field. |
| **`sort`** | **`asc`** or **`desc`**; default **`asc`**. Direction only — the key it applies to is below. |

**Ordering key.** Every list orders by `created_at`, with one exception: `GET /api/v1/playlists` with a
`channel` filter orders by **membership position** — the order the signed channel document lists its
playlists — because that is what a player rendering the channel needs, and `created_at` order would move a
playlist to the end of every channel the moment it is republished under a new id. A playlist the document
lists at several positions is returned once per position. An unknown channel id or slug yields an empty page, not **`404`** (the filter is a filter, not a lookup; use
`GET /api/v1/channels/{id}` to tell "no such channel" from "no members"). `GET /api/v1/playlist-items` keeps
`created_at` order under the same filter (its index is keyed on the playlist's `created_at`). On both
lists the `channel` filter requires **extensions**: with extensions disabled the response is **`404`**
`extensions_disabled` before any filtering, so the empty page for an unknown channel is a guarantee only on
deployments with extensions enabled.

**Cursors are bound to the ordering that issued them.** A token from a membership-ordered page cannot be
used on a `created_at`-ordered list or vice versa, and a token that cannot be decoded, or whose fields are
missing, null or out of range, is refused — all **`400` `bad_request`** — rather than silently restarting
the list from the wrong place. A membership token is additionally bound to the **container** (kind and
id) and the **`sort` direction** it was issued for, because a position is only a page boundary relative
to those: presenting it with another existing `channel`, or the other `sort`, is **`400`** — as is a
token issued for a playlist-group before those were removed. It is also bound to the container's
**membership revision** (its `updated_at`, which the schema keeps strictly increasing across every write
to a row): a replace of the channel rebuilds its positions under the same id, so a token issued before the replace is refused (**`400`**)
and the client restarts from the first page, rather than assembling an order that matches neither
signed document. An unknown container stays the empty page with or without a well-formed token — a client
still paging a container deleted in the meantime sees an empty terminal page, not an error. A
`created_at` token binds the ordering key only; its `(created_at, id)` boundary is the same row under
either direction, so it may be presented with either `sort`.

**The channel filter resolves by id or by slug, never both.** On both `GET /api/v1/playlists` and
`GET /api/v1/playlist-items`, a `channel` value that parses as a UUID is the id and anything else is a
slug — the feed-wide rule above, so a filter resolves exactly what `GET /api/v1/channels/{id}` would.
Slugs are client-chosen and create is open, so a channel whose slug equals another channel's UUID string
is creatable; matching both would merge the two, interleaving a
position-ordered list and leaking the decoy's items into a UUID-filtered item list.

**Envelope:** `items` (array), `hasMore` (boolean), `cursor` (string, omitted when no next page). See `ListResponse` in OpenAPI and `internal/httpserver/dto.go`.

**Filtering (`playlist-items` and `playlists` lists):**

- **`channel`** — restrict to playlists (or, on `GET /api/v1/playlist-items`, items) that belong to that channel (UUID or slug). On both lists it requires **extensions**; if extensions are off, the response is **`404`** `extensions_disabled` (same as other channel features). The empty page for an unknown channel applies only when extensions are enabled.
- **`playlist-group`** — **removed** with DP-1 playlist-groups. Any non-empty value is **`400`
  `bad_request`** with a message pointing at `channel`, on both lists, whatever else the request carries;
  an empty or whitespace-only value is treated as absent. Refused rather than ignored, because ignoring it
  would return the unfiltered list.

**Attribution filters (`playlists`, `channels` lists):**

| Endpoint | Param | Matches |
| -------- | ----- | ------- |
| `GET /api/v1/playlists` | **`curator`** | an entity in the signed `curators` array whose `key` equals the value |
| `GET /api/v1/channels` | **`curator`** | an entity in the channel's `curators` array whose `key` equals the value |
| `GET /api/v1/channels` | **`publisher`** | the channel's `publisher.key` |

- They report **what the stored document says**, not the derived owner set (see *Who owns a document*).
  The field and the owner set agree only partly, and the differences are deliberate rather than gaps to
  close by guessing:
  - `curators` and `publisher` are optional, so a document that declares neither never matches, even though
    its single owner-role signer owns it. A client that needs "everything this key can edit" cannot get it
    from these filters.
  - A playlist's declared `curators` are its owners, but a `POST` may list a key that did not sign (consent
    is a replace-time rule), so a match is an owner and not necessarily a signer.
  - A channel's `publisher` is its owner and had to sign the create. Channel `curators` are attribution
    only and may name any key.
- Matching is **exact and case-sensitive** on the stored value, the same comparison ownership uses for
  `kid` vs `key`; the query value is trimmed, the stored value is not. Different spellings of one identity
  (e.g. mixed-case `did:pkh` addresses) are different values.
- Ordering stays `created_at`, so the cursor is the ordinary `created_at` token and is not bound to the
  filter: presenting it with other filter values yields the rows past that boundary that match the new
  filters. An unknown value is an empty page, not **`404`**.
- On `GET /api/v1/playlists`, `curator` cannot be combined with `channel` (**`400`**): that orders by
  membership position and one page cannot follow both keysets. On `GET /api/v1/channels`,
  `curator` and `publisher` together are ANDed.
- Backed by indexes over the stored `body` (migration 000009): GIN `jsonb_path_ops` for the `curators`
  arrays, hash indexes for the scalar fields. Both store hashes rather than the values, because the values
  are client-supplied and unbounded and a btree entry over about 2.7 kB would fail the insert. (The
  migration also indexes the `curator` string of `playlist_groups`; that table is kept for storage only and
  no longer read.)

## Playlist visibility

A playlist may carry the playlists extension's top-level **`visibility`** member (DP-1 playlists extension
§3.7): `public`, the default when absent, or `unlisted`. It is inside the signed bytes, so only an owner
sets or changes it (with a re-signed `PUT`), and the feed stores and serves it untouched. It is a listing
request, not access control: an unlisted playlist is still served to anyone who has its UUID, and anyone
who has the UUID can pass it on. The Feral File app marks every playlist a person shares by link this way.

**A directory lists a playlist only when `visibility` is absent or exactly `public`.** Every other value
fails closed: `unlisted`, a value a later spec version defines, a different case, an empty string, or any
non-string value. Any string is accepted on write, because the spec's vocabulary is open; a non-string
value, `null` included, is a `400` naming the member (`models.Visibility`). A remote member ingested
through a channel is checked by dp1-go instead: the playlists extension schema refuses every non-string
value. Channels exist only with extensions enabled, so no member is ingested without that check.

| Surface | A playlist that is not listed |
| ------- | ----------------------------- |
| `GET /api/v1/playlists/{uuid}` | Served, as for any playlist. |
| `GET /api/v1/playlists/{slug}`, and `PUT` / `DELETE` by slug | `404`, exactly as for a slug nobody holds. |
| A channel's same-origin reference by slug URL | Fails exactly as a reference to a missing slug; reference it by UUID. |
| `GET /api/v1/playlists` unfiltered, or with `curator` | Left out. |
| `GET /api/v1/playlists` with `channel` | Included where that channel names it. |
| `GET /api/v1/playlist-items` unscoped | Its items are left out. |
| `GET /api/v1/playlist-items` with `channel` | Its items are included where that channel names it. |
| `GET /api/v1/playlist-items/{id}` | Answers only from listed playlists: an item held only by playlists that are not listed is `404`. Among listed copies the oldest playlist (by `created_at`) answers. |
| `GET /api/v1/channels/{id}` | Unchanged: the channel's signed document names its members by URL. |

Why each line:

- **Directories, curator filter included.** A curator filter enumerates playlists the caller did not
  name. Without the rule, one link shared with a friend would hand out a list of the same person's other
  unlisted playlists.
- **Channels.** A channel that lists an unlisted playlist names it in its own signed document, which is
  already public. Its member lists repeat what that document says; the channel's author chose to name it.
- **Slugs.** The feed never derives a slug. The client supplies one, it is signed, and it must be unique.
  Clients usually derive it from the title (the Feral File app sends the title plus the first 8 hex digits
  of the id, about 32 bits), so it is far easier to guess than a random UUID. Slug resolution therefore
  skips playlists that are not listed, on every route at once, because they all resolve through one store
  read. An unlisted playlist still holds its slug, so a create that reuses it is `409`. That confirms a
  slug is taken but never reveals the document or its id; it is an accepted limit. Owners address their
  own unlisted playlists by UUID, as the Feral File app already does.
- **Item lookup.** The item index is keyed by playlist and item, so one item id can sit in several
  playlists: a work copied from a public playlist into a private one keeps its id. The lookup is a
  reverse index across playlists, and it would otherwise answer with whichever copy the database returned
  first, possibly the unlisted one, whose title or note the owner never put in a directory.

**Implementation.** The rule is one SQL predicate over the stored body (`listedPlaylistSQL` in
`internal/store/pg/store.go`), read the same way the attribution filters read the document (migration
000009). A replace that changes `visibility` changes the listing in the same commit; no write path keeps a
copy, and no migration or backfill exists. A playlist the feed first learns about through a remote
reference is stored from its own signed bytes, so its visibility applies from the moment it is ingested.

---

## Methods and semantics

- **POST** — create (open); body must carry an owner-role signature from one of its owners (see Authentication).
- **GET** — fetch one or list.
- **PUT** — on profiles, create-or-replace keyed by (id, signer) (see Profiles). On playlists and channels, full replacement of the document body; owner-bound; a playlist's declared owners may be added, and removed only if they never signed it, while a channel's single owner cannot change (see Authentication).
- **DELETE** — remove resource (membership tables follow DB CASCADE rules); body is a route-specific signed delete-intent.
- **PATCH** — not supported. A partial update is merged server-side, so no client signature can cover the result; edit by submitting a fully re-signed **PUT**.

**Channel and extension features:** when extensions are disabled in config, channel routes return **`404`** with error code **`extensions_disabled`** (see below).

---

## Error model

Errors use a single JSON shape everywhere:

```json
{
  "error": "<stable_code>",
  "reason": "<stable_reason>",
  "message": "<human-readable detail>"
}
```

Mapping is implemented in `internal/httpserver/errors.go`. Common cases:

| HTTP status | `error` (typical) | When |
| ----------- | ----------------- | ---- |
| **400** | `bad_request` | Malformed input, bad cursor/limit, constraint violations surfaced as HTTP 400 from handlers/store. |
| **400** | `bad_request` | A channel referencing more playlists than `playlist.max_playlist_references` (`ErrTooManyReferences`); the count is bounded before any reference is resolved. |
| **400** | `bad_request` | The playlists a channel references exceed `playlist.max_resolved_bytes` in total (`ErrResolvedTooLarge`). The reference cap bounds the count, this bounds their combined size — the two multiply, so both are needed. |
| **400** | `bad_request` | A reference URI longer than 2048 bytes (`ErrPlaylistURITooLong`). |
| **400** | `bad_request` | A non-empty `playlist-group` filter on `GET /api/v1/playlists` or `GET /api/v1/playlist-items`: the filter was removed with DP-1 playlist-groups; use `channel`. |
| **400** | `bad_request` | A channel referencing no playlists at all (`ErrNoPlaylistReferences`); the schemas declare `minItems: 1`. |
| **400** | `validation_error` | DP-1 JSON Schema / parse validation failed after signing path (`IsDP1ValidationError`). |
| **400** | `signature_invalid` | Signing or signature-related failure (`IsDP1SignError`). |
| **400** | `signature_verification_failed` | Cryptographic signature verification failed for user-provided signatures, or a create carries no owner-role signature from an owner (`IsSignatureVerificationError`). |
| **400** | `invalid_timestamp` | `created` is in the future, or a mutation-intent `created` — replace or delete — is outside the freshness window (`IsInvalidTimestampError`). |
| **400** | `invalid_id` | User-provided `id` is not a valid UUID (`IsInvalidIDError`). |
| **400** | `bad_request` | Malformed delete-intent, or its `action`/`target` disagree with the stored resource (`IsDeleteRequestError`); or a document with no declared owners carries more than one owner-role signature (`IsInvalidSubmissionError`). |
| **401** | `unauthorized` | Missing authentication — a mutating request whose body carries no signatures (`IsSignaturesRequiredError`; also enforced by `RequireSignatures`). |
| **400** | `bad_request` | Profile: the path id is not a UUID, a write or `?signer=` targets the read-only DID alias, the profile's `entity.id` is not the path id, or dp1-go `profile.Accept` refused it for a reason the feed does not name (`IsProfileBadRequestError`). |
| **400** | `invalid_timestamp` | Profile: `updated` is more than five minutes ahead of server time, or is not an RFC 3339 time dp1-go can parse (it refuses lower-case `t`/`z`, which the schema admits). |
| **403** | `forbidden` | Profile: the signatures verify but none is by the profile's own `entity.key` or an allowlisted publisher. |
| **409** | `conflict` | Profile: `updated` is not newer than the same signer's stored profile, or the id already holds the maximum number of self-signed signers. |
| **403** | `forbidden` | Signature is valid but the signer is not an owner acting in the owner role, a PUT tried to remove a stored owner, or it added an owner whose key did not sign the document in the owner role (`IsForbiddenError`). |
| **404** | `not_found` | Unknown id/slug or missing row. |
| **404** | `not_found` | The target was **deleted** between authorization and the write. Deliberately not a `409`: the id is tombstoned, so "re-read and retry" could never succeed, whereas `404` is both accurate and terminal. A resource deleted *and re-created* in that window is a `409` instead, because the row exists and a retry can succeed. |
| **404** | `not_found` | No such endpoint: an unrecognised path, or a method this API does not serve on that path (for example `PATCH`, which was removed). Every `/api/v1/playlist-groups` route answers this way since playlist-groups were removed. Unmatched requests answer in the same `{error, reason, message}` envelope as everything else rather than the framework's plain-text default, so a client parsing errors uniformly does not hit a different shape at the one place it least expects. |
| **404** | `extensions_disabled` | Channel/extension APIs used while extensions are off. |
| **409** | `conflict` | The resource changed between authorization and the write (concurrent write, or deleted and re-created). Re-read and retry. |
| **409** | `conflict` | `POST` collided with a **live** resource: the `id` or `slug` is already taken. A lost-response retry — `GET` the resource; a slug collision needs a different `slug`. Do **not** republish under a new id. |
| **409** | `conflict` | `POST` named an id this feed has already **deleted** (tombstoned); ids are not reusable — create under a new id. Distinct from the live collision above, and the only 409 where a new id is the right action. |
| **413** | `payload_too_large` | Request body exceeds `server.max_request_bytes` (enforced before the body is buffered; the connection is closed after the response). |
| **500** | `internal_error` | Unhandled or unexpected failure (message may contain detail in development; do not rely on it across versions). |

Clients should branch on **`error`** (the class) and **`reason`** (the rule that refused the request), both stable, and treat **`message`** as diagnostic text, not a long-term contract.

`reason` values, the DP-1 scope this feed supports and the status each reason comes with are published in `api/openapi.yaml` (`info.description` and `components.schemas.ErrorReason`). The constants live in `internal/httpserver/reasons.go`; a test keeps the two lists equal. A new refusal adds its own value; an existing value is never renamed or reused.

**OpenAPI** documents shared responses (`BadRequest`, `Unauthorized`, `Forbidden`, `NotFound`, `ExtensionsDisabled`, `InternalError`). If implementation adds a new stable `error` code, update **OpenAPI examples** and this doc in the same change.

---

## Success status codes

- **200** — OK (GET, PUT).
- **304** — Not Modified (single-resource GET only, when `If-None-Match` matches the current `ETag`; empty body).
- **201** — Created (POST for new playlists and channels as specified per path in OpenAPI; `PUT /api/v1/profiles/{id}` when no profile was stored for that id and signer).

---

## Idempotency and retries

- The API does **not** define **`Idempotency-Key`** or similar headers.
- **GET** and **DELETE** are safe to retry with usual caveats (delete twice may 404; a retried delete-intent must still fall within the freshness window).
- **POST** creates a new resource; retries may create duplicates unless the client deduplicates.
- **PUT** on a profile is ordered per signer by the profile's own `updated`, not by arrival: re-sending the stored profile is a `200` no-op, an older or equal `updated` is a `409`. `updated` is compared at full written precision: digits past the ninth fractional digit still order two versions.
- **PUT** on a playlist or channel is last-write-wins; retries should send the same body if the intent is to repeat the same mutation. Repeating a `PUT` whose document is already stored changes nothing and emits nothing (see "Channel notifications" → *A `PUT` that changes nothing is not a write*), so a retried or scheduled re-submission is safe.

Document any future idempotency strategy in OpenAPI and here before implementing.

---

## Evolution and compatibility

- Treat **`api/openapi.yaml`** as the contract clients and tools generate from.
- **Breaking changes** include: path or method changes, required new fields on requests, semantic changes to pagination, or removing/changing `error` codes. Prefer additive changes (optional fields, new endpoints).
- When behavior changes, update **OpenAPI**, **handler tests**, and integration tests together.

---

## Further reading

- [OpenAPI specification](../api/openapi.yaml)
- [Architecture](architecture.md)
- [DP-1 specification](https://github.com/display-protocol/dp1)
