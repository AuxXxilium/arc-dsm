package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Entry is a folder of dsm/: one version of a model.
type Entry struct {
	Model, Version, URL, MD5 string
	// Inside is the version the PAT itself names.
	Inside string
}

// compareVersions compares versions' numbers one by one: -10 is above -9.
func compareVersions(a, b string) int {
	numbers := func(v string) (n []int) {
		for _, f := range strings.FieldsFunc(v, func(c rune) bool { return c < '0' || c > '9' }) {
			i, _ := strconv.Atoi(f)
			n = append(n, i)
		}
		return
	}
	return slices.Compare(numbers(a), numbers(b))
}

// readEntries reads dsm/. A folder without an address or a hash is none.
func readEntries(root string) ([]*Entry, error) {
	files, err := filepath.Glob(filepath.Join(root, "dsm", "*", "*", "pat_hash"))
	if err != nil {
		return nil, err
	}
	var out []*Entry
	for _, f := range files {
		dir := filepath.Dir(f)
		text := func(n string) string {
			b, _ := os.ReadFile(filepath.Join(dir, n))
			return strings.TrimSpace(string(b))
		}
		e := &Entry{Model: filepath.Base(filepath.Dir(dir)), Version: filepath.Base(dir), URL: text("pat_url"), MD5: text("pat_hash")}
		if e.URL == "" || e.MD5 == "" {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dir, "VERSION"))
		e.Inside = insideVersion(string(b))
		out = append(out, e)
	}
	return out, nil
}

// Record is what an address gave when it was last looked into.
type Record struct {
	URL string `json:"url"`
	// MD5 is the file's there. No entry having it means that Synology swapped
	// the file and that a person has to decide.
	MD5 string `json:"md5"`
	// ETag is the one S3 gives the file, worked out where By is "read".
	ETag     string    `json:"etag"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	// By says how MD5 is known: "read" (downloaded), "rss" (Synology's feed
	// lists it) or "date" (the file is older than our download of it).
	By string `json:"by"`
	// Inside is the version of a file no entry has.
	Inside string `json:"inside,omitempty"`
}

// Index is updater/index.jsonl, by address. Only the updater reads it.
type Index map[string]*Record

const indexFile = "updater/index.jsonl"

func readIndex(root string) (Index, error) {
	x := Index{}
	b, err := os.ReadFile(filepath.Join(root, indexFile))
	if errors.Is(err, fs.ErrNotExist) {
		return x, nil
	}
	if err != nil {
		return nil, err
	}
	for sc := bufio.NewScanner(bytes.NewReader(b)); sc.Scan(); {
		r := &Record{}
		if err := json.Unmarshal(sc.Bytes(), r); err != nil {
			return nil, fmt.Errorf("%s: %w", indexFile, err)
		}
		x[r.URL] = r
	}
	return x, nil
}

func (x Index) write(root string) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	var urls []string
	for u := range x {
		urls = append(urls, u)
	}
	slices.Sort(urls)
	for _, u := range urls {
		if err := enc.Encode(x[u]); err != nil {
			return err
		}
	}
	tmp := filepath.Join(root, indexFile+".tmp")
	if err := os.WriteFile(tmp, b.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(root, indexFile))
}

// Git commits and pushes in the checkout at Root, which may be shallow, sparse
// and without the files' contents.
type Git struct {
	Root, Branch string
	unpushed     int
	since        time.Time
}

// pushEvery commits, or pushAfter the first of them, are pushed together.
const (
	pushEvery = 8
	pushAfter = 10 * time.Minute
)

func (g *Git) run(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", g.Root}, args...)...)
	// Let a git that is told to stop finish what it writes.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %s: %w: %.600s", args[0], err, bytes.TrimSpace(out))
	}
	return nil
}

func (g *Git) commit(ctx context.Context, message string, paths ...string) error {
	// The paths stand outside of the sparse checkout.
	if err := g.run(ctx, append([]string{"add", "--sparse", "--"}, paths...)...); err != nil {
		return err
	}
	if err := g.run(ctx, "commit", "-q", "--no-verify", "-m", message); err != nil {
		return err
	}
	if g.unpushed++; g.unpushed == 1 {
		g.since = time.Now()
	}
	if g.unpushed >= pushEvery || time.Since(g.since) > pushAfter {
		return g.push(ctx)
	}
	return nil
}

// push sends the commits. If the branch has moved on, they go on top of it.
func (g *Git) push(ctx context.Context) error {
	if g.unpushed == 0 {
		return nil
	}
	err := retry(ctx, func() error {
		err := g.run(ctx, "push", "-q", "origin", "HEAD:refs/heads/"+g.Branch)
		if err == nil {
			return nil
		}
		if e := g.run(ctx, "fetch", "-q", "--no-tags", "origin", g.Branch); e != nil {
			return errors.Join(err, e)
		}
		if e := g.run(ctx, "rebase", "-q", "FETCH_HEAD"); e != nil {
			g.run(ctx, "rebase", "--abort")
			return errors.Join(err, e)
		}
		return err
	})
	if err != nil {
		return err
	}
	g.unpushed = 0
	// What is pushed need not stay on the disk; without a sparse checkout
	// this does nothing.
	g.run(ctx, "sparse-checkout", "reapply")
	return nil
}
