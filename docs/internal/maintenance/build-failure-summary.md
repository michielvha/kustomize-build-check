# Report failed builds when failure is allowed

## Definition

- **Outcome.** The final CLI message gives the real build counts when failures are allowed. [Issue #44](https://github.com/michielvha/kustomize-build-check/issues/44)
- **Preserved contract.** With failures, strict mode exits 1 and permissive mode exits 0. Successful and skipped-only runs keep their existing messages. Build selection, result counts, GitHub Actions outputs, and step summaries keep their existing behavior.
- **Task base.** `4c8ee8107699ea1dee4076ac3c990cce521c93d3`.
- **Affected paths.** `cmd/action/main.go`, `internal/integration/pipeline_test.go`, and `docs/specs/result-reporting.spec.md`.
- **Verification inputs.** `go.mod`, `go.sum`, the existing build and report packages, and the Kustomize and Helm versions pinned in `.github/workflows/build-release.yml`.
- **Proposed change.** Use the existing result counts for the permissive failure message. Exercise both exit modes through the CLI against one successful, one broken, and one removed kustomization.
- **Required checks.** Observe the new process regression fail on the original message and pass with the correction. Run the Go test suite and vet, and run the existing success and failure examples.

## Evidence

At the task base, the new permissive subtest recorded one success, one failure, and one skip. It exited 0 and printed the all-success message. The strict subtest passed on the same input. Both runs already emitted the correct Actions counts and step summary.

With the correction, the permissive and strict subtests both passed. Each checked its exit code, final line, all five Actions output keys, and the step summary's failure section. `go test ./... -count=1 -v` passed with no skips using Kustomize v5.8.1 and Helm v4.2.4. `go vet ./...`, `make verify`, and `git diff --check` passed. The existing examples still printed their original successful and strict failure messages.

The independent review compared the original and fixed binaries across five scenarios: permissive failure, strict failure, success, skipped-only, and no affected paths. Exit codes, Actions outputs, and step-summary sections matched after accounting for timing and result order. Only the permissive failure's final message changed. The reviewer reran the full Go suite with zero skips, vet, and both CLI examples.

## Reviews

### R-1

- **Target.** `d39414221c58814818b483a8fc0a77a1bd8cf2cc`.
- **Model.** Unknown.
- **Isolation.** Procedural.

```text
NO FINDINGS
```

## State

Locally complete. The fix and its review are on the local maintenance branch.
