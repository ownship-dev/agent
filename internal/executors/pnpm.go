package executors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	agentv1 "github.com/ownship/agent/internal/gen/ownship/agent/v1"
)

// Nixpacks picks pnpm 9 from a 9.0 lockfile, which pnpm 10 writes too; packageManager is the
// only hint it reads, so a pnpm 10 project gets one in the build checkout.
const pnpm10 = "pnpm@10.34.10"

// pnpm 10 allows a pnpm-workspace.yaml of settings only; pnpm 9 refuses one without packages.
var workspacePackages = regexp.MustCompile(`(?m)^packages\s*:`)

const maxManifest = 1 << 20

// buildFiles reads and replaces files at the top of a build checkout, never through a symlink.
type buildFiles interface {
	has(name string) bool
	read(name string) ([]byte, bool)
	replace(name string, data []byte) error
}

// pinPnpm10 returns package.json naming pnpm 10 when the checkout is a pnpm 10 project
// without a packageManager field.
func pinPnpm10(pkg, workspace []byte) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(pkg, &fields) != nil || fields == nil {
		return nil, false
	}
	if _, set := fields["packageManager"]; set || workspacePackages.Match(workspace) {
		return nil, false
	}
	entry := `"packageManager": "` + pnpm10 + `"`
	var out []byte
	if len(fields) == 0 {
		out = []byte("{" + entry + "}\n")
	} else {
		at := bytes.IndexByte(pkg, '{') + 1
		out = append(append(append([]byte{}, pkg[:at]...), "\n  "+entry+","...), pkg[at:]...)
	}
	if !json.Valid(out) {
		return nil, false
	}
	return out, true
}

// usePnpm10 pins pnpm 10 for Nixpacks when the checkout needs it; a failure only logs, since
// the build then fails with pnpm's own error.
func usePnpm10(f buildFiles, logLine LogFunc) {
	if !f.has("pnpm-lock.yaml") {
		return
	}
	workspace, ok := f.read("pnpm-workspace.yaml")
	if !ok {
		return
	}
	pkg, ok := f.read("package.json")
	if !ok {
		return
	}
	pinned, ok := pinPnpm10(pkg, workspace)
	if !ok {
		return
	}
	if err := f.replace("package.json", pinned); err != nil {
		logLine(agentv1.LogStream_LOG_STREAM_SYSTEM_WARN, "could not pin pnpm 10: "+err.Error())
		return
	}
	logLine(agentv1.LogStream_LOG_STREAM_SYSTEM, "pnpm-workspace.yaml has no packages list, a pnpm 10 project: building with "+pnpm10+
		" (set packageManager in package.json to choose the version)")
}

type hostFiles string

func (d hostFiles) regular(name string) (os.FileInfo, bool) {
	fi, err := os.Lstat(filepath.Join(string(d), name))
	return fi, err == nil && fi.Mode().IsRegular()
}

func (d hostFiles) has(name string) bool {
	_, ok := d.regular(name)
	return ok
}

func (d hostFiles) read(name string) ([]byte, bool) {
	fi, ok := d.regular(name)
	if !ok || fi.Size() > maxManifest {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(string(d), name))
	return b, err == nil
}

// replace renames a fresh file over the old one, so a symlink planted there is replaced, not followed.
func (d hostFiles) replace(name string, data []byte) error {
	fi, ok := d.regular(name)
	if !ok {
		return fmt.Errorf("%s is not a regular file", name)
	}
	tmp, err := os.CreateTemp(string(d), "."+name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(string(d), name))
}

// guestFiles is hostFiles inside a workload's guest; paths stay positional, never in the script.
type guestFiles struct {
	ctx context.Context
	ref guestRef
	dir string
}

const (
	guestRegularScript = `test -f "$1" && test ! -L "$1"`
	guestReplaceScript = `t=$(mktemp "$1.XXXXXX") && cat > "$t" && chmod 644 "$t" && mv -f "$t" "$1"`
)

func (g guestFiles) path(name string) string { return g.dir + "/" + name }

func (g guestFiles) has(name string) bool {
	return g.ref.cmd(g.ctx, "sh", "-c", guestRegularScript, "sh", g.path(name)).Run() == nil
}

func (g guestFiles) read(name string) ([]byte, bool) {
	if !g.has(name) {
		return nil, false
	}
	b, err := g.ref.cmd(g.ctx, "head", "-c", fmt.Sprint(maxManifest+1), "--", g.path(name)).Output()
	return b, err == nil && len(b) <= maxManifest
}

func (g guestFiles) replace(name string, data []byte) error {
	cmd := g.ref.cmd(g.ctx, "sh", "-c", guestReplaceScript, "sh", g.path(name))
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
