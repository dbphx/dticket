# Golden fixtures (hand-maintained)

`golden.json` here and `../../httpapi/testdata/*.json` were recorded from the TypeScript implementation
(`tools/dev/wr-golden.ts`, `tools/dev/record-wr-fixtures.ts`). Those generators were deleted with the TS
backend (GO-API-8), so these files can no longer be regenerated: they are now hand-maintained snapshots
and the Go code is the source of truth.

When a behaviour change is intended, edit the affected fixture by hand in the same commit and say why in
the commit message. A failing golden test without an intended change is a regression, not a fixture to
update.
