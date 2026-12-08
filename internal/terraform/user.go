package terraform

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// Terraform runs user code (providers, local-exec), so a root agent drops to nobody for it.
const nobody = 65534

type credential struct{ uid, gid uint32 }

func unprivileged() *credential {
	if os.Geteuid() != 0 {
		return nil
	}
	return &credential{uid: nobody, gid: nobody}
}

func (c *credential) apply(cmd *exec.Cmd) {
	if c == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: c.uid, Gid: c.gid}}
}

// handOver gives the run directory and the shared plugin cache to the user terraform runs as.
func (r *Runner) handOver(runDir string) error {
	cache := filepath.Join(r.root, "plugin-cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	if r.asUser == nil {
		return nil
	}
	// Everything above the run stays root-owned but must be traversable.
	stack := filepath.Dir(filepath.Dir(runDir))
	dirs := []string{r.root, filepath.Dir(stack), stack, filepath.Dir(runDir)}
	// The default parent is the agent's own; a custom AGENT_TERRAFORM_DIR's parent is left alone.
	if filepath.Base(filepath.Dir(r.root)) == "ownship" {
		dirs = append([]string{filepath.Dir(r.root)}, dirs...)
	}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o711); err != nil {
			return err
		}
	}
	for _, d := range []string{runDir, cache} {
		err := filepath.WalkDir(d, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(p, int(r.asUser.uid), int(r.asUser.gid))
		})
		if err != nil {
			return err
		}
	}
	return nil
}
