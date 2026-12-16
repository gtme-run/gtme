---
name: One endpoint, one binding
description: A vendor call that maps to one API endpoint is a registry binding that exposes every parameter and returns every field, and the pipeline decides
for: "You're about to wrap a vendor call for a pipeline, or you're reviewing a campaign folder that ships its own adapter, and want to know whether it belongs in the registry."
learn:
  - "when a vendor call is a binding in the registry and when it's a process adapter"
  - "what fully configurable with full output means for a binding's config and provides"
  - "why the filter on a vendor's answer goes in a SQL step, not in the adapter"
  - "what a campaign-folder adapter costs the next pipeline"
order: 4
roles: [extender, builder, agent]
links:
  - to: /patterns/pipeline-decides
    type: depends-on
    description: This pattern keeps the adapter to fetching so the pipeline can decide; that page shows the deciding half
  - to: /concepts/adapter-tiers
    type: depends-on
    description: The two tiers, the registry, and the rule for when a call outgrows a binding
  - to: /guides/add-a-binding
    type: relates-to
    description: How to write the binding this page recommends, with auth, pagination, and fixtures
  - to: /guides/publish-to-registry
    type: relates-to
    description: How a binding written for one campaign becomes a registry entry every pipeline can install
  - to: /guides/process-adapter
    type: relates-to
    description: The tier for a call a binding can't make, such as OAuth or several round trips per record
  - to: /start/add-a-vendor
    type: relates-to
    description: The first binding most people write, keyless and one page long
  - to: /concepts/gate-ladder
    type: relates-to
    description: Simulate runs the binding against its recorded responses, which is how the receipt on this page spent nothing
  - to: /reference/cli/adapters
    type: relates-to
    description: The search, add, verify, and update verbs that read and install registry entries
  - to: /reference/binding-manifest
    type: relates-to
    description: Every key of a binding.yaml, including config_schema and provides
  - to: /patterns/ai-answers-sql-decides
    type: relates-to
    description: The same split for model steps, where typesafe/ask passes questions through and SQL reads the answers
  - to: /decisions#adr-069
    type: decided-by
    description: The five pipeline patterns; this page is the fourth
  - to: /decisions#adr-059
    type: decided-by
    description: Every vendor adapter is a registry entry, and harvest/profile split into two one-call bindings
  - to: /decisions#adr-063
    type: decided-by
    description: A process adapter can be a registry entry too, verified and pinned by checksum
---

# One endpoint, one binding

**A vendor call that fits one API endpoint is a [binding](/concepts/adapter-tiers) in the registry, with every parameter as config and every field as output.** The [pipeline](/concepts/pipeline) picks from those fields and decides in SQL.

## The pipeline

Say a campaign needs its emails verified before delivery. Look in the bindings registry first. Searching reads the public index and spends nothing:

```sh
gtme adapters search neverbounce
```

```
ID                  ROLE    TIER      INSTALL                               DESCRIPTION
neverbounce/verify  enrich  verified  gtme adapters add neverbounce/verify  Verify one email per record with NeverBounce's Single Check…
```

It's there, one binding for one endpoint. Installing it fetches the file from GitHub at a pinned commit, runs its recorded responses offline, and spends nothing:

```sh
gtme adapters add neverbounce/verify
```

```
fetched github.com/gtme-run/gtme-bindings/neverbounce-verify@44bc550969fd722b6cbccb94f3cea783a9266de6 at 44bc550969fd
neverbounce/verify v1 — enrich (person)
  calls:       api.neverbounce.com
  demands:     NEVERBOUNCE_API_KEY
  needs:       email* (* required)
  provides:    neverbounce.result, neverbounce.suggested_correction
  fixtures:    ok — 4 response(s) on file, 1 record(s) extracted
installed neverbounce/verify at /tmp/you/.gtme/adapters/neverbounce-verify — pinned to 44bc550969fd
```

Here's the part of its `binding.yaml` that matters for this pattern, trimmed:

```yaml
# neverbounce/verify — email verifier, one NeverBounce Single Check per record.
# Run it AFTER the step that provides `email` (apollo/enrich) and BEFORE the
# deliver step, then gate with a sql/filter on `neverbounce.result`.
...
# result values: valid | invalid | disposable | catchall | unknown

provides:
  type: object
  additionalProperties: false
  properties:
    neverbounce.result: { type: string }
    neverbounce.suggested_correction: { type: string }
```

The binding writes NeverBounce's verdict, whatever it is, and keeps nothing out. The pipeline decides what counts as deliverable:

```yaml
steps:
  - id: verify                  # the registry binding: one call, every field it returns
    use: neverbounce/verify

  - id: deliverable             # the decision, in SQL
    use: sql/filter
    with:
      query: >
        SELECT identity_id FROM current_values
        WHERE field = 'neverbounce.result' AND value IN ('valid', 'catchall')

  - id: out
    use: csv/deliver
    with:
      path: out.csv
    variables:
      result: neverbounce.result
    idempotency: email
```

