---
name: reverse-etl-destination
description: Design notes for reverse-ETL destinations — destinations that write rows back into an external API instead of a warehouse. Read before adding/changing a destination under pkg/destination/ that targets an API, or reverse-ETL code in pkg/strategy/reverse_etl.go. Reference impl: pkg/destination/hubspot. Update this file if you change the behavior it describes.
---

# Reverse-ETL destinations

Destinations that push rows into an external API (CRM, marketing tool). No staging table, no SQL, no swap — each row is an API call, batched. Reference impls: `pkg/destination/hubspot/` (whole-batch failures, bisection, associations) and `pkg/destination/salesforce/` (per-record results, native upsert, describe-driven validation). Strategy glue in `pkg/strategy/reverse_etl.go`.

## Start here: research the write API
The API decides which strategies are possible and how they map — you don't invent operations, you expose what it supports. Before writing code, find out:
- Which write ops exist: create / update / upsert / delete-or-archive, and whether there's a batch variant.
- Native upsert? If yes, `merge` maps straight to it. If no, you simulate (update-then-create) or drop `merge`.
- What you can match on (which fields), and whether the id is server-assigned (if so, no upsert-by-id → that combo is impossible, reject it).
- Uniqueness rules and case-sensitivity; soft-delete vs hard-delete; associations/relationships.
- Batch limits, rate limits, idempotency, and partial-failure/error shape.

Decide the strategy set and mappings from this — not the reverse.

## Questions to answer before calling it done
These recur on every destination. Answer each with a doc link or a live test, not from memory.

### Scope
- **What kinds of collections does the platform have?** Records vs lists, memberships, audiences, junction objects. Does each need its own dest-table form, and can the dest-table string tell them apart? Confirm users actually need it before building it.
- **What can the API do that the destination doesn't expose?** List the gaps and decide each: build, skip, or out of scope.
- **Are relationships a separate API (associations) or a field on the record (lookups)?** That decides whether the destination needs a linking mode.

### Write API
- **Batch or single-record endpoints, and how many records per request?** That sets throughput and whether bisection is needed.
- **Which strategies map to a real endpoint?** Link the create, update, upsert and delete docs. A strategy without an endpoint is refused, not simulated silently.
- **Delete: permanent, archive, or recycle bin? Can it be restored?** The docs must say so; `replace` inherits the answer.
- **Which endpoints are idempotent?** That decides what may be retried on 5xx. Without batches, where do retries happen?

