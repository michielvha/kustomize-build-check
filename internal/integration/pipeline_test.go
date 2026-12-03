// Package integration exercises the full change-detection pipeline
// (git diff -> discovery -> graph -> impact analysis -> build) against real
// git repositories and a real kustomize binary.
//
// These tests are the regression guard for the class of bug where a directory
// that a change deleted or renamed was still handed to kustomize and reported
// as a build failure.
package integration

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/michielvha/kustomize-build-check/internal/analyzer"
	"github.com/michielvha/kustomize-build-check/internal/builder"
	"github.com/michielvha/kustomize-build-check/internal/discovery"
	"github.com/michielvha/kustomize-build-check/internal/git"
	"github.com/michielvha/kustomize-build-check/internal/graph"
	"github.com/michielvha/kustomize-build-check/internal/reporter"
)

const kustomizationHeader = `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
`

// repo is a scratch git repository used to stage a "before" and "after" commit.
type repo struct {
	t    *testing.T
	dir  string
	base string // sha of the base commit
}

func newRepo(t *testing.T) *repo {
	t.Helper()

	requireBinary(t, "git")

	// Resolve symlinks so the paths we assert on match the absolute paths the
	// analyzer derives from the working directory (on macOS /var -> /private/var).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("failed to resolve temp dir: %v", err)
	}

	r := &repo{t: t, dir: dir}
	r.git("init", "-q", "-b", "main", ".")
	r.git("config", "user.email", "test@example.com")
	r.git("config", "user.name", "test")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// write creates or overwrites a file relative to the repo root.
func (r *repo) write(relPath, content string) {
	r.t.Helper()

	full := filepath.Join(r.dir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatalf("failed to create dir for %s: %v", relPath, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		r.t.Fatalf("failed to write %s: %v", relPath, err)
	}
}

// remove deletes a file or directory relative to the repo root.
func (r *repo) remove(relPath string) {
	r.t.Helper()

	if err := os.RemoveAll(filepath.Join(r.dir, relPath)); err != nil {
		r.t.Fatalf("failed to remove %s: %v", relPath, err)
	}
}

// commitBase records the starting point that the change is diffed against.
func (r *repo) commitBase() {
	r.t.Helper()

	r.git("add", "-A")
	r.git("commit", "-qm", "base")
	r.base = strings.TrimSpace(r.git("rev-parse", "HEAD"))
}

// commitChange records the head commit, i.e. the contents of the pull request.
func (r *repo) commitChange() {
	r.t.Helper()

	r.git("add", "-A")
	r.git("commit", "-qm", "change")
}

// path returns the absolute path of a repo-relative path, in the form the
// pipeline reports it.
func (r *repo) path(relPath string) string {
	return filepath.Join(r.dir, relPath)
}

// run executes the same pipeline as cmd/action and returns the summary.
func (r *repo) run() reporter.Summary {
	r.t.Helper()

	requireBinary(r.t, "kustomize")

	// The analyzer resolves changed files against the working directory.
	r.t.Chdir(r.dir)

	changedFiles, err := git.New().GetChangedFiles(r.base, "HEAD")
	if err != nil {
		r.t.Fatalf("GetChangedFiles failed: %v", err)
	}

	kustomizations, err := discovery.New().FindAll(".")
	if err != nil {
		r.t.Fatalf("FindAll failed: %v", err)
	}

	g := graph.New()
	if err := g.Build(kustomizations); err != nil {
		r.t.Fatalf("graph Build failed: %v", err)
	}

	affected := analyzer.New().GetAffectedKustomizations(changedFiles, g, kustomizations)
	bldr := builder.New()
	// Mirrors cmd/action/main.go. If this drifts, the integration tests stop
	// exercising the wiring that actually ships.
	bldr.SetNotBuildTargets(discovery.NotBuildTargets(kustomizations))
	results := bldr.BuildAll(affected, true)

	return reporter.New().GenerateSummary(results)
}

func requireBinary(t *testing.T, name string) {
	t.Helper()

	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s not installed, skipping", name)
	}
}

func TestCLIBuildFailureSummary(t *testing.T) {
	requireBinary(t, "kustomize")
	r := newRepo(t)
	for _, path := range []string{"healthy", "broken", "removed"} {
		r.write(path+"/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
		r.write(path+"/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: "+path+"\n")
	}
	r.commitBase()
	r.write("healthy/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: changed\n")
	r.write("broken/kustomization.yaml", kustomizationHeader+"resources:\n  - missing.yaml\n")
	r.remove("removed")
	r.commitChange()

	binary := filepath.Join(t.TempDir(), "kustomize-build-check")
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../cmd/action").CombinedOutput(); err != nil {
		t.Fatalf("building CLI: %v\n%s", err, output)
	}
	for _, tc := range []struct {
		mode string
		exit int
		last string
	}{
		{"false", 0, "⚠️  Build results: 1 successful, 1 failed, 1 skipped (fail-on-error is false)"},
		{"true", 1, "❌ Some builds failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			outputPath := filepath.Join(dir, "github-output")
			summaryPath := filepath.Join(dir, "step-summary")
			cmd := exec.CommandContext(t.Context(), binary)
			cmd.Dir = r.dir
			cmd.Env = append(cmd.Environ(),
				"INPUT_BASE-REF="+r.base,
				"INPUT_ROOT-DIR=.",
				"INPUT_ENABLE-HELM=false",
				"INPUT_FAIL-ON-ERROR="+tc.mode,
				"GITHUB_OUTPUT="+outputPath,
				"GITHUB_STEP_SUMMARY="+summaryPath,
			)
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if err != nil && !errors.As(err, &exitErr) {
				t.Fatalf("running CLI: %v", err)
			}
			if code := cmd.ProcessState.ExitCode(); code != tc.exit {
				t.Fatalf("exit code = %d, want %d\n%s", code, tc.exit, output)
			}
			lines := strings.Split(strings.TrimSpace(string(output)), "\n")
			if last := lines[len(lines)-1]; last != tc.last {
				t.Errorf("last line = %q, want %q", last, tc.last)
			}

			actions, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(actions), "failed-count=1\nsuccess-count=1\nskipped-count=1\nchange-detection-mode=diff\nresults=") {
				t.Errorf("unexpected Actions outputs: %s", actions)
			}
			summary, err := os.ReadFile(summaryPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(summary), "### ❌ Build Errors") {
				t.Errorf("step summary omitted the failure: %s", summary)
			}
		})
	}
}

