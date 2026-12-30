// Updater brings Synology's new and swapped PATs into this repository: see
// README.md beside it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type options struct {
	root, branch, platforms string
	model, version          string
	rss, archive            string
	dryRun                  bool
	workers                 int
	limit                   time.Duration
}

func main() {
	var o options
	flag.StringVar(&o.root, "root", ".", "the repository")
	flag.StringVar(&o.branch, "branch", "", "the branch to push to")
	flag.StringVar(&o.platforms, "platforms", "configs/platforms.yml", "arc-configs' platforms.yml")
	flag.StringVar(&o.model, "model", "", "only this model")
	flag.StringVar(&o.version, "version", "", `only this version ("7.4.1" or "7.4.1-90080-1")`)
	flag.StringVar(&o.rss, "rss", "https://update7.synology.com/autoupdate/genRSS.php?include_beta=1", "the RSS feed")
	flag.StringVar(&o.archive, "archive", "https://archive.synology.com/download/Os/DSM", "the archive")
	flag.BoolVar(&o.dryRun, "dry-run", false, "only show what would be done")
	flag.IntVar(&o.workers, "workers", 3, "PATs at a time")
	flag.DurationVar(&o.limit, "limit", 5*time.Hour, "start no PAT after this time")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 16
	r := &run{options: o, client: &http.Client{Transport: t}, start: time.Now()}
	err := r.all(ctx)
	r.summary(err)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

// job is a PAT to download.
type job struct {
	Item
	// old is the entry whose file is another one now, nil for a new version.
	old *Entry
}

type result struct {
	job
	dir    string // what build made, "" if nothing is to be added
	entry  *Entry
	record *Record
	note   string
	err    error
	done   chan struct{} // closed when its files are no longer needed
}

type run struct {
	options
	client  *http.Client
	start   time.Time
	git     *Git
	unpack  *Unpacker
	index   Index
	list    *Listing
	mu      sync.RWMutex // for the next two, which grow while PATs are read
	byModel map[string][]*Entry
	byURL   map[string][]*Entry
	entries int

	jobs []job
	// The summary's parts.
	added, planned, same, open, gone, problems []string
	upToDate, otherNode                        int
	indexChanged                               bool
}

func (r *run) wanted(model, version string) bool {
	return (r.model == "" || strings.EqualFold(r.model, model)) &&
		(r.version == "" || r.version == version || strings.HasPrefix(version, r.version+"-"))
}

func (r *run) all(ctx context.Context) error {
	entries, err := readEntries(r.root)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("dsm/ has no entry: is it in the checkout?")
	}
	r.byModel, r.byURL = map[string][]*Entry{}, map[string][]*Entry{}
	for _, e := range entries {
		r.know(e)
	}
	if r.index, err = readIndex(r.root); err != nil {
		return err
	}
	yml, err := os.ReadFile(r.platforms)
	if err != nil {
		return err
	}
	platforms := platformNames(string(yml))
	if len(platforms) == 0 {
		return fmt.Errorf("%s has no platforms", r.platforms)
	}
	if r.list, err = fetchList(ctx, r.client, r.rss, r.archive, platforms); err != nil {
		return err
	}
	r.problems = append(r.problems, r.list.Failed...)
	r.step("%d entries here, %d at Synology", r.entries, len(r.list.Items))
	r.plan(ctx)
	r.step("addresses checked, %d PATs to read", len(r.jobs))
	if r.dryRun {
		for _, j := range r.jobs {
			r.planned = append(r.planned, j.String())
		}
		return nil
	}
	r.git = &Git{Root: r.root, Branch: r.branch}
	extractor, err := filepath.Abs(filepath.Join(r.root, "extractor"))
	if err != nil {
		return err
	}
	r.unpack = newUnpacker(extractor)
	return r.work(ctx)
}

func (r *run) know(e *Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries++
	r.byModel[e.Model] = append(r.byModel[e.Model], e)
	r.byURL[e.URL] = append(r.byURL[e.URL], e)
}

// with is the model's entry f is true for.
func (r *run) with(model string, f func(*Entry) bool) *Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if i := slices.IndexFunc(r.byModel[model], f); i >= 0 {
		return r.byModel[model][i]
	}
	return nil
}

func (r *run) withMD5(model, md5 string) *Entry {
	return r.with(model, func(e *Entry) bool { return e.MD5 == md5 })
}

