package deploy

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mgh3326/shiftgate/internal/config"
	"github.com/mgh3326/shiftgate/internal/state"
)

const releaseDownloadLimit = 1 << 30

func (r *binaryRun) webURL(segment string) string {
	base := r.GitHubWebBaseURL
	if base == "" {
		base = "https://github.com"
	}
	return strings.TrimRight(base, "/") + "/" + r.bin.GitHub + "/releases/" + segment
}

func (r *binaryRun) latest(ctx context.Context) (string, error) {
	// RoundTrip leaves Location parsing to us, including a malformed
	// redirect, which is a bad latest tag rather than a network error.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.webURL("latest"), nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", nil
	}
	location, err := resp.Location()
	if err != nil {
		return "", nil
	}
	tag := filepath.Base(location.Path)
	if strings.HasSuffix(location.Path, "/") || !config.ValidReleaseTag(tag) {
		return "", nil
	}
	return tag, nil
}

func newerRelease(tag, installed string) bool {
	if installed == "" {
		return true
	}
	a, b := strings.Split(tag[1:], "."), strings.Split(installed[1:], ".")
	for i := range a {
		x, y := strings.TrimLeft(a[i], "0"), strings.TrimLeft(b[i], "0")
		if len(x) != len(y) {
			return len(x) > len(y)
		}
		if x != y {
			return x > y
		}
	}
	return false
}

func (r *binaryRun) downloadPath(tag string) string {
	return filepath.Join(r.Store.Dir, r.bin.Name, "dl", tag, r.bin.AssetFor(tag))
}

func (r *binaryRun) candidate(ctx context.Context, tag string) (state.BinaryRelease, string, error) {
	asset := r.bin.AssetFor(tag)
	candidate := state.BinaryRelease{
		Tag: tag, Asset: &asset,
		Path: r.downloadPath(tag),
	}
	err := r.download(ctx, tag, "SHA256SUMS", func(body io.Reader) error {
		scan := bufio.NewScanner(body)
		for scan.Scan() {
			fields := strings.Fields(scan.Text())
			if len(fields) < 2 || strings.TrimPrefix(fields[1], "*") != asset {
				continue
			}
			sum := strings.ToLower(fields[0])
			if !digestRE.MatchString("sha256:" + sum) {
				return fmt.Errorf("invalid SHA256SUMS entry for %s", asset)
			}
			if candidate.SHA256 != "" && candidate.SHA256 != sum {
				return fmt.Errorf("conflicting SHA256SUMS entries for %s", asset)
			}
			candidate.SHA256 = sum
		}
		return scan.Err()
	})
	if err != nil {
		return candidate, "", err
	}
	if candidate.SHA256 == "" {
		return candidate, "no_asset", nil
	}
	if cached := r.cur.Gate; cached != nil && cached.Tag == tag &&
		r.freshWaiting(cached.Verdict, cached.Reason, cached.CheckedAt, r.bin.Recheck.D()) {
		return candidate, cached.Reason, nil
	}
	commit, reason := r.githubCommitStatus(ctx, r.bin.GitHub, tag, r.bin.RequireStatus)
	if reason == "" && !revisionRE.MatchString(commit) {
		reason = "status_unreadable"
	}
	if reason != "" {
		r.cur.Gate = &state.BinaryGate{Tag: tag, Verdict: FollowWaiting, Reason: reason, CheckedAt: r.now()}
		return candidate, reason, r.save()
	}
	candidate.Commit = &commit
	if r.cur.Gate != nil {
		r.cur.Gate = nil
		return candidate, "", r.save()
	}
	return candidate, "", nil
}

func (r *binaryRun) download(ctx context.Context, tag, asset string, read func(io.Reader) error) error {
	client := http.Client{Timeout: 5 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.webURL("download/"+tag+"/"+asset), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		// Redirects to release storage can contain signed query parameters.
		return fmt.Errorf("could not download %s", asset)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", asset, resp.StatusCode)
	}
	if resp.ContentLength > releaseDownloadLimit {
		return fmt.Errorf("download %s exceeds 1 GiB", asset)
	}
	limit := &io.LimitedReader{R: resp.Body, N: releaseDownloadLimit + 1}
	if err := read(limit); err != nil {
		return err
	}
	if limit.N == 0 {
		return fmt.Errorf("download %s exceeds 1 GiB", asset)
	}
	return nil
}

func (r *binaryRun) downloadCandidate(ctx context.Context, candidate state.BinaryRelease) error {
	if err := os.MkdirAll(filepath.Dir(candidate.Path), 0o700); err != nil {
		return err
	}
	// Use a fresh inode so an interrupted or mismatched download can never
	// leave an executable candidate at the expected path.
	if err := removeSyncedFile(candidate.Path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(candidate.Path), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	sum := sha256.New()
	err = r.download(ctx, candidate.Tag, *candidate.Asset, func(body io.Reader) error {
		_, err := io.Copy(io.MultiWriter(f, sum), body)
		return err
	})
	if err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != candidate.SHA256 {
		return fmt.Errorf("sha256 mismatch for %s", *candidate.Asset)
	}
	if err := f.Chmod(0o755); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), candidate.Path)
}