// resultFor returns the result recorded for an absolute path.
func resultFor(t *testing.T, s reporter.Summary, path string) builder.BuildResult {
	t.Helper()

	for _, res := range s.Results {
		if res.Path == path {
			return res
		}
	}
	t.Fatalf("no result recorded for %s\ngot: %s", path, paths(s))
	return builder.BuildResult{}
}

// assertNoResult fails if the path was validated at all.
func assertNoResult(t *testing.T, s reporter.Summary, path string) {
	t.Helper()

	for _, res := range s.Results {
		if res.Path == path {
			t.Errorf("expected %s not to be a build target, got %+v", path, res)
		}
	}
}

func paths(s reporter.Summary) string {
	var got []string
	for _, res := range s.Results {
		got = append(got, res.Path)
	}
	return strings.Join(got, "\n     ")
}

// overlayWithLocalDir writes an overlay that pulls in a subdirectory as a resource.
func (r *repo) overlayWithLocalDir(env string) {
	r.write("manifests/overlays/app/"+env+"/kustomization.yaml",
		kustomizationHeader+"resources:\n  - s3-synchronisation\n")
	r.write("manifests/overlays/app/"+env+"/s3-synchronisation/kustomization.yaml",
		kustomizationHeader+"resources:\n  - cronjob.yaml\n")
	r.write("manifests/overlays/app/"+env+"/s3-synchronisation/cronjob.yaml",
		"apiVersion: batch/v1\nkind: CronJob\nmetadata:\n  name: s3-sync\nspec:\n  schedule: \"0 * * * *\"\n")
}

// TestConsolidateDuplicatedDirsIntoComponent reproduces the reported failure:
// three byte-identical overlay directories collapsed into one shared component.
//
// Acceptance criterion 1: the PR passes, and the removed directories are
// reported as skipped rather than failed.
func TestConsolidateDuplicatedDirsIntoComponent(t *testing.T) {
	r := newRepo(t)
	for _, env := range []string{"dev", "int", "acc"} {
		r.overlayWithLocalDir(env)
	}
	r.commitBase()

	// The change: hoist the duplicated directory into a shared component.
	r.write("manifests/components/s3-synchronisation/kustomization.yaml",
		"apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\nresources:\n  - cronjob.yaml\n")
	r.write("manifests/components/s3-synchronisation/cronjob.yaml",
		"apiVersion: batch/v1\nkind: CronJob\nmetadata:\n  name: s3-sync\nspec:\n  schedule: \"0 * * * *\"\n")
	for _, env := range []string{"dev", "int", "acc"} {
		r.remove("manifests/overlays/app/" + env + "/s3-synchronisation")
		r.write("manifests/overlays/app/"+env+"/kustomization.yaml",
			kustomizationHeader+"components:\n  - ../../../components/s3-synchronisation\n")
	}
	r.commitChange()

	summary := r.run()

	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d failed\n     %s", summary.Failed, paths(summary))
	}

	// Every surviving directory must still be validated.
	for _, env := range []string{"dev", "int", "acc"} {
		res := resultFor(t, summary, r.path("manifests/overlays/app/"+env))
		if !res.Success {
			t.Errorf("overlay %s should have built: %s", env, res.Error)
		}
	}

	// Whichever removed directories were attributed to the diff must be skipped,
	// never failed. Git's rename detection consumes one of the three identical
	// source directories as the rename source, so only some of them appear.
	skipped := 0
	for _, env := range []string{"dev", "int", "acc"} {
		removed := r.path("manifests/overlays/app/" + env + "/s3-synchronisation")
		for _, res := range summary.Results {
			if res.Path != removed {
				continue
			}
			skipped++
			if !res.Skipped {
				t.Errorf("removed dir %s should be skipped, got %+v", removed, res)
			}
			if res.Success {
				t.Errorf("removed dir %s must not count as a success", removed)
			}
		}
	}
	if skipped == 0 {
		t.Fatal("expected at least one removed directory to reach the build step; " +
			"the regression this test guards would no longer be covered")
	}
	// Assert on the removal sub-count, not the aggregate. This fixture also
	// creates a kind: Component, which is skipped for a different reason, so the
	// aggregate legitimately exceeds the number of removed directories. Keying
	// on SkippedRemoved keeps this assertion true by construction rather than by
	// arithmetic that every future skip reason would break again.
	if summary.SkippedRemoved != skipped {
		t.Errorf("expected %d skipped for removal, got %d (aggregate %d)",
			skipped, summary.SkippedRemoved, summary.Skipped)
	}
	if summary.SkippedComponent != 1 {
		t.Errorf("expected the shared component to be skipped as a component, got %d",
			summary.SkippedComponent)
	}
	if summary.SkippedRemoved+summary.SkippedComponent != summary.Skipped {
		t.Errorf("sub-counts must sum to Skipped: %d + %d != %d",
			summary.SkippedRemoved, summary.SkippedComponent, summary.Skipped)
	}

	// Criterion 3: skipped paths are excluded from both counts.
	if summary.Success+summary.Failed+summary.Skipped != summary.Total {
		t.Errorf("counts do not add up: %d + %d + %d != %d",
			summary.Success, summary.Failed, summary.Skipped, summary.Total)
	}
}

// TestDeletedDirectoryIsSkipped covers the simplest form of criterion 1:
// an obsolete environment is removed outright.
func TestDeletedDirectoryIsSkipped(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.write("overlays/obsolete/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	r.remove("overlays/obsolete")
	r.commitChange()

	summary := r.run()

	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}

	res := resultFor(t, summary, r.path("overlays/obsolete"))
	if !res.Skipped {
		t.Errorf("deleted overlay should be skipped, got %+v", res)
	}
	if res.SkipReason == "" {
		t.Error("skipped result should carry a reason")
	}
	if summary.Success != 0 {
		t.Errorf("a skipped path must not be counted as a success, got %d", summary.Success)
	}
}