func (j job) String() string {
	if j.old != nil {
		return fmt.Sprintf("%s %s: look into the changed file at %s", j.Model, j.old.Version, j.URL)
	}
	return fmt.Sprintf("%s %s: new, %s", j.Model, j.Version, j.URL)
}

// plan decides which PATs have to be downloaded.
func (r *run) plan(ctx context.Context) {
	for _, it := range r.list.Items {
		if !r.wanted(it.Model, it.Version) || r.byURL[it.URL] != nil &&
			r.with(it.Model, func(e *Entry) bool { return e.Version == it.Version }) != nil {
			continue
		}
		// The archive shows some files on the pages of two versions, and a
		// second entry for a file would take the first one's place in data.yml.
		md5 := r.list.MD5[it.URL]
		if x := r.index[it.URL]; x != nil {
			md5 = x.MD5
		}
		if l := r.byURL[it.URL]; l != nil {
			r.same = append(r.same, fmt.Sprintf("%s %s is the file of %s", it.Model, it.Version, l[0].Version))
			continue
		}
		if e := r.withMD5(it.Model, md5); e != nil {
			r.same = append(r.same, fmt.Sprintf("%s %s is the file of %s, at another address", it.Model, it.Version, e.Version))
			continue
		}
		old := r.with(it.Model, func(e *Entry) bool { return e.Version == it.Version })
		if old != nil && r.index[it.URL] != nil {
			r.undecided(r.index[it.URL], old)
			continue
		}
		// Of two new versions with one file the later one, as data.yml has it.
		if i := slices.IndexFunc(r.jobs, func(j job) bool { return j.URL == it.URL }); i >= 0 {
			r.same = append(r.same, fmt.Sprintf("%s %s is the file of %s", it.Model, r.jobs[i].Version, it.Version))
			r.jobs[i] = job{it, old}
			continue
		}
		r.jobs = append(r.jobs, job{it, old})
	}

	var urls []string
	for u, l := range r.byURL {
		if slices.ContainsFunc(l, func(e *Entry) bool { return r.wanted(e.Model, e.Version) }) {
			urls = append(urls, u)
		}
	}
	slices.Sort(urls)
	remotes, errs := make([]Remote, len(urls)), make([]error, len(urls))
	parallel(8, len(urls), func(i int) { remotes[i], errs[i] = head(ctx, r.client, urls[i]) })
	for i, u := range urls {
		r.check(u, remotes[i], errs[i])
	}
}

// check compares what an address says now with the index.
func (r *run) check(u string, now Remote, err error) {
	entries, x, listed := r.byURL[u], r.index[u], r.list.MD5[u]
	// The entry with the file that was there last.
	e := slices.MaxFunc(entries, func(a, b *Entry) int { return strings.Compare(a.Version, b.Version) })
	if x != nil {
		if i := slices.IndexFunc(entries, func(e *Entry) bool { return e.MD5 == x.MD5 }); i >= 0 {
			e = entries[i]
		}
	}
	if err != nil {
		// Withdrawn, or an error: neither says anything about the entry.
		line, s := fmt.Sprintf("%s %s: %v", e.Model, e.Version, err), statusError(0)
		if errors.As(err, &s) && s < 500 {
			r.gone = append(r.gone, line)
		} else {
			r.problems = append(r.problems, line+" ("+u+")")
		}
		return
	}
	known := func() bool {
		if e := r.withMD5(e.Model, listed); e == nil || e.URL != u {
			return false
		}
		r.index[u] = &Record{URL: u, MD5: listed, ETag: now.ETag, Size: now.Size, Modified: now.Modified.UTC(), By: "rss"}
		r.indexChanged = true
		r.upToDate++
		return true
	}
	switch {
	case x == nil:
		if !known() {
			r.jobs = append(r.jobs, job{Item{e.Model, e.Version, u}, e})
		}
	case now.ETag == x.ETag:
		if !slices.ContainsFunc(entries, func(e *Entry) bool { return e.MD5 == x.MD5 }) {
			r.undecided(x, e)
			return
		}
		if listed != "" && listed != x.MD5 {
			r.problems = append(r.problems, fmt.Sprintf("%s %s: the RSS feed lists MD5 %s, the address still gives %s", e.Model, e.Version, listed, x.MD5))
		}
		r.upToDate++
	case !now.Modified.After(x.Modified):
		// A node of the CDN that has not heard of the newest file, or one
		// with the ETag of Synology's server from before S3.
		r.otherNode++
		r.upToDate++
	case listed == x.MD5 && now.Size == x.Size && known():
	default:
		r.jobs = append(r.jobs, job{Item{e.Model, e.Version, u}, e})
	}
}

