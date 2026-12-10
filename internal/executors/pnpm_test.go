package executors

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const settingsOnly = "onlyBuiltDependencies:\n  - esbuild\n"

func TestPinPnpm10(t *testing.T) {
	pkg := []byte("{\n  \"name\": \"app\",\n  \"scripts\": {\"build\": \"vite build\"}\n}\n")
	out, ok := pinPnpm10(pkg, []byte(settingsOnly))
	if !ok {
		t.Fatal("a settings-only workspace is a pnpm 10 project")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("pinned package.json is not JSON: %v\n%s", err, out)
	}
	if got["packageManager"] != pnpm10 || got["name"] != "app" {
		t.Errorf("pinned %v", got)
	}
	if out, ok := pinPnpm10([]byte("{}"), []byte(settingsOnly)); !ok || !json.Valid(out) {
		t.Errorf("empty package.json: %q %v", out, ok)
	}
	for name, c := range map[string][2]string{
		"workspace lists packages": {`{"name":"a"}`, "packages:\n  - apps/*\n" + settingsOnly},
		"packageManager chosen":    {`{"name":"a","packageManager":"pnpm@9.15.9"}`, settingsOnly},
		"not JSON":                 {`{"name":`, settingsOnly},
		"not an object":            {`[]`, settingsOnly},
	} {
		if _, ok := pinPnpm10([]byte(c[0]), []byte(c[1])); ok {
			t.Errorf("%s: pinned", name)
		}
	}
}

func writeCheckout(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestUsePnpm10OnTheHost(t *testing.T) {
	dir := writeCheckout(t, map[string]string{
		"package.json": `{"name":"a"}`, "pnpm-workspace.yaml": settingsOnly, "pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
	})
	usePnpm10(hostFiles(dir), noLog)
	b, _ := os.ReadFile(filepath.Join(dir, "package.json"))
	if !strings.Contains(string(b), pnpm10) {
		t.Errorf("not pinned: %s", b)
	}

	noLock := writeCheckout(t, map[string]string{"package.json": `{"name":"a"}`, "pnpm-workspace.yaml": settingsOnly})
	usePnpm10(hostFiles(noLock), noLog)
	if b, _ := os.ReadFile(filepath.Join(noLock, "package.json")); string(b) != `{"name":"a"}` {
		t.Errorf("pinned without a pnpm lockfile: %s", b)
	}
}

// A repo can make package.json a symlink to a host file; the pin must never write through it.
func TestUsePnpm10NeverFollowsASymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "victim.json")
	if err := os.WriteFile(outside, []byte(`{"name":"victim"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := writeCheckout(t, map[string]string{"pnpm-workspace.yaml": settingsOnly, "pnpm-lock.yaml": "x"})
	if err := os.Symlink(outside, filepath.Join(dir, "package.json")); err != nil {
		t.Fatal(err)
	}
	usePnpm10(hostFiles(dir), noLog)
	if b, _ := os.ReadFile(outside); string(b) != `{"name":"victim"}` {
		t.Errorf("wrote through the symlink: %s", b)
	}
}

func TestGuestScriptsReplaceRatherThanFollow(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "package.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if exec.Command("sh", "-c", guestRegularScript, "sh", link).Run() == nil {
		t.Error("a symlink passed the regular-file check")
	}
	cmd := exec.Command("sh", "-c", guestReplaceScript, "sh", link)
	cmd.Stdin = strings.NewReader("new")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("replace wrote through the symlink: %s", b)
	}
	if b, _ := os.ReadFile(link); string(b) != "new" {
		t.Errorf("replace left %q", b)
	}
}