// TestRenamedDirectoryValidatesNewPath covers criterion 2.
func TestRenamedDirectoryValidatesNewPath(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.write("overlays/staging/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	// Rename overlays/staging -> overlays/preprod.
	r.write("overlays/preprod/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.remove("overlays/staging")
	r.commitChange()

	summary := r.run()

	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}

	newPath := resultFor(t, summary, r.path("overlays/preprod"))
	if !newPath.Success {
		t.Errorf("renamed destination should build: %s", newPath.Error)
	}

	// The old path is either absent from the diff (rename detection) or skipped,
	// but it must never be reported as a failure.
	for _, res := range summary.Results {
		if res.Path == r.path("overlays/staging") && !res.Skipped {
			t.Errorf("old path should not be built, got %+v", res)
		}
	}
}

// TestModifiedDirectoryStillBuilds is the happy path: an ordinary edit is
// still discovered and validated.
func TestModifiedDirectoryStillBuilds(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.write("overlays/dev/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	r.write("base/deployment.yaml",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n  labels:\n    tier: web\n")
	r.commitChange()

	summary := r.run()

	if summary.Skipped != 0 {
		t.Errorf("nothing was removed, expected 0 skipped, got %d", summary.Skipped)
	}
	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}

	// The edited base and the overlay that consumes it are both validated.
	if res := resultFor(t, summary, r.path("base")); !res.Success {
		t.Errorf("base should build: %s", res.Error)
	}
	if res := resultFor(t, summary, r.path("overlays/dev")); !res.Success {
		t.Errorf("dependent overlay should build: %s", res.Error)
	}
}

// TestBrokenKustomizationStillFails covers criterion 4: a directory that still
// exists must not be filtered out by the skip guard.
func TestBrokenKustomizationStillFails(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.commitBase()

	// Point at a resource that does not exist.
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - missing.yaml\n")
	r.commitChange()

	summary := r.run()

	if summary.Failed == 0 {
		t.Errorf("a broken kustomization must still fail, got %+v", summary)
	}
	if summary.Skipped != 0 {
		t.Errorf("an existing directory must never be skipped, got %d skipped", summary.Skipped)
	}
}