func (r *run) undecided(x *Record, e *Entry) {
	r.open = append(r.open, fmt.Sprintf("%s %s: %s now gives another file (MD5 %s, DSM %s). %s",
		e.Model, e.Version, x.URL, x.MD5, x.Inside, r.why(e, x.Inside)))
}

// why says why a swapped file gets no entry of its own, "" if it gets one.
func (r *run) why(old *Entry, inside string) string {
	switch {
	case inside == "":
		return "It names no version."
	case inside == old.Inside:
		return "It names the same version as before."
	case r.with(old.Model, func(e *Entry) bool { return e.Version == inside }) != nil:
		return "There already is an entry of that name with another file."
	}
	// The loaders take an address's first entry in data.yml for the file that
	// is there now, and data.yml is sorted by the names' bytes, descending.
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, e := range r.byURL[old.URL] {
		if e.Version > inside {
			return "Its name would stand below " + e.Version + " in data.yml, and the loaders take the first one for the present file."
		}
	}
	return ""
}

// work reads the PATs, some at a time, and commits them one after the other.
func (r *run) work(ctx context.Context) error {
	tmp, err := os.MkdirTemp(r.root, ".updater-")
	if err != nil {
		return err
	}
	if tmp, err = filepath.Abs(tmp); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result)
	left := make([]bool, len(r.jobs))
	go func() {
		defer close(results)
		parallel(r.workers, len(r.jobs), func(i int) {
			if stop.Err() != nil || time.Since(r.start) > r.limit {
				left[i] = true
				return
			}
			dir := filepath.Join(tmp, fmt.Sprint(i))
			defer os.RemoveAll(dir)
			done := make(chan struct{})
			res := r.read(stop, r.jobs[i], dir)
			res.done = done
			results <- res
			<-done
		})
	}()
	var failed error
	for res := range results {
		if failed == nil {
			if failed = r.take(ctx, res); failed != nil {
				cancel()
			}
		}
		close(res.done)
	}
	for i, l := range left {
		if l && failed == nil {
			r.problems = append(r.problems, "left for the next run: "+r.jobs[i].String())
		}
	}
	if failed != nil {
		return failed
	}
	// Also after a stop: what is committed is whole.
	end, cancelEnd := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancelEnd()
	if r.indexChanged {
		if err := r.index.write(r.root); err != nil {
			return err
		}
		if err := r.git.commit(end, "updater: index of the addresses "+stamp(), indexFile); err != nil {
			return err
		}
	}
	return r.git.push(end)
}

// read downloads a PAT and makes the entry's files of it.
func (r *run) read(ctx context.Context, j job, dir string) (res result) {
	res.job = j
	if res.err = os.MkdirAll(filepath.Join(dir, "pat"), 0o755); res.err != nil {
		return
	}
	start := time.Now()
	pat := filepath.Join(dir, "file.pat")
	sums, now, err := download(ctx, r.client, j.URL, pat)
	if err != nil {
		res.err = err
		return
	}
	loaded := time.Since(start)
	res.record = &Record{URL: j.URL, MD5: sums.MD5, ETag: sums.ETag, Size: now.Size, Modified: now.Modified.UTC(), By: "read"}
	if e := r.withMD5(j.Model, sums.MD5); e != nil {
		res.note = "is the file of " + e.Version
		return
	}
	if res.err = r.unpack.unpack(ctx, pat, filepath.Join(dir, "pat")); res.err != nil {
		return
	}
	os.Remove(pat)
	b, err := os.ReadFile(filepath.Join(dir, "pat", "VERSION"))
	if err != nil {
		res.err = err
		return
	}
	inside, name := insideVersion(string(b)), j.Version
	if j.old != nil {
		if r.why(j.old, inside) != "" {
			res.record.Inside = inside
			return
		}
		name = inside
	}
	res.entry = &Entry{j.Model, name, j.URL, sums.MD5, inside}
	res.dir = filepath.Join(dir, "new")
	res.err = build(ctx, filepath.Join(dir, "pat"), res.dir, entryPaths(j.Model, name, sums.MD5), j.URL, sums.MD5, now.Modified)
	res.note = fmt.Sprintf("%d MB, download %.0f s, rest %.0f s", now.Size>>20, loaded.Seconds(), (time.Since(start) - loaded).Seconds())
	return
}

