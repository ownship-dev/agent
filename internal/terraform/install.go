package terraform

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ownship/agent/internal/executors"
	agentv1 "github.com/ownship/agent/internal/gen/ownship/agent/v1"
)

// DefaultVersion matches DEFAULT_TERRAFORM_VERSION in @ownship/core.
const DefaultVersion = "1.9.8"

const releasesHost = "releases.hashicorp.com"

// A terraform zip is ~30 MB; anything far bigger is not a release.
const maxZipBytes = 200 << 20

// installBinary returns the cached binary for version, downloading it once. The zip is checked
// against HashiCorp's SHA256SUMS for that release before anything is unpacked.
func (r *Runner) installBinary(ctx context.Context, version string, onLine executors.LogFunc) (string, error) {
	dir := filepath.Join(r.root, "bin", version)
	bin := filepath.Join(dir, "terraform")
	if st, err := os.Stat(bin); err == nil && st.Mode().IsRegular() {
		return bin, nil
	}
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM, fmt.Sprintf("Downloading Terraform %s", version))
	name := fmt.Sprintf("terraform_%s_%s_%s.zip", version, runtime.GOOS, runtime.GOARCH)
	base := fmt.Sprintf("https://%s/terraform/%s/", releasesHost, version)
	sums, err := fetch(ctx, base+fmt.Sprintf("terraform_%s_SHA256SUMS", version), 64<<10)
	if err != nil {
		return "", err
	}
	want, err := sumFor(sums, name)
	if err != nil {
		return "", err
	}
	zipped, err := fetch(ctx, base+name, maxZipBytes)
	if err != nil {
		return "", err
	}
	got := sha256.Sum256(zipped)
	if hex.EncodeToString(got[:]) != want {
		return "", fmt.Errorf("%s does not match its published checksum", name)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := unpack(zipped, bin); err != nil {
		return "", err
	}
	onLine(agentv1.LogStream_LOG_STREAM_SYSTEM_OK, fmt.Sprintf("Terraform %s installed", version))
	return bin, nil
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: 10 * time.Minute,
		// Releases are served from the host itself; a redirect elsewhere is refused.
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.Hostname() != releasesHost {
				return errors.New("refusing a redirect away from " + releasesHost)
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", releasesHost, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the download from %s is too large", releasesHost)
	}
	return data, nil
}

func sumFor(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[1] == name && len(fields[0]) == 64 {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("no Terraform build for %s", name)
}

// unpack writes only the zip's terraform entry, through a temp file renamed into place.
func unpack(zipped []byte, dest string) error {
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if f.Name != "terraform" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		tmp, err := os.CreateTemp(filepath.Dir(dest), ".terraform-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if _, err := io.Copy(tmp, io.LimitReader(rc, maxZipBytes*2)); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Chmod(0o755); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), dest)
	}
	return errors.New("the release has no terraform binary")
}