// TestDirectoryPresentButKustomizationRemovedFails covers the over-filtering
// guard in criterion 4: the directory survives but has lost its kustomization
// file while a sibling file changed. That is a real error, not a skip.
//
// This is why the guard checks only for existence of the directory rather than
// for the presence of a kustomization file.
func TestDirectoryPresentButKustomizationRemovedFails(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.commitBase()

	// Drop the kustomization file but leave the directory and a changed sibling.
	r.remove("base/kustomization.yaml")
	r.write("base/deployment.yaml",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n  labels:\n    tier: web\n")
	r.commitChange()

	summary := r.run()

	if summary.Skipped != 0 {
		t.Errorf("the directory still exists, it must not be skipped, got %d skipped\n     %s",
			summary.Skipped, paths(summary))
	}
	if summary.Failed == 0 {
		t.Errorf("a directory that lost its kustomization file must surface as an error, got %+v", summary)
	}
}

// TestDeletedResourceStillReferencedFails is the false-pass guard.
//
// Deleting a file that a surviving kustomization still references is a genuine
// breakage. It is detected only because deletions stay in the diff and mark the
// consuming kustomization as affected. Filtering deletions out of the diff (for
// example with --diff-filter=d) would make this change report a green check.
func TestDeletedResourceStillReferencedFails(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.commitBase()

	// Remove the resource but leave the reference in place.
	r.remove("base/deployment.yaml")
	r.commitChange()

	summary := r.run()

	assertNoResult(t, summary, r.path("base/deployment.yaml"))
	if summary.Failed == 0 {
		t.Fatalf("deleting a still-referenced resource must fail the check, got %+v", summary)
	}
	if res := resultFor(t, summary, r.path("base")); res.Skipped {
		t.Error("the base directory still exists and must not be skipped")
	}
}

// assertAffected compares the set of validated paths against an exact expected
// set. It asserts **equality**, not containment, so over-matching fails as
// loudly as under-matching — this tool can be wrong in both directions and the
// tests must be able to say so (F-E4).
//
// Paths are given repo-relative and resolved against the fixture root.
func (r *repo) assertAffected(s reporter.Summary, want ...string) {
	r.t.Helper()

	got := make([]string, 0, len(s.Results))
	for _, res := range s.Results {
		got = append(got, res.Path)
	}
	wantAbs := make([]string, 0, len(want))
	for _, w := range want {
		wantAbs = append(wantAbs, r.path(w))
	}
	sort.Strings(got)
	sort.Strings(wantAbs)

	if !slices.Equal(got, wantAbs) {
		r.t.Errorf("validated set mismatch\n  got:  %s\n  want: %s",
			strings.Join(got, "\n        "), strings.Join(wantAbs, "\n        "))
	}
}

// TestCrossDirectoryResourceIsValidatedNotSilentlyIgnored is the end-to-end
// guard for G1 (AC-A1, AC-A2, AC-A3).
//
// Note what is asserted, and why. A cross-directory *file* reference is rejected
// by kustomize's default load restrictor ("security; file ... is not in or below
// ..."), and this action does not pass --load-restrictor LoadRestrictionsNone.
// So the meaningful assertion is not "base builds" — it cannot — but that the
// directory is **validated at all**. Before this phase nothing marked it
// affected, so the run reported "No kustomizations affected by changes" and
// exited 0 while the repo was broken. Now the breakage is surfaced.
//
// The fixture includes a `base-old/` sibling that must NOT be dragged in, which
// is why the assertion is set equality rather than containment.
func TestCrossDirectoryResourceIsValidatedNotSilentlyIgnored(t *testing.T) {
	r := newRepo(t)
	r.write("shared/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  k: v\n")
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - ../shared/cm.yaml\n")
	// A sibling whose name shares a prefix with `base`, and its own resource.
	r.write("base-old/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: old\n")
	r.write("base-old/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.commitBase()

	r.write("shared/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  k: CHANGED\n")
	r.commitChange()

	summary := r.run()

	// Exactly base — not base-old, which shares a prefix but references nothing changed.
	r.assertAffected(summary, "base")

	// The run must not be silently green: the directory is validated, and the
	// load-restrictor violation it contains is now reported instead of hidden.
	if summary.Failed == 0 {
		t.Errorf("the referencing directory must be validated and its breakage surfaced, got %+v", summary)
	}
	if res := resultFor(t, summary, r.path("base")); res.Skipped {
		t.Error("base still exists and must not be skipped")
	}
}

// TestDeletedBaseFailsDependentOverlay is the end-to-end guard for G5 (AC-A7).
//
// Deleting a base while an overlay still references it is a genuine breakage.
// Before this phase the removed path was correctly skipped and nothing else was
// marked affected, so the run reported "All builds successful" and exited 0
// against a repo where `kustomize build` fails.
func TestDeletedBaseFailsDependentOverlay(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - deployment.yaml\n")
	r.write("base/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.write("overlays/dev/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	r.remove("base")
	r.commitChange()

	summary := r.run()

	// The removed base is skipped; the overlay that still consumes it fails.
	r.assertAffected(summary, "base", "overlays/dev")

	if res := resultFor(t, summary, r.path("base")); !res.Skipped {
		t.Errorf("the removed base must be skipped, got %+v", res)
	}
	if res := resultFor(t, summary, r.path("overlays/dev")); res.Success || res.Skipped {
		t.Errorf("the dependent overlay must fail, got %+v", res)
	}
	if summary.Failed == 0 {
		t.Fatalf("deleting a referenced base must fail the check, got %+v", summary)
	}
}

// TestDottedBaseDirectoryPropagatesToOverlay is the end-to-end guard for G4
// (AC-B1, AC-B2, AC-B3).
//
// `filepath.Ext("../../bases/v1.2")` is ".2", so the old classifier read this
// directory reference as a file and dropped the base-to-overlay edge. Editing
// the base then propagated to nothing.
func TestDottedBaseDirectoryPropagatesToOverlay(t *testing.T) {
	r := newRepo(t)
	r.write("bases/v1.2/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("bases/v1.2/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  k: v\n")
	r.write("overlays/dev/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../bases/v1.2\n")
	r.commitBase()

	r.write("bases/v1.2/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\ndata:\n  k: CHANGED\n")
	r.commitChange()

	summary := r.run()

	// The edited base AND the overlay that consumes it.
	r.assertAffected(summary, "bases/v1.2", "overlays/dev")
	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}
}

// TestDeletedBareBaseFailsDependentOverlay is the AC-B7 guard.
//
// This is the variant Phase 1 could NOT close. When the deleted base directory
// held nothing but its kustomization.yaml, the only changed path is that file
// itself, so there is nothing *under* the directory for resolved-reference
// matching to catch. It is caught instead by the graph recording the reverse
// edge even where no node was discovered.
func TestDeletedBareBaseFailsDependentOverlay(t *testing.T) {
	r := newRepo(t)
	// base/ holds ONLY kustomization.yaml.
	r.write("base/kustomization.yaml", kustomizationHeader+"resources: []\n")
	r.write("overlays/dev/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	r.remove("base")
	r.commitChange()

	summary := r.run()

	r.assertAffected(summary, "base", "overlays/dev")

	if res := resultFor(t, summary, r.path("base")); !res.Skipped {
		t.Errorf("the removed base must be skipped, got %+v", res)
	}
	if res := resultFor(t, summary, r.path("overlays/dev")); res.Success || res.Skipped {
		t.Errorf("the dependent overlay must fail, got %+v", res)
	}
	if summary.Failed == 0 {
		t.Fatalf("deleting a bare referenced base must fail the check, got %+v", summary)
	}
}

// TestMalformedKustomizationIsBuiltNotDropped is the G3 guard (AC-C1).
//
// A kustomization this tool cannot decode used to be warned about on stderr and
// dropped from the run, so the change that broke it exited 0 having validated
// nothing. It is now validated regardless, and kustomize decides the outcome.
func TestMalformedKustomizationIsBuiltNotDropped(t *testing.T) {
	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	// A second, unrelated directory whose kustomization is already broken and is
	// NOT touched by the change. Editing app/ must still surface it, which only
	// happens because an unparseable file is retained and always-affected.
	r.write("broken/kustomization.yaml", "resources: [unclosed\n  : : :\n")
	r.commitBase()

	// Touch only the healthy directory.
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	summary := r.run()

	// broken/ is validated despite the change never touching it.
	r.assertAffected(summary, "app", "broken")
	if summary.Failed == 0 {
		t.Fatalf("an unparseable kustomization must not produce a green run, got %+v", summary)
	}
}

// TestUnreadableKustomizationIsBuiltNotDropped is the AC-C8 guard.
//
// The read error happens before the YAML stage, so a policy covering only
// malformed YAML would leave this silently dropped — and Phase 3 removes the
// stderr warning that was the only trace of it.
func TestUnreadableKustomizationIsBuiltNotDropped(t *testing.T) {
	r := newRepo(t)
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	// A dangling symlink: present in git, unreadable on disk.
	if err := os.Symlink("does-not-exist.yaml", filepath.Join(r.dir, "app", "kustomization.yaml")); err != nil {
		t.Fatalf("failed to create dangling symlink: %v", err)
	}
	r.commitBase()

	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	summary := r.run()

	r.assertAffected(summary, "app")
	if summary.Failed == 0 {
		t.Fatalf("an unreadable kustomization must not produce a green run, got %+v", summary)
	}
}

// TestFieldErrorStillReachesTheBuilder is the AC-C9 guard.
//
// A field this tool cannot decode yields no references from that field. Treating
// that as "no references" would silently remove the directory's whole reference
// surface, so a change to a file it would have referenced passes unvalidated.
func TestFieldErrorStillReachesTheBuilder(t *testing.T) {
	r := newRepo(t)
	// The edited file is reachable ONLY through the undecodable field. If it were
	// also listed in `resources`, ordinary reference matching would mark the
	// directory and this test would pass with the always-affected rule reverted —
	// which is exactly the decorative-test trap the plan warned about.
	r.write("app/kustomization.yaml", kustomizationHeader+
		"resources:\n  - deployment.yaml\npatches: {not: a-list}\n")
	r.write("app/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\n")
	r.write("app/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 2\n")
	r.commitBase()

	// Touch ONLY the file the undecodable `patches` field would have referenced.
	r.write("app/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 9\n")
	r.commitChange()

	summary := r.run()

	// Nothing in the parsed reference set points at patch.yaml, so the directory
	// is reached only because the field error makes it always-affected.
	r.assertAffected(summary, "app")
}

// TestUnparseableKustomizationKeepsItsGraphNode covers F-C2a: the retained entry
// means dependents still propagate through the graph.
func TestUnparseableKustomizationKeepsItsGraphNode(t *testing.T) {
	r := newRepo(t)
	r.write("base/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("base/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.write("overlays/dev/kustomization.yaml", kustomizationHeader+"resources:\n  - ../../base\n")
	r.commitBase()

	r.write("base/kustomization.yaml", "resources: [unclosed\n  : : :\n")
	r.commitChange()

	summary := r.run()

	// base is always-affected; overlays/dev still reaches it through the graph.
	r.assertAffected(summary, "base", "overlays/dev")
}

// TestEveryReferenceSurfaceMarksItsDirectory is the G2 guard: editing a file
// that a kustomization pulls in through any supported field must validate that
// directory. Before this phase only `resources` was parsed, so a change to a
// patch or a generator input passed with nothing validated.
//
// Each case is a real repository built by real kustomize, so a field shape this
// tool gets wrong shows up as a failing build rather than a passing unit test.
func TestEveryReferenceSurfaceMarksItsDirectory(t *testing.T) {
	deployment := "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 1\n  selector:\n    matchLabels: {app: a}\n  template:\n    metadata:\n      labels: {app: a}\n    spec:\n      containers:\n        - name: c\n          image: nginx\n"

	tests := []struct {
		name      string
		kustomize string
		extra     map[string]string
		editFile  string
		editTo    string
	}{
		{
			name:      "patches path",
			kustomize: kustomizationHeader + "resources:\n  - deployment.yaml\npatches:\n  - path: patch.yaml\n",
			extra: map[string]string{
				"deployment.yaml": deployment,
				"patch.yaml":      "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 2\n",
			},
			editFile: "app/patch.yaml",
			editTo:   "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 5\n",
		},
		{
			name:      "configMapGenerator files",
			kustomize: kustomizationHeader + "configMapGenerator:\n  - name: cm\n    files:\n      - data.txt\n",
			extra:     map[string]string{"data.txt": "hello\n"},
			editFile:  "app/data.txt",
			editTo:    "changed\n",
		},
		{
			name:      "secretGenerator envs",
			kustomize: kustomizationHeader + "secretGenerator:\n  - name: sec\n    envs:\n      - sec.env\n",
			extra:     map[string]string{"sec.env": "k=v\n"},
			editFile:  "app/sec.env",
			editTo:    "k=changed\n",
		},
		{
			name:      "configMapGenerator envs",
			kustomize: kustomizationHeader + "configMapGenerator:\n  - name: cm\n    envs:\n      - cm.env\n",
			extra:     map[string]string{"cm.env": "k=v\n"},
			editFile:  "app/cm.env",
			editTo:    "k=changed\n",
		},
		{
			name:      "secretGenerator files",
			kustomize: kustomizationHeader + "secretGenerator:\n  - name: s\n    files:\n      - secret.txt\n",
			extra:     map[string]string{"secret.txt": "topsecret\n"},
			editFile:  "app/secret.txt",
			editTo:    "rotated\n",
		},
		{
			name: "generator alias key=path",
			// The reference is written "alias.txt=real.txt"; only real.txt exists.
			// A parser that failed to split would look for a file literally named
			// "alias.txt=real.txt" and match nothing.
			kustomize: kustomizationHeader + "configMapGenerator:\n  - name: cm\n    files:\n      - alias.txt=real.txt\n",
			extra:     map[string]string{"real.txt": "hello\n"},
			editFile:  "app/real.txt",
			editTo:    "changed\n",
		},
		{
			name:      "patchesJson6902",
			kustomize: kustomizationHeader + "resources:\n  - deployment.yaml\npatchesJson6902:\n  - target: {group: apps, version: v1, kind: Deployment, name: app}\n    path: j.yaml\n",
			extra: map[string]string{
				"deployment.yaml": deployment,
				"j.yaml":          "- op: replace\n  path: /spec/replicas\n  value: 3\n",
			},
			editFile: "app/j.yaml",
			editTo:   "- op: replace\n  path: /spec/replicas\n  value: 7\n",
		},
		{
			name:      "crds",
			kustomize: kustomizationHeader + "resources:\n  - cm.yaml\ncrds:\n  - crd.json\n",
			extra: map[string]string{
				"cm.yaml":  "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
				"crd.json": `{"definitions":{"com.example.v1.MyKind":{"type":"object","x-kubernetes-group-version-kind":[{"group":"example.com","kind":"MyKind","version":"v1"}]}}}`,
			},
			editFile: "app/crd.json",
			editTo:   `{"definitions":{"com.example.v2.MyKind":{"type":"object","x-kubernetes-group-version-kind":[{"group":"example.com","kind":"MyKind","version":"v2"}]}}}`,
		},
		{
			name:      "configurations",
			kustomize: kustomizationHeader + "resources:\n  - cm.yaml\nconfigurations:\n  - nameref.yaml\n",
			extra: map[string]string{
				"cm.yaml":      "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
				"nameref.yaml": "nameReference:\n- kind: ConfigMap\n  fieldSpecs:\n  - path: spec/name\n    kind: Deployment\n",
			},
			editFile: "app/nameref.yaml",
			editTo:   "nameReference:\n- kind: ConfigMap\n  fieldSpecs:\n  - path: spec/other\n    kind: Deployment\n",
		},
		{
			name:      "openapi path",
			kustomize: kustomizationHeader + "resources:\n  - cm.yaml\nopenapi:\n  path: schema.json\n",
			extra: map[string]string{
				"cm.yaml":     "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
				"schema.json": `{"definitions":{}}`,
			},
			editFile: "app/schema.json",
			editTo:   `{"definitions":{"x":{"type":"object"}}}`,
		},
		{
			name:      "patchesStrategicMerge",
			kustomize: kustomizationHeader + "resources:\n  - deployment.yaml\npatchesStrategicMerge:\n  - legacy.yaml\n",
			extra: map[string]string{
				"deployment.yaml": deployment,
				"legacy.yaml":     "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 3\n",
			},
			editFile: "app/legacy.yaml",
			editTo:   "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 4\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRepo(t)
			r.write("app/kustomization.yaml", tt.kustomize)
			for name, body := range tt.extra {
				r.write("app/"+name, body)
			}
			r.commitBase()

			// Sanity: the fixture is a real, buildable kustomization.
			r.t.Chdir(r.dir)
			if out, err := exec.Command("kustomize", "build", r.path("app")).CombinedOutput(); err != nil {
				t.Fatalf("fixture must build before the change: %v\n%s", err, out)
			}

			r.write(tt.editFile, tt.editTo)
			r.commitChange()

			summary := r.run()

			r.assertAffected(summary, "app")
			if summary.Failed != 0 {
				t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
			}
		})
	}
}

// TestHelmValuesFileMarksItsDirectory covers F-D7 end to end. helmCharts values
// files are a genuine reference surface: editing one changes the rendered output
// and deleting one breaks the build, yet nothing parsed them before this phase.
//
// This is the one surface that needs helm on PATH, so it skips without it.
func TestHelmValuesFileMarksItsDirectory(t *testing.T) {
	requireBinary(t, "helm")

	r := newRepo(t)
	r.write("app/charts/demo/Chart.yaml", "apiVersion: v2\nname: demo\nversion: 0.1.0\n")
	r.write("app/charts/demo/values.yaml", "r: 7\n")
	r.write("app/charts/demo/templates/cm.yaml",
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\ndata:\n  r: \"{{ .Values.r }}\"\n")
	r.write("app/override.yaml", "r: 9\n")
	r.write("app/kustomization.yaml", kustomizationHeader+
		"helmCharts:\n  - name: demo\n    releaseName: demo\n    valuesFile: override.yaml\nhelmGlobals:\n  chartHome: charts\n")
	r.commitBase()

	// Change ONLY the values file.
	r.write("app/override.yaml", "r: 11\n")
	r.commitChange()

	summary := r.run()

	r.assertAffected(summary, "app")
	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}
}

// TestReferenceSurfacesDoNotOverMatch is the AC-D12 guard, and the direction the
// Phase 4 suite was missing entirely: widening what counts as a reference must
// not make one directory's files mark a *different* directory.
//
// The fixture is deliberately adversarial. Two sibling directories hold files
// with identical names, and each kustomization references only its own. A
// resolution bug that dropped the directory component — matching on basename, or
// resolving against the wrong root — would mark both, and containment assertions
// would not notice. The assertion is set equality.
func TestReferenceSurfacesDoNotOverMatch(t *testing.T) {
	r := newRepo(t)
	for _, dir := range []string{"alpha", "beta"} {
		r.write(dir+"/kustomization.yaml", kustomizationHeader+
			"resources:\n  - deployment.yaml\npatches:\n  - path: patch.yaml\nconfigMapGenerator:\n  - name: cm\n    files:\n      - data.txt\n")
		r.write(dir+"/deployment.yaml",
			"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 1\n  selector:\n    matchLabels: {app: a}\n  template:\n    metadata:\n      labels: {app: a}\n    spec:\n      containers:\n        - name: c\n          image: nginx\n")
		r.write(dir+"/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 2\n")
		r.write(dir+"/data.txt", "hello\n")
	}
	r.commitBase()

	// Touch only alpha's files, across three different reference surfaces.
	r.write("alpha/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 9\n")
	r.write("alpha/data.txt", "changed\n")
	r.commitChange()

	summary := r.run()

	// alpha only. beta has identically named files and must not be dragged in.
	r.assertAffected(summary, "alpha")
	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}
}

// TestCrossDirectoryPatchComposesWithPhase1 is the AC-D11 guard: the new
// reference surfaces resolve by the same rules as `resources`, including the
// cross-directory case Phase 1 unlocked. A patch held outside the kustomization
// directory must mark it when that patch changes.
func TestCrossDirectoryPatchComposesWithPhase1(t *testing.T) {
	r := newRepo(t)
	r.write("shared/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 2\n")
	r.write("app/deployment.yaml",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 1\n  selector:\n    matchLabels: {app: a}\n  template:\n    metadata:\n      labels: {app: a}\n    spec:\n      containers:\n        - name: c\n          image: nginx\n")
	r.write("app/kustomization.yaml", kustomizationHeader+
		"resources:\n  - deployment.yaml\npatches:\n  - path: ../shared/patch.yaml\n")
	r.commitBase()

	r.write("shared/patch.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: app\nspec:\n  replicas: 9\n")
	r.commitChange()

	summary := r.run()

	// Reached only because Phase 1 removed the containment guard AND Phase 4
	// parses patches: neither alone is enough.
	r.assertAffected(summary, "app")
}

// shallowClone makes a depth-1 clone of the fixture repo and returns its path.
// The `file://` form matters: cloning from a plain path silently ignores
// --depth, and the test would then pass for the wrong reason.
func (r *repo) shallowClone() string {
	r.t.Helper()

	parent, err := filepath.EvalSymlinks(r.t.TempDir())
	if err != nil {
		r.t.Fatalf("EvalSymlinks: %v", err)
	}
	dst := filepath.Join(parent, "shallow")
	cmd := exec.Command("git", "clone", "-q", "--depth", "1", "file://"+r.dir, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("shallow clone failed: %v\n%s", err, out)
	}

	check := exec.Command("git", "rev-parse", "--is-shallow-repository")
	check.Dir = dst
	out, err := check.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "true" {
		r.t.Fatalf("fixture is not shallow (--depth ignored): %s", out)
	}
	return dst
}

// runBinary builds and runs the real action binary against dir, returning its
// stdout, its $GITHUB_OUTPUT contents and its exit code. This is the only way to
// exercise the exit-code and INPUT_* handling that lives in main().
func runBinary(t *testing.T, dir string, env map[string]string) (stdout, ghOutput string, code int) {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "kbc")
	build := exec.Command("go", "build", "-o", bin, "./cmd/action")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	outFile := filepath.Join(t.TempDir(), "gh_output")
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+outFile)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	combined, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run failed: %v\n%s", err, combined)
	}

	data, readErr := os.ReadFile(outFile)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("read outputs: %v", readErr)
	}
	return string(combined), string(data), code
}

