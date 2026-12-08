// Package terraform runs a stack's plan and apply on the machine. The state lives in the control
// plane behind terraform's http backend; only resource addresses and actions are reported back.
package terraform

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ownship/agent/internal/executors"
	agentv1 "github.com/ownship/agent/internal/gen/ownship/agent/v1"
)

// An apply can create a cluster; a plan that runs this long has hung on a provider.
const runTimeout = 2 * time.Hour

// Run directories kept per stack, so a recent plan can still be applied.
const keepRuns = 5

const overrideFile = "_ownship_backend_override.tf"
const overrideBody = "terraform {\n  backend \"http\" {}\n}\n"

var (
	idRE      = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
	versionRE = regexp.MustCompile(`^\d{1,2}\.\d{1,3}\.\d{1,3}$`)
	envKeyRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,140}$`)
	// The control plane refuses these too; a rogue command still can't redirect the state.
	reservedEnv = regexp.MustCompile(`^(TF_HTTP_|TF_CLI_ARGS|TF_DATA_DIR|TF_WORKSPACE|TF_PLUGIN_CACHE_DIR|TF_CLI_CONFIG_FILE|TF_IN_AUTOMATION|TF_INPUT|HOME$|PATH$)`)
)

type Runner struct {
	root string
	log  *slog.Logger

	mu     sync.Mutex
	stacks map[string]*sync.Mutex

	// Swapped in tests.
	install  func(ctx context.Context, version string, onLine executors.LogFunc) (string, error)
	checkout func(ctx context.Context, repo *agentv1.RepoSource, dest string, onLine executors.LogFunc) error
	asUser   *credential
}

func New(root string, log *slog.Logger) *Runner {
	r := &Runner{root: root, log: log, stacks: map[string]*sync.Mutex{}, checkout: executors.GitCheckout}
	r.install = r.installBinary
	r.asUser = unprivileged()
	return r
}

func (r *Runner) lock(stackID string) func() {
	r.mu.Lock()
	m, ok := r.stacks[stackID]
	if !ok {
		m = &sync.Mutex{}
		r.stacks[stackID] = m
	}
	r.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// Handle runs one command and always answers with a TerraformResult.
func (r *Runner) Handle(ctx context.Context, cmd *agentv1.TerraformRun, emit executors.Emit) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	res := &agentv1.TerraformResult{RunId: cmd.GetRunId()}
	var seq uint64
	var emitMu sync.Mutex
	onLine := func(stream agentv1.LogStream, line string) {
		emitMu.Lock()
		defer emitMu.Unlock()
		seq++
		_ = emit(&agentv1.Event{Payload: &agentv1.Event_TerraformLog{TerraformLog: &agentv1.TerraformLog{
			RunId: cmd.GetRunId(), Seq: seq, Stream: stream, Data: line, Ts: time.Now().UnixMilli(),
		}}})
	}
	if err := r.run(ctx, cmd, onLine, res); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("terraform ran longer than %s and was stopped", runTimeout)
		}
		res.Ok = false
		res.Error = err.Error()
		onLine(agentv1.LogStream_LOG_STREAM_SYSTEM_ERROR, err.Error())
	} else {
		res.Ok = true
	}
	_ = emit(&agentv1.Event{Payload: &agentv1.Event_TerraformResult{TerraformResult: res}})
}

func (r *Runner) run(ctx context.Context, cmd *agentv1.TerraformRun, onLine executors.LogFunc, res *agentv1.TerraformResult) error {
	if !idRE.MatchString(cmd.GetStackId()) || !idRE.MatchString(cmd.GetRunId()) {
		return errors.New("malformed stack or run id")
	}
	defer r.lock(cmd.GetStackId())()
	stackDir := filepath.Join(r.root, "stacks", cmd.GetStackId())
	switch cmd.GetKind() {
	case "cleanup":
		return os.RemoveAll(stackDir)
	case "plan":
		return r.plan(ctx, cmd, stackDir, onLine, res)
	case "apply":
		return r.apply(ctx, cmd, stackDir, onLine)
	}
	return fmt.Errorf("unknown terraform step %q", cmd.GetKind())
}

func (r *Runner) plan(ctx context.Context, cmd *agentv1.TerraformRun, stackDir string, onLine executors.LogFunc, res *agentv1.TerraformResult) error {
	bin, err := r.binary(ctx, cmd.GetTerraformVersion(), onLine)
	if err != nil {
		return err
	}
	runDir := filepath.Join(stackDir, "runs", cmd.GetRunId())
	if err := os.RemoveAll(runDir); err != nil {
		return err
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return err
	}
	src := filepath.Join(runDir, "src")
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM, "Cloning "+cmd.GetRepo().GetCloneUrl())
	if err := r.checkout(ctx, cmd.GetRepo(), src, onLine); err != nil {
		return fmt.Errorf("clone failed: %w", err)
	}
	if sha, err := exec.CommandContext(ctx, "git", "-C", src, "rev-parse", "HEAD").Output(); err == nil {
		res.CommitSha = strings.TrimSpace(string(sha))
	}
	_ = os.RemoveAll(filepath.Join(src, ".git"))
	work, err := workingDir(src, cmd.GetWorkingDir())
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, overrideFile), []byte(overrideBody), 0o644); err != nil {
		return err
	}
	if err := r.handOver(runDir); err != nil {
		return err
	}
	env, err := r.env(cmd, runDir)
	if err != nil {
		return err
	}
	tf := func(args ...string) *exec.Cmd { return r.command(ctx, bin, work, env, args...) }

	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM, "terraform init")
	if err := stream(tf("init", "-input=false", "-no-color"), onLine); err != nil {
		return fmt.Errorf("terraform init failed: %w", err)
	}
	args := []string{"plan", "-input=false", "-no-color", "-lock-timeout=60s", "-out=tfplan"}
	if cmd.GetDestroy() {
		args = append(args, "-destroy")
	}
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM, "terraform "+strings.Join(args[:1], " ")+planNote(cmd.GetDestroy()))
	if err := stream(tf(args...), onLine); err != nil {
		return fmt.Errorf("terraform plan failed: %w", err)
	}
	// The JSON carries attribute values; it is parsed here and never logged or sent.
	show := tf("show", "-json", "tfplan")
	out, err := show.Output()
	if err != nil {
		return fmt.Errorf("reading the plan failed: %w", err)
	}
	changes, outputs, err := ParsePlan(out)
	if err != nil {
		return err
	}
	res.Changes = changes
	res.Outputs = outputs
	r.prune(stackDir, cmd.GetRunId())
	return nil
}

func planNote(destroy bool) string {
	if destroy {
		return " (destroy)"
	}
	return ""
}

func (r *Runner) apply(ctx context.Context, cmd *agentv1.TerraformRun, stackDir string, onLine executors.LogFunc) error {
	if !idRE.MatchString(cmd.GetPlanRunId()) {
		return errors.New("an apply names the plan it approves")
	}
	runDir := filepath.Join(stackDir, "runs", cmd.GetPlanRunId())
	work, err := workingDir(filepath.Join(runDir, "src"), cmd.GetWorkingDir())
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(work, "tfplan")); err != nil {
		return errors.New("the approved plan is no longer on this machine; plan again")
	}
	bin, err := r.binary(ctx, cmd.GetTerraformVersion(), onLine)
	if err != nil {
		return err
	}
	env, err := r.env(cmd, runDir)
	if err != nil {
		return err
	}
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM, "terraform apply")
	err = stream(r.command(ctx, bin, work, env, "apply", "-input=false", "-no-color", "-lock-timeout=60s", "tfplan"), onLine)
	// A saved plan can only be applied once, whatever happened.
	_ = os.Remove(filepath.Join(work, "tfplan"))
	if err != nil {
		return fmt.Errorf("terraform apply failed: %w", err)
	}
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM_OK, "Applied")
	return nil
}

func (r *Runner) binary(ctx context.Context, version string, onLine executors.LogFunc) (string, error) {
	if version == "" {
		version = DefaultVersion
	}
	if !versionRE.MatchString(version) {
		return "", fmt.Errorf("terraform version %q is not a release number", version)
	}
	return r.install(ctx, version, onLine)
}

// workingDir resolves dir inside src and refuses a path or symlink that leaves it.
func workingDir(src, dir string) (string, error) {
	dir = strings.Trim(dir, "/")
	if filepath.IsAbs(dir) || strings.Contains(dir, "..") {
		return "", errors.New("the working directory must stay inside the repository")
	}
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", err
	}
	full, err := filepath.EvalSymlinks(filepath.Join(root, dir))
	if err != nil {
		return "", fmt.Errorf("the working directory %q is not in the repository", dir)
	}
	if rel, err := filepath.Rel(root, full); err != nil || strings.HasPrefix(rel, "..") {
		return "", errors.New("the working directory must stay inside the repository")
	}
	if st, err := os.Stat(full); err != nil || !st.IsDir() {
		return "", fmt.Errorf("the working directory %q is not a directory", dir)
	}
	return full, nil
}

// env is built from nothing, so none of the agent's own environment reaches user code.
func (r *Runner) env(cmd *agentv1.TerraformRun, runDir string) ([]string, error) {
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + runDir,
		"TF_IN_AUTOMATION=1",
		"TF_INPUT=0",
		"TF_PLUGIN_CACHE_DIR=" + filepath.Join(r.root, "plugin-cache"),
		"CHECKPOINT_DISABLE=1",
	}
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	keys := make([]string, 0, len(cmd.GetEnv()))
	for k := range cmd.GetEnv() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !envKeyRE.MatchString(k) || reservedEnv.MatchString(k) {
			return nil, fmt.Errorf("variable %q can't be set", k)
		}
		env = append(env, k+"="+cmd.GetEnv()[k])
	}
	b := cmd.GetBackend()
	if b.GetAddress() == "" {
		return nil, errors.New("no state backend in the command")
	}
	env = append(env,
		"TF_HTTP_ADDRESS="+b.GetAddress(),
		"TF_HTTP_LOCK_ADDRESS="+b.GetLockAddress(),
		"TF_HTTP_UNLOCK_ADDRESS="+b.GetUnlockAddress(),
		"TF_HTTP_LOCK_METHOD=POST",
		"TF_HTTP_UNLOCK_METHOD=POST",
		"TF_HTTP_USERNAME="+b.GetUsername(),
		"TF_HTTP_PASSWORD="+b.GetPassword(),
	)
	return env, nil
}

func (r *Runner) command(ctx context.Context, bin, dir string, env []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, bin, args...)
	c.Dir = dir
	c.Env = env
	c.WaitDelay = 30 * time.Second
	r.asUser.apply(c)
	return c
}

// prune keeps the newest run directories, always including the one just made.
func (r *Runner) prune(stackDir, keep string) {
	runs := filepath.Join(stackDir, "runs")
	entries, err := os.ReadDir(runs)
	if err != nil || len(entries) <= keepRuns {
		return
	}
	type dir struct {
		name string
		mod  time.Time
	}
	var dirs []dir
	for _, e := range entries {
		if info, err := e.Info(); err == nil && e.Name() != keep {
			dirs = append(dirs, dir{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for i, d := range dirs {
		if i >= keepRuns-1 {
			_ = os.RemoveAll(filepath.Join(runs, d.name))
		}
	}
}

func stream(c *exec.Cmd, onLine executors.LogFunc) error {
	stdout, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := c.StderrPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	pump := func(rd io.Reader, s agentv1.LogStream) {
		defer wg.Done()
		sc := bufio.NewScanner(rd)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			onLine(s, sc.Text())
		}
	}
	wg.Add(2)
	go pump(stdout, agentv1.LogStream_LOG_STREAM_STDOUT)
	go pump(stderr, agentv1.LogStream_LOG_STREAM_STDERR)
	wg.Wait()
	return c.Wait()
}

type planJSON struct {
	ResourceChanges []struct {
		Address string `json:"address"`
		Type    string `json:"type"`
		Mode    string `json:"mode"`
		Change  struct {
			Actions []string `json:"actions"`
		} `json:"change"`
	} `json:"resource_changes"`
	OutputChanges map[string]json.RawMessage `json:"output_changes"`
}

// ParsePlan keeps each resource's address, type and action; no-ops are dropped.
func ParsePlan(data []byte) ([]*agentv1.TerraformChange, []string, error) {
	var p planJSON
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, nil, fmt.Errorf("the plan is not terraform's JSON: %w", err)
	}
	var out []*agentv1.TerraformChange
	for _, rc := range p.ResourceChanges {
		action := actionOf(rc.Change.Actions)
		if action == "" {
			continue
		}
		out = append(out, &agentv1.TerraformChange{Address: rc.Address, Type: rc.Type, Action: action})
	}
	outputs := make([]string, 0, len(p.OutputChanges))
	for k := range p.OutputChanges {
		outputs = append(outputs, k)
	}
	sort.Strings(outputs)
	return out, outputs, nil
}

func actionOf(actions []string) string {
	a := append([]string(nil), actions...)
	sort.Strings(a)
	switch strings.Join(a, ",") {
	case "create":
		return "create"
	case "update":
		return "update"
	case "delete":
		return "delete"
	case "create,delete":
		return "replace"
	case "read":
		return "read"
	}
	return ""
}
