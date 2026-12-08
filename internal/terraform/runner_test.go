package terraform

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ownship/agent/internal/executors"
	agentv1 "github.com/ownship/agent/internal/gen/ownship/agent/v1"
)

const stackID = "11111111-1111-1111-1111-111111111111"

func TestParsePlanKeepsOnlyAddressesAndActions(t *testing.T) {
	plan := []byte(`{"resource_changes":[
	 {"address":"aws_s3_bucket.a","type":"aws_s3_bucket","change":{"actions":["create"],"after":{"secret":"x"}}},
	 {"address":"null_resource.b","type":"null_resource","change":{"actions":["delete","create"]}},
	 {"address":"data.x.y","type":"x","change":{"actions":["no-op"]}}],
	 "output_changes":{"url":{"after":"secret"},"id":{}}}`)
	changes, outputs, err := ParsePlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].GetAction() != "create" || changes[1].GetAction() != "replace" {
		t.Fatalf("changes = %v", changes)
	}
	if strings.Join(outputs, ",") != "id,url" {
		t.Fatalf("outputs = %v", outputs)
	}
}

func TestWorkingDirStaysInsideTheCheckout(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "infra"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(src, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := workingDir(src, "infra"); err != nil {
		t.Fatalf("infra: %v", err)
	}
	for _, bad := range []string{"../x", "/etc", "escape", "missing"} {
		if _, err := workingDir(src, bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestEnvStartsEmptyAndRefusesBackendOverrides(t *testing.T) {
	t.Setenv("AGENT_SECRET", "leak")
	r := &Runner{root: t.TempDir()}
	cmd := &agentv1.TerraformRun{
		Env:     map[string]string{"TF_VAR_region": "eu", "AWS_ACCESS_KEY_ID": "k"},
		Backend: &agentv1.TerraformBackend{Address: "https://api.test/s", Username: "u", Password: "p"},
	}
	env, err := r.env(cmd, "/run")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "leak") || !strings.Contains(joined, "TF_VAR_region=eu") || !strings.Contains(joined, "TF_HTTP_PASSWORD=p") {
		t.Fatalf("env = %v", env)
	}
	for _, k := range []string{"TF_HTTP_ADDRESS", "TF_CLI_ARGS_apply", "PATH", "bad key"} {
		cmd.Env = map[string]string{k: "x"}
		if _, err := r.env(cmd, "/run"); err == nil {
			t.Errorf("%q was accepted", k)
		}
	}
}

// A fake terraform that records its arguments and writes a plan; enough to drive plan then apply.
const fakeTerraform = `#!/bin/sh
echo "$@" >> "$HOME/calls"
case "$1" in
  init) echo "Initialized";;
  plan) echo planned > tfplan; echo "Plan: 1 to add";;
  show) echo '{"resource_changes":[{"address":"null_resource.a","type":"null_resource","change":{"actions":["create"]}}]}';;
  apply) test -f tfplan || exit 3; echo "Apply complete";;
esac
`

func TestPlanThenApplyTheSavedPlan(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "terraform")
	if err := os.WriteFile(bin, []byte(fakeTerraform), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{root: root, log: slog.New(slog.NewTextHandler(io.Discard, nil)), stacks: map[string]*sync.Mutex{}}
	r.install = func(context.Context, string, executors.LogFunc) (string, error) { return bin, nil }
	r.checkout = func(_ context.Context, _ *agentv1.RepoSource, dest string, _ executors.LogFunc) error {
		return os.MkdirAll(filepath.Join(dest, "infra"), 0o755)
	}
	backend := &agentv1.TerraformBackend{Address: "https://api.test/s"}
	var results []*agentv1.TerraformResult
	emit := func(e *agentv1.Event) error {
		if res := e.GetTerraformResult(); res != nil {
			results = append(results, res)
		}
		return nil
	}
	planID := "22222222-2222-2222-2222-222222222222"
	r.Handle(context.Background(), &agentv1.TerraformRun{RunId: planID, StackId: stackID, Kind: "plan", WorkingDir: "infra", Backend: backend}, emit)
	if len(results) != 1 || !results[0].GetOk() || len(results[0].GetChanges()) != 1 {
		t.Fatalf("plan result = %v", results)
	}
	work := filepath.Join(root, "stacks", stackID, "runs", planID, "src", "infra")
	if _, err := os.Stat(filepath.Join(work, overrideFile)); err != nil {
		t.Fatal("the backend override was not written")
	}

	applyID := "33333333-3333-3333-3333-333333333333"
	apply := &agentv1.TerraformRun{RunId: applyID, StackId: stackID, Kind: "apply", PlanRunId: planID, WorkingDir: "infra", Backend: backend}
	r.Handle(context.Background(), apply, emit)
	if !results[1].GetOk() {
		t.Fatalf("apply failed: %s", results[1].GetError())
	}
	// The saved plan is spent: approving it twice can't apply twice.
	r.Handle(context.Background(), apply, emit)
	if results[2].GetOk() {
		t.Fatal("a plan was applied twice")
	}
}