// take moves a result into the repository and commits it. An error of one PAT
// is noted; what is returned stops the run.
func (r *run) take(ctx context.Context, res result) error {
	if res.err != nil {
		if ctx.Err() == nil {
			r.problems = append(r.problems, fmt.Sprintf("%s: %v", res.job, res.err))
			r.step("%s: %v", res.job, res.err)
		}
		return nil
	}
	r.index[res.URL], r.indexChanged = res.record, true
	if res.entry != nil {
		// Two addresses of this run may have had the same file.
		if e := r.withMD5(res.Model, res.record.MD5); e != nil {
			res.entry, res.note = nil, "is the file of "+e.Version
		}
	}
	switch {
	case res.entry == nil && res.note == "":
		r.undecided(res.record, res.old)
		return nil
	case res.entry == nil:
		r.same = append(r.same, fmt.Sprintf("%s %s %s", res.Model, res.Version, res.note))
		return nil
	}
	e := res.entry
	p := entryPaths(e.Model, e.Version, e.MD5)
	paths := []string{indexFile}
	for _, q := range []string{p.DSM, p.Files, p.Modules} {
		from, to := filepath.Join(res.dir, q), filepath.Join(r.root, q)
		if _, err := os.Stat(from); err != nil {
			continue // a PAT without modules
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.RemoveAll(to); err != nil {
			return err
		}
		if err := os.Rename(from, to); err != nil {
			return err
		}
		paths = append(paths, q)
	}
	if err := r.index.write(r.root); err != nil {
		return err
	}
	// A stop must not come between the commit and what is counted of it.
	if err := r.git.commit(context.WithoutCancel(ctx), fmt.Sprintf("%s %s: update %s", e.Model, e.Version, stamp()), paths...); err != nil {
		return err
	}
	r.indexChanged = false
	r.know(e)
	line := fmt.Sprintf("%s %s: new (%s)", e.Model, e.Version, res.note)
	if res.old != nil {
		line = fmt.Sprintf("%s %s: swapped at the address of %s, which stays (%s)", e.Model, e.Version, res.old.Version, res.note)
	}
	r.added = append(r.added, line)
	r.step("%s", line)
	return nil
}

func stamp() string { return time.Now().Format("2006-01-02 15:04:05") }

func (r *run) step(format string, a ...any) {
	fmt.Printf("[%s] %s\n", time.Since(r.start).Round(time.Second), fmt.Sprintf(format, a...))
}

// summary tells the owner what happened, in the log and on the run's page.
func (r *run) summary(err error) {
	var b strings.Builder
	title := "Update Data"
	if r.dryRun {
		title += " (dry run: nothing was changed)"
	}
	fmt.Fprintf(&b, "## %s\n\n", title)
	if err != nil {
		fmt.Fprintf(&b, "**Stopped:** %v\n\n", err)
	}
	fmt.Fprintf(&b, "%d added, %d unchanged, %d open, %d problems, %s.\n", len(r.added), r.upToDate, len(r.open), len(r.problems),
		time.Since(r.start).Round(time.Second))
	if r.otherNode > 0 {
		fmt.Fprintf(&b, "%d addresses answered with an older date and ETag (another node of the CDN): not counted as swapped.\n", r.otherNode)
	}
	for _, p := range []struct {
		title string
		lines []string
	}{
		{"Would be read", r.planned}, {"Added", r.added},
		{"Swapped, please decide", r.open}, {"Problems", r.problems},
		{"Not available at Synology (kept)", r.gone}, {"Already here under another version", r.same},
	} {
		if len(p.lines) > 0 {
			fmt.Fprintf(&b, "\n### %s (%d)\n\n- %s\n", p.title, len(p.lines), strings.Join(p.lines, "\n- "))
		}
	}
	fmt.Print("\n", b.String())
	if name := os.Getenv("GITHUB_STEP_SUMMARY"); name != "" {
		if f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.WriteString(b.String())
			f.Close()
		}
	}
}