// repoRoot locates the module root from the test's working directory.
func repoRoot(t *testing.T) string {
	t.Helper()

	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("locate repo root: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestShallowCloneDegradesToFullScan is the headline scenario: on a depth-1
// checkout the base ref is unreachable, and the run must validate everything
// rather than crash with a raw git error or conclude nothing changed.
func TestShallowCloneDegradesToFullScan(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.commitBase()
	base := r.base
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	shallow := r.shallowClone()
	stdout, outputs, code := runBinary(t, shallow, map[string]string{"INPUT_BASE-REF": base})

	if code != 0 {
		t.Errorf("a shallow clone whose manifests are fine must pass, got exit %d\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "shallow clone") || !strings.Contains(stdout, "fetch-depth: 0") {
		t.Errorf("the diagnostic must name the cause and the remedy, got:\n%s", stdout)
	}
	if !strings.Contains(outputs, "change-detection-mode=full-scan") {
		t.Errorf("the degradation must be machine-visible, got outputs:\n%s", outputs)
	}
	if !strings.Contains(outputs, "success-count=1") {
		t.Errorf("the full scan must actually validate the kustomization, got:\n%s", outputs)
	}
}

// TestShallowCloneFullScanStillCatchesBreakage is the point of the fallback: a
// degraded run must not become a green run. Nothing is diffable, so everything
// is validated, and a broken manifest still fails.
func TestShallowCloneFullScanStillCatchesBreakage(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - missing.yaml\n")
	r.commitBase()
	base := r.base
	r.write("app/other.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: o\n")
	r.commitChange()

	shallow := r.shallowClone()
	_, outputs, code := runBinary(t, shallow, map[string]string{"INPUT_BASE-REF": base})

	if code == 0 {
		t.Errorf("a broken manifest must fail even on the degraded path, outputs:\n%s", outputs)
	}
	if !strings.Contains(outputs, "change-detection-mode=full-scan") {
		t.Errorf("expected full-scan mode, got:\n%s", outputs)
	}
}

// TestShallowCloneFailModeWritesNoOutputs covers the opt-out and its contract:
// the run aborts before determining what to build, so it took neither mode and
// must publish nothing rather than claim one.
func TestShallowCloneFailModeWritesNoOutputs(t *testing.T) {
	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources: []\n")
	r.commitBase()
	base := r.base
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.commitChange()

	shallow := r.shallowClone()
	stdout, outputs, code := runBinary(t, shallow, map[string]string{
		"INPUT_BASE-REF":             base,
		"INPUT_ON-UNRESOLVABLE-BASE": "fail",
	})

	if code != 1 {
		t.Errorf("fail mode must exit 1, got %d\n%s", code, stdout)
	}
	if strings.Contains(outputs, "change-detection-mode") {
		t.Errorf("an aborted run took neither mode and must publish none, got:\n%s", outputs)
	}
	if outputs != "" {
		t.Errorf("an aborted run must write no outputs at all, got:\n%s", outputs)
	}
	if !strings.Contains(stdout, "fetch-depth: 0") {
		t.Errorf("fail mode must still explain the cause, got:\n%s", stdout)
	}
}

// TestResolvedBaseIsUnaffected pins that the fast path is untouched: a normal
// full checkout still diffs, and still reports mode=diff.
func TestResolvedBaseIsUnaffected(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.write("untouched/kustomization.yaml", kustomizationHeader+"resources: []\n")
	r.commitBase()
	base := r.base
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	_, outputs, code := runBinary(t, r.dir, map[string]string{"INPUT_BASE-REF": base})

	if code != 0 {
		t.Errorf("expected success, got %d\noutputs:\n%s", code, outputs)
	}
	if !strings.Contains(outputs, "change-detection-mode=diff") {
		t.Errorf("a resolvable base must report diff mode, got:\n%s", outputs)
	}
	// Only app was touched, so untouched/ must NOT be validated: this is what
	// separates diff mode from the fallback.
	if !strings.Contains(outputs, "success-count=1") {
		t.Errorf("diff mode must validate only what changed, got:\n%s", outputs)
	}
}

// TestBadRefIsNotBlamedOnShallowness covers the second probe's whole purpose:
// recommending fetch-depth for a typo'd branch sends people to fix the wrong
// thing.
func TestBadRefIsNotBlamedOnShallowness(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources: []\n")
	r.commitBase()
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.commitChange()

	stdout, outputs, _ := runBinary(t, r.dir, map[string]string{"INPUT_BASE-REF": "no-such-branch"})

	if strings.Contains(stdout, "fetch-depth") && !strings.Contains(stdout, "will NOT help") {
		t.Errorf("a bad ref in a complete repo must not be blamed on shallowness, got:\n%s", stdout)
	}
	if !strings.Contains(outputs, "change-detection-mode=full-scan") {
		t.Errorf("expected the fallback, got:\n%s", outputs)
	}
}

// TestBuildTimeoutInputIsReadByTheBinary is the wiring guard. This repo already
// declares an input the binary never reads (kustomize-version), so declaring one
// proves nothing: this runs the built binary and compares behaviour at two
// values of the input.
func TestBuildTimeoutInputIsReadByTheBinary(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.commitBase()
	base := r.base
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	t.Run("a generous limit passes", func(t *testing.T) {
		_, outputs, code := runBinary(t, r.dir, map[string]string{
			"INPUT_BASE-REF":      base,
			"INPUT_BUILD-TIMEOUT": "2m",
		})
		if code != 0 {
			t.Errorf("expected success, got %d\n%s", code, outputs)
		}
	})

	t.Run("an impossible limit times out", func(t *testing.T) {
		stdout, _, code := runBinary(t, r.dir, map[string]string{
			"INPUT_BASE-REF":      base,
			"INPUT_BUILD-TIMEOUT": "1ms",
		})
		if code == 0 {
			t.Errorf("a 1ms limit must time out, got exit 0\n%s", stdout)
		}
		if !strings.Contains(stdout, "Timed out") {
			t.Errorf("the report must say it timed out, got:\n%s", stdout)
		}
		if !strings.Contains(stdout, "build-timeout") {
			t.Errorf("the report must name the input that changes the limit, got:\n%s", stdout)
		}
	})

	t.Run("a malformed value fails fast, before any build", func(t *testing.T) {
		stdout, _, code := runBinary(t, r.dir, map[string]string{
			"INPUT_BASE-REF":      base,
			"INPUT_BUILD-TIMEOUT": "2 minutes",
		})
		if code != 1 {
			t.Errorf("a malformed duration must exit 1, got %d\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "not a valid duration") {
			t.Errorf("the error must name the problem, got:\n%s", stdout)
		}
		if strings.Contains(stdout, "Detecting changed files") {
			t.Errorf("validation must happen before any work, got:\n%s", stdout)
		}
	})

	t.Run("a zero value is rejected rather than silently defaulted", func(t *testing.T) {
		stdout, _, code := runBinary(t, r.dir, map[string]string{
			"INPUT_BASE-REF":      base,
			"INPUT_BUILD-TIMEOUT": "0s",
		})
		if code != 1 {
			t.Errorf("zero must be rejected, got %d\n%s", code, stdout)
		}
	})
}

// TestTimedOutBuildIsNotListedAsBuildError covers the reporting contract: a
// timeout is a failure, but rendering it under "Build Errors" would tell the
// user their manifest is broken when it is merely slow.
func TestTimedOutBuildIsNotListedAsBuildError(t *testing.T) {
	requireBinary(t, "kustomize")

	r := newRepo(t)
	r.write("app/kustomization.yaml", kustomizationHeader+"resources:\n  - cm.yaml\n")
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n")
	r.commitBase()
	base := r.base
	r.write("app/cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  labels: {a: b}\n")
	r.commitChange()

	summaryFile := filepath.Join(t.TempDir(), "summary.md")
	stdout, _, _ := runBinary(t, r.dir, map[string]string{
		"INPUT_BASE-REF":      base,
		"INPUT_BUILD-TIMEOUT": "1ms",
		"GITHUB_STEP_SUMMARY": summaryFile,
	})

	data, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatalf("read summary: %v", err)
	}
	got := string(data)

	if !strings.Contains(got, "### ⏱️ Timed Out") {
		t.Errorf("the summary must have a timeout section, got:\n%s", got)
	}
	if _, errSection, found := strings.Cut(got, "### ❌ Build Errors"); found {
		errSection, _, _ = strings.Cut(errSection, "### ")
		if strings.Contains(errSection, "app") {
			t.Errorf("a timeout must not be rendered as a build error:\n%s", errSection)
		}
	}
	if !strings.Contains(stdout, "⏱️") {
		t.Errorf("the console must distinguish a timeout, got:\n%s", stdout)
	}
}

// TestReleaseGoVersionMatchesGoMod guards a coupling that is invisible until it
// breaks the release: the goreleaser action pins its own Go and sets
// GOTOOLCHAIN=local, so it cannot self-upgrade. If go.mod requires a newer
// toolchain than the workflow passes, the release fails after the merge — when
// it is most expensive to notice.
func TestReleaseGoVersionMatchesGoMod(t *testing.T) {
	root := repoRoot(t)

	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	m := regexp.MustCompile(`(?m)^go (\d+\.\d+(?:\.\d+)?)`).FindSubmatch(goMod)
	if m == nil {
		t.Fatal("no go directive found in go.mod")
	}
	want := string(m[1])

	wf, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "build-release.yml"))
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	w := regexp.MustCompile(`go-version:\s*'([^']+)'`).FindSubmatch(wf)
	if w == nil {
		t.Fatal("the release workflow must pin go-version explicitly")
	}
	if got := string(w[1]); got != want {
		t.Errorf("release workflow go-version = %s, but go.mod requires %s.\n"+
			"The action sets GOTOOLCHAIN=local, so a mismatch fails the release after merge.", got, want)
	}
}

// componentWithPatch stages the PR #196 shape: one component carrying a
// strategic-merge patch, consumed by envs overlays that each own a Deployment
// for the patch to target.
func (r *repo) componentWithPatch(envs ...string) {
	r.t.Helper()

	r.write("manifests/components/probe-tuning/kustomization.yaml",
		"apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\npatches:\n  - path: probe-patch.yaml\n")
	r.write("manifests/components/probe-tuning/probe-patch.yaml",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\nspec:\n  replicas: 3\n")

	for _, env := range envs {
		r.write("manifests/overlays/app/"+env+"/deployment.yaml",
			"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\nspec:\n  replicas: 1\n  selector:\n    matchLabels:\n      app: api\n  template:\n    metadata:\n      labels:\n        app: api\n    spec:\n      containers:\n        - name: api\n          image: nginx\n")
		r.write("manifests/overlays/app/"+env+"/kustomization.yaml",
			kustomizationHeader+"resources:\n  - deployment.yaml\ncomponents:\n  - ../../../components/probe-tuning\n")
	}
}

// TestPatchComponentIsSkippedNotFailed is the regression test for the reported
// defect (spec F-19). Building the component alone fails, because its patch has
// no resource to target outside a parent. The run must stay green and report the
// component as skipped.
func TestPatchComponentIsSkippedNotFailed(t *testing.T) {
	r := newRepo(t)
	r.write("manifests/overlays/app/dev/kustomization.yaml", kustomizationHeader)
	r.commitBase()

	r.componentWithPatch("dev", "int", "acc")
	r.commitChange()

	summary := r.run()

	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}

	component := resultFor(t, summary, r.path("manifests/components/probe-tuning"))
	if !component.Skipped {
		t.Errorf("component should be skipped, got %+v", component)
	}
	if component.Success {
		t.Error("a skipped component must not count as a success")
	}
	if component.SkipReason != "kustomize Component, not a standalone build target" {
		t.Errorf("SkipReason = %q, want the component reason", component.SkipReason)
	}

	for _, env := range []string{"dev", "int", "acc"} {
		res := resultFor(t, summary, r.path("manifests/overlays/app/"+env))
		if !res.Success {
			t.Errorf("overlay %s should have built: %s", env, res.Error)
		}
	}

	if summary.Success+summary.Failed+summary.Skipped != summary.Total {
		t.Errorf("counts do not add up: %d + %d + %d != %d",
			summary.Success, summary.Failed, summary.Skipped, summary.Total)
	}
}

// TestBrokenComponentFailsThroughItsParents is the anti-false-pass guard
// (spec F-20). Without it, the whole justification for skipping components is
// unproven: the skip is only acceptable because every consumer inflates the
// component in full and goes red when it is broken.
func TestBrokenComponentFailsThroughItsParents(t *testing.T) {
	r := newRepo(t)
	r.write("manifests/overlays/app/dev/kustomization.yaml", kustomizationHeader)
	r.commitBase()

	r.componentWithPatch("dev", "int")
	// Break it: the component now references a file that does not exist.
	r.write("manifests/components/probe-tuning/kustomization.yaml",
		"apiVersion: kustomize.config.k8s.io/v1alpha1\nkind: Component\npatches:\n  - path: does-not-exist.yaml\n")
	r.commitChange()

	summary := r.run()

	if summary.Failed == 0 {
		t.Fatalf("a broken component must turn the run red through its parents, got %d failed\n     %s",
			summary.Failed, paths(summary))
	}

	for _, env := range []string{"dev", "int"} {
		res := resultFor(t, summary, r.path("manifests/overlays/app/"+env))
		if res.Success {
			t.Errorf("overlay %s consumes a broken component and must fail", env)
		}
	}
}

// TestComponentFileEditValidatesConsumers covers spec F-21. The `components:`
// graph edge is what carries validation now that the component itself is never
// built, so losing that edge would be a silent false pass.
func TestComponentFileEditValidatesConsumers(t *testing.T) {
	r := newRepo(t)
	r.componentWithPatch("dev", "int", "acc")
	r.commitBase()

	// Touch ONLY a file inside the component directory.
	r.write("manifests/components/probe-tuning/probe-patch.yaml",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: api\nspec:\n  replicas: 5\n")
	r.commitChange()

	summary := r.run()

	if summary.Failed != 0 {
		t.Errorf("expected no failures, got %d\n     %s", summary.Failed, paths(summary))
	}

	for _, env := range []string{"dev", "int", "acc"} {
		res := resultFor(t, summary, r.path("manifests/overlays/app/"+env))
		if !res.Success {
			t.Errorf("overlay %s must be validated when the component changes: skipped=%v err=%s",
				env, res.Skipped, res.Error)
		}
	}
}