Run it with `--simulate`, which answers every call from the binding's recorded responses. It spends nothing, sends nothing, and writes nothing to [the ledger](/concepts/ledger):

```sh
gtme run verify.yaml --simulate
```

The output is similar to the following:

```
...
run 01MA06A3R3F5YX2SZQD62XGDEN — done (SIMULATED — recorded responses only; nothing sent, nothing persisted)
step         adapter             in  out  empty  cached  filtered  failed  cost     avoided
source       csv/source          0   3    -      0       -         -       $0       -
verify       neverbounce/verify  3   3    -      0       -         -       $0.0240  -
deliverable  sql/filter          3   1    -      0       2         -       $0       -
out          csv/deliver         1   0    -      0       -         -       $0       -
out: resolved variables for 1 record(s) — review, then run again without --dry-run to arm:
  jane.doe@acme.com
    result: "valid"
total: $0.0240 (estimated) spent
```

The recorded responses return `valid` for Jane and `invalid` for the other two. The `$0.0240` is the binding's estimate of $0.008 per check times three; under simulate, nothing was called. All three records left `verify` with a result, and the [receipt](/concepts/runs-and-receipts) puts the 2 drops on `deliverable`, where the reason is one line of SQL you can read and change. Whether a catch-all address counts is your call, made in your file.

That's it. The binding fetches, the filter decides, and the next pipeline that needs a verified email installs the same binding and writes its own filter.

## The shape it replaces

**The usual shortcut is an adapter in the campaign folder that calls one endpoint with a few parameters hard-coded.** It keeps the fields its first pipeline needed, drops the rest, and often filters too: it returns only the valid emails, or only the profiles whose title matches. It works for that campaign. Then three things go wrong:

1. The next pipeline needs a parameter the first one hard-coded, or a field it dropped, so it writes a second adapter for the same endpoint.
2. A reader of the pipeline can't see why a record was dropped. The rule lives in code inside the adapter, and the receipt counts the drop on a fetch step.
3. Nobody else can install it. It isn't in the registry, so it has no pin, no fixtures run by the registry's checks, and no `gtme adapters search` hit.

[Adapters fetch, the pipeline decides](/patterns/pipeline-decides) is the general form of the second problem. This page is about where the fetching code lives.

## Why

**The decision record, [ADR-069](/decisions#adr-069), makes this the fourth pipeline pattern.** A call that's a one-to-one fit for one endpoint, fully configurable and returning the endpoint's full output, goes in the registry as a binding. The registry's own contributing guide spells out what that means. Every documented endpoint filter is an optional config property, nothing account-specific is hard-coded, and `provides` carries every field useful for joining, filtering, scoring, or composing. Transport noise such as pagination envelopes stays out.

**One call per binding keeps the cost where the pipeline can see it.** When `harvest/profile` moved to the registry, its second call for recent posts became its own binding, `harvest/recent-posts`. A pipeline that wants posts asks for them by name, and one that doesn't never pays for them ([ADR-059](/decisions#adr-059)). The same reasoning kept a per-item loop out of `typesafe/ask`: it stays one-to-one with its endpoint, and the walk over a list is a [traverse](/concepts/types-and-traverse). When one endpoint serves both a standalone search and a per-parent fan-out, the registry asks for two bindings, one in each [role](/concepts/steps-and-roles), because a binding declares one role.

**A process adapter is for what a binding can't express**: OAuth, request signing, or several round trips per record ([SPEC §10a](/spec#10a-the-binding-tier--universal-steps--decided-adr-022027)). Even then it fetches or sends and doesn't decide. It can still be a registry entry: `instantly/add-to-campaign` is a Go program the registry serves prebuilt and pinned by checksum ([ADR-063](/decisions#adr-063)). Process entries are verified-tier only, built by the project's CI, so a community contribution is a binding.

**What it gives up.** A registry binding takes longer than a script beside the pipeline. You write fixtures, map fields to canonical names, and wait for review. We think the pin, the fixtures, and the next pipeline's reuse are worth that.

## Where it shows up

- [Add a vendor](/start/add-a-vendor) and [Add a vendor with a binding](/guides/add-a-binding) write the binding this page recommends.
- [Publish to the registry](/guides/publish-to-registry) moves it from your project into the index.
- [Write a process adapter](/guides/process-adapter) covers the tier for calls a binding can't make.
- [AI answers, SQL decides](/patterns/ai-answers-sql-decides) applies the same split to `typesafe/ask`.
- [`gtme adapters`](/reference/cli/adapters) and the [binding manifest](/reference/binding-manifest) are the lookup pages.
