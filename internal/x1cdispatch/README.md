# `x1cdispatch`

This is the **0.7.0 offline dispatch-preflight prototype**. It has no device
connection, network, SSH, browser session, wire command, payload, print path,
or production integration. `Preflight` is a pure function over typed local
evidence and returns only a local mapping plan. Evidence flags are trusted
caller assertions, not live authorization. Acknowledgements are correlated
only by receipt ID in this prototype; any future integration must additionally
bind them to the actor, current attempt/session, a verified clock, and a
**durable** reservation before sending anything.

A receipt must identify one explicitly user-confirmed and independently
verified `.gcode.3mf` artifact, its SHA-256 and size, the single plate, exact
X1 Carbon profile, and the used filaments. The current receipt observation must match that identity and be fresh. Device
evidence must bind the confirmed printer/session to a fresh, verified, connected
`IDLE` or `FINISHED` state with explicit no-job, no-error, and no-transfer
observations. Inventory must be a separately verified fresh snapshot bound to
the confirmed printer/session and revision. The operator must
explicitly select each source mapping; the package never chooses a slot by
matching it. A used filament maps only when its opaque slice identity, material,
and nozzle diameter match exactly:

* every used filament maps unambiguously to a verified A1--B4 inventory slot; or
* exactly one used filament maps to one explicitly verified `external` source.

The package never infers an external spool from an active feed, an empty slot,
a filename, or a vendor code. Unknown, inconsistent, stale, unconfirmed, or
ambiguous evidence fails closed.

## Source observations

The local OrcaSlicer source writes sliced bundles with `Metadata/plate_N.gcode`,
`Metadata/slice_info.config`, and profile/config members such as
`Metadata/print_profile.config` and `Metadata/project_settings.config`.
`slice_info.config` records a one-based `plate_idx`, `printer_model_id`, nozzle
diameters and slice facts. This prototype deliberately does **not** parse an
untrusted archive or claim that those fields are proof by themselves: the
caller must supply the verified receipt evidence. No vendor or feeder codes
are guessed.

The existing Bambu H3C implementation is intentionally not called. This
package does not upload, dispatch, or observe a printer. Archive parsing,
cryptographic receipt production, live inventory collection, reconciliation,
and durable attempt storage remain future work.

`AttemptStore` provides a small concurrency-safe in-memory reservation state
machine. Reservation runs preflight and is once per receipt; an uncertain
acknowledgement is terminal and cannot be retried by this prototype, giving
at-most-once local attempt semantics. The store is not durable and does not
prove whether a printer accepted anything; callers must reconcile outside this
package before any future, separately designed operation.
