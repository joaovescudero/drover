# 5. Config typos fail loading

- Status: accepted
- Date: 2026-12-15

## Context

Several config values only gate behaviour: health check OS filters, health step
ids, ping time zones, the refine step. A typo there raises no error at run time;
the check or ping just never happens, and nobody notices.

## Decision

Config loading rejects anything that would silently disable behaviour:

- YAML is decoded with `KnownFields(true)`.
- `Project.validate` (through `validateHostEntry`) rejects `health`/`host_setup`
  `os` values that are not in the exact lowercase `knownGOOS` list.
- `validateHealthSteps` rejects health step ids that appear in no workflow of
  the bundle.
- `validatePing` accepts only IANA zone names and rejects `Local`, which would
  follow each host's clock. The binary embeds `time/tzdata` so validation and
  use work on hosts without zoneinfo.
- `BundleFromFiles` requires `ingest.refine_step` to exist in every referenced
  workflow when spec review is on, because "request changes" jumps back to it.

## Consequences

- Bad config fails at load with a precise error instead of degrading silently.
- Removing the `time/tzdata` import or loosening these checks brings back
  silent no-ops.