### Matching
- **What is the platform's own record id called, and can we upsert on it?** Usually not (it's server-assigned), so `merge`/`replace` on it are refused.
- **Which fields can be matched on: unique only, or any field through a search/filter endpoint?** If non-unique fields work, say plainly that every match is updated or deleted.
- **Is matching case-sensitive, and the same for uniqueness and for search?** They can differ (Attio: unique text is case-sensitive, the filter isn't).
- **How are records found for update/delete by a non-id field?** Does the read endpoint page, is the result held in memory, and what does that cost at volume?

### Values
- **Which values are composite (a name made of parts, an address, a currency with its code)?** Must every part be sent on each write? What happens when the source has only some parts, some null, or all null, under both `--write-nulls` settings? Never mix a new part with a stored part to invent a value neither side has.
- **How is a multi-value field written: does a list replace or append?** Is the array expanded by ingestr or by the API? What happens when a list goes to a single-value field?
- **How is a field cleared: null, empty string, empty list?** Is an empty string a value or a clear?

### Our own conveniences
- **Which features did we add on the ingestr side vs what the API does natively?** (dotted link columns, split name columns, numeric key normalization). Document every added convention as ours and justify it over plain SQL in the source query.
- **Is any convention something SQL already does?** Prefer SQL over a template language or a new mini-syntax.

### Framework interactions
- **What happens when no strategy is given?** A destructive or table-specific default must be explicit. Can a table accept only some strategies?
- **`--columns` and `--primary-key`:** test the key named by the source column and by the renamed one, and check the docs describe what happens.
- **Which framework columns reach the destination** (`_ingestr_loaded_at`, `_ingestr_run_id`, round-tripped server ids), and are they dropped deliberately?

### Docs
- **Is every sentence understandable without knowing the code?** Treat each user question about the docs as a sign the wording failed, and fix the doc, not just the answer.
- **Does every docs claim have a live test behind it?** Test the untested ones before merge.

## Framework hooks
Implement `destination.ReverseETLDestination` and the capability markers in `pkg/destination/destination.go`; `pkg/destination/hubspot` shows the full set.

## Setup
- Auth: reuse the source connection; the token needs write scopes on the target objects (plus schema-read for custom objects).
- Dest-table: encode the object + params in the dest-table string (`obj?a=b&c=d`), parsed via `tablespec` — the asset `name` can't hold `?`/`=`/`&`.

## Matching (two axes — keep them separate)
- Match field = the remote property, from a dest-table param (`id_property`).
- Value column = the source column, from `--primary-key`.
- Don't let one name the other.
- Default the match field only for update/delete (the record id). Merge/replace — which create unmatched rows — require both the match field and the source column explicitly; don't infer an upsert key.
- Normalization: APIs may lowercase/trim stored values. Correlate with a folded key, but keep the exact value too — uniqueness may be case-sensitive. See `resolveMap` (exact + folded, exact wins).

## Strategy → API op
- `merge` → upsert, `update` → update-only (no match = reject, never create), `append` → create, `delete` → archive, `replace` → mirror.
- Reject impossible configs at parse time (HubSpot: merge/replace on `hs_object_id` — no upsert-by-server-id).
- Fail fast on unsupported combos (associations reject `update`/`append`).
- `append` never matches: refuse the match-field param (`external_id`/`id_property`) up front, since someone setting it expects matching. Accept `--primary-key` with a warning, because Bruin passes it for every asset with primary-key columns; use it only to name rejected rows.

## Batching
- Know each endpoint's idempotency. Non-idempotent create: retry only on 429 (pre-commit), never 5xx.
- **First check whether the API reports per-record results.** If it returns one positionally-aligned result per input (Salesforce sObject Collections with `allOrNone=false`), there is nothing to bisect — failures are already attributed, and any non-success HTTP status is systemic by definition. Only APIs that fail a whole batch on one bad row (HubSpot) need bisection.
- Batches aren't atomic: bisect on record-level errors (400/409) to land the good rows.
- No batch endpoint at all (Attio): one request per row. Get throughput from a worker pool under the rate limiter (`runTasks`). Tasks sharing a key run in order on one worker: update/delete key by record id, so two rows for one record never race; upserts key by the match value, so rows using different values of one record (two emails of a person) can still run concurrently.
- Systemic failures (fail every row the same way) abort regardless of `--reject-mode` — don't bisect (`isSystemic`).
- Retry transient per-record failures before rejecting them: Salesforce's `UNABLE_TO_LOCK_ROW` means the record was not written, so re-send just those records with backoff (`withLockRetry`), even for create.
- If the API has an async bulk path (Salesforce Bulk API 2.0), expose it as a `load_method` dest-table param (BigQuery's name for the same choice), so each table picks its own without a second connection. Salesforce defaults to `bulk`: ingestr re-sends every row on each run (no change detection), so REST's one call per 200 rows can exhaust the org's daily API limit. `rest` stays available for `fail_fast` and small, latency-sensitive syncs. Never fall back from a failed bulk write to REST: rows the job already wrote would be sent twice. Reuse the shaping and funnel it at the send chokepoint so strategies stay identical. Bulk result files may not keep input order, so attribute rejects by the echoed match column, not by position. Rejects only exist after the job finishes, so refuse `fail_fast` up front.
- Match API error category/code exactly, not by substring (`isRecordsAbsent404`).

## Serialization
- Convert Arrow cells to the API's wire format (string/JSON): timestamps, JSON arrays, nulls. See `propertyValue`.
- Check whether the API is string-only (HubSpot) or wants native JSON types (Salesforce) — sending `"42"` where a number is expected can pass validation and land the wrong type.
- Clearing a field differs per API: empty string (HubSpot) vs explicit JSON `null` (Salesforce).
- Watch API-specific quirks (HubSpot multi-select is a `;`-joined list; a leading `;` appends instead of replacing).

## Rate limiting
- `WriteParallel` fans out batches concurrently — the destination still needs its own rate limiter to bound the real request rate; cap parallelism to what the API allows.
- HubSpot uses a two-minute HTTP timeout per attempt and up to ten retries. Its serial and parallel writes share cancellation-aware workers: channel receives must select on cancellation, and failures must return without draining an open source. `executeReverseETL` cancels the source and performs a bounded drain after the destination returns; waiting for the source first can deadlock and hide an HTTP timeout.

## Rejections
- Collect across batches, report at the end.
- Tag each reject with the record it belongs to: by position when unambiguous (1:1 or bisected singleton), else by ids in the error context. Best-effort — leave blank if the API doesn't say.

## Mirror / replace safety
- Require an explicit strategy (don't inherit a destructive default).
- `--full-refresh` is refused for every reverse-ETL destination (`validateReverseETLFlags`): the pipeline would turn it into `replace` and mirror-delete, even with an explicit merge.
- 0 source rows → skip the delete sweep, warn (`sawSource`).
- No source row has a match value (all keys null or empty) → skip the sweep, warn. Keyless rows are created, so without this a missing key column deletes every record.
- Every row rejected (rejects, nothing in `writtenIDs`) → skip the sweep, warn. Under `skip` rejects don't block the sweep, so without this an all-rejected run deletes against a source that never reached the API.
- Never delete records written this run (`writtenIDs`).
- Never reconcile an entity whose desired set didn't fully resolve (`incompleteFroms`).

## Relationships as fields (if the API has no link objects)
Some APIs model relationships as a lookup field on the record itself (Salesforce `Contact.AccountId`), so there is no association mode to build — you write the field. Support addressing the parent by its external key rather than its server id: map a dotted column (`Account.Ext_Id__c`) onto the nested object the API expects (`setField`). Without that the user has to resolve parent ids themselves.

Check whether a lookup can point to several object types (Salesforce `referenceTo` has more than one entry: `Task.Who`/`What`, `Owner` on Lead/Case/Task/custom objects). Salesforce then needs the parent type in the nested object (`"attributes": {"type": "Contact"}`); without it the **whole request** fails with a `JSON_PARSER_ERROR`, not a per-record reject. ingestr takes the object from a three-part column, `Who.Contact.Ext_Id__c` (bulk translates it to Salesforce's `Contact:Who.Ext_Id__c` header), defaults a polymorphic `Owner` to User, and refuses any other untyped polymorphic column in `PrepareTable`. Don't use `:` in a column-name convention — `--columns` (and Bruin's `source_column`, which goes through it) splits on `:`. A row that fills two typed columns for one relationship is a per-row reject.

## Associations (if the API links records)
- Two source keys + two match fields, positional (side-1 then side-2); wrong order silently swaps.
- Default link vs named type/label; scope a delete to the managed type (untyped delete removes all links between the pair).
- List/array cells explode to the cartesian product, deduped per row.

## Verify live, don't guess
Check against a real sandbox and write down what you find:
- case-sensitivity of unique fields
- upsert against an archived record: resurrect, new duplicate, or error?
- batch atomicity on partial failure
- partial-batch error payload shape
- are archived records visible to reads, and via which endpoint?
- does a same-value update change anything? HubSpot: a true no-op (no `lastmodifieddate` bump, no history). Salesforce: every update bumps `LastModifiedDate`/`SystemModstamp` and fires triggers/flows even when no value changed, so an unchanged re-run is not free there.

## Schema validation in PrepareTable
If the API can describe the target object, validate there rather than per record: unknown columns, and columns the strategy can't write (Salesforce splits `createable`/`updateable`, so upsert needs both). Exclude the server-assigned id from written fields entirely — it is never writable, and a warehouse round trip always carries it. Keep validation best-effort: a describe the token can't read should warn and continue, not block a valid load. The exception is when the describe also decides how match values compare (Attio: whether the key is numeric, so `1001.00` equals `1001`). Without it a mirror sweep can delete records the source still has, so Attio fails the run instead.

## Misc
- Resolve object/entity names to stable ids and cache; never match on display labels.
- `--columns` is rename-only where the API fixes types (`dest::source`, no type). Applied upstream by `ColumnRenamer`. Don't create remote fields on the fly.

## Testing
Unit tests:
- `httptest`-backed tests for request shapes and the bisection/reject paths (assert what hits each endpoint).
- Unit tests for row shaping (strategy → action/payload), including NaN/Inf, null vs empty, and short-form ids.

A live suite is required before calling a destination done. Unit tests prove request shapes. They do not prove the API behaves the way you assumed. Treat the live suite as part of the change, not a follow-up.

### Conditions for a valid live run

A run only counts if all of these hold:

- **Known start state.** The target account is empty, apart from records the vendor seeds that can't be removed (e.g. Salesforce's Standard Price Book). Wipe it with the destination itself (see Cleanup below) or the vendor API, then confirm counts are 0 before starting.
- **Source is a real warehouse, not a CSV.** Use a warehouse source (MotherDuck/DuckDB) so Arrow types (decimal, timestamp, date, bool, list, NaN floats) reach the destination as they would in production. CSV makes everything a string and hides type bugs.
- **Cases run in order, and each depends only on earlier ones.** Seed parents before children. Snapshot server ids (read the vendor back through its ingestr *source* into the warehouse) before cases that match on record id.
- **Every case has three checks.** A case passes only when all three agree:
  1. the exit code (0, or non-zero for expected failures),
  2. the expected substrings in the output (reject codes, keys, warnings),
  3. an **independent read** of the remote state (SOQL, the vendor's REST read, the UI). Never trust ingestr's own success message as proof that data landed.
- **Expected failures must prove nothing was written.** For every pre-flight validation error, check afterwards that the keys in that source table don't exist remotely.
- **The binary under test is the current build.** Rebuild (`make build`) after every fix and re-run the **whole** suite, not just the fixed case. Fixes regress neighbours.
- **Mind sandbox storage and quotas.** Dev orgs are small (Salesforce: 5 MB, and the Recycle Bin counts toward it). Cap volume cases, empty the recycle bin between full runs, and treat a quota error as a harness problem, not a pass.
- **Secrets stay out of artifacts.** Credentials live in one `chmod 600` env file. The harness redacts client ids, secrets, tokens and warehouse tokens from every saved output. Grep the generated runbook/results (and `unzip -p` any xlsx) for the raw secrets before sharing.
- **Clean up at the end.** Delete children before parents, and confirm the account is back to the start state so the next run is valid.

### Test matrix
Run every row of [test-checklist.md](test-checklist.md) that applies, and mark the rest N/A with a reason.

### Harness

Keep the suite data-driven so it can be re-run and handed to a human tester:

- A setup script that creates every source table (`CREATE OR REPLACE`). It's the one reset button.
- A list of cases. Each has an id, a title, an optional SQL pre-step (e.g. building a key table from a snapshot), the command, the expected outcome (success/fail), required output substrings, an independent check query, and an optional check function.
- A runner that executes every case in order, applies the three checks, redacts secrets, and records PASS/FAIL per case.
- A generator that turns cases + results into a human runbook (command, expectation, check query and verified output per case) and a checklist with a result column.

### Bugs that typically only show up live

These kinds of bugs pass `httptest` and surface in a live run:

- Non-finite floats (NaN/Inf) silently dropped instead of following the write-nulls rule.
- Quota or storage errors producing one reject per row instead of aborting the run.
- Bad connection settings (API version, expired token) caught only at the first write, with a misleading error, instead of at connect.
- Unsupported strategies accepted up front and failing later.
- Transient network errors on login failing the whole run instead of being retried.
- A hint that blames the wrong cause for a reject (e.g. duplicate keys within one run vs. an existing record).
- Display labels that match more than one object.
- Test expectations that disagree with the API (e.g. stored precision of timestamps). Fix the expectation, not the code, when the API is the authority.
- Short-form or differently-cased ids that don't match what the API returns.
- Async poll loops that misbehave only after minutes of waiting.
