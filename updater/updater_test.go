package main

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// site is Synology's archive, feed and CDN.
type site struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string]*served // by the path of the address
	pages map[string]string  // "7.4.1-90080": the addresses' paths, by line
	feed  map[string]string  // MD5 by path
	gets  int                // range requests answered
}

type served struct {
	data     []byte
	etag     string // S3's if ""
	modified time.Time
	status   int
	html     bool
	cut      int // so many answers break off
}

func newSite(t *testing.T) *site {
	s := &site{files: map[string]*served{}, pages: map[string]string{}, feed: map[string]string{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *site) ServeHTTP(w http.ResponseWriter, q *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch p := q.URL.Path; {
	case p == "/rss":
		fmt.Fprint(w, `<rss><channel><item><ReqMajorVer>7</ReqMajorVer><ReqMinorVer>4</ReqMinorVer>`+
			`<model><mUnique>synology_geminilake_720+</mUnique></model><model><mUnique>synology_armada_ds120j</mUnique></model>`)
		for u, m := range s.feed {
			fmt.Fprintf(w, "<model><mUnique>synology_geminilake_720+</mUnique><mLink>%s%s</mLink><mCheckSum>%s</mCheckSum></model>", siteHost, u, m)
		}
		fmt.Fprint(w, `</item></channel></rss>`)
	case p == "/os":
		for v := range s.pages {
			fmt.Fprintf(w, `<a href="/download/Os/DSM/%s">x</a>`, v)
		}
		fmt.Fprint(w, `<a href="/download/Os/DSM/6.2-1">x</a>`)
	case strings.HasPrefix(p, "/os/"):
		for _, l := range strings.Fields(s.pages[p[4:]]) {
			fmt.Fprintf(w, `<a href="%s%s">x</a>`, siteHost, l)
		}
	default:
		f := s.files[q.URL.EscapedPath()]
		if f == nil {
			w.WriteHeader(404)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		if f.html {
			w.Header().Set("Content-Type", "text/html")
			w.Write(make([]byte, 2<<20))
			return
		}
		etag := f.etag
		if etag == "" {
			etag = s3ETag(f.data)
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		if q.Method == http.MethodGet {
			s.gets++
			if f.cut > 0 {
				f.cut--
				w.Header().Set("Last-Modified", f.modified.UTC().Format(http.TimeFormat))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(f.data)-1, len(f.data)))
				w.Header().Set("Content-Length", fmt.Sprint(len(f.data)))
				w.WriteHeader(206)
				w.Write(f.data[:len(f.data)/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}
		http.ServeContent(w, q, "", f.modified, bytes.NewReader(f.data))
	}
}

func s3ETag(b []byte) string {
	f, _ := os.CreateTemp("", "etag")
	defer os.Remove(f.Name())
	f.Write(b)
	f.Close()
	s, _ := sumFile(f.Name())
	return s.ETag
}

func md5Of(b []byte) string {
	f, _ := os.CreateTemp("", "md5")
	defer os.Remove(f.Name())
	f.Write(b)
	f.Close()
	s, _ := sumFile(f.Name())
	return s.MD5
}

func tarOf(files ...string) []byte {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for i := 0; i < len(files); i += 2 {
		w.WriteHeader(&tar.Header{Name: files[i], Size: int64(len(files[i+1])), Mode: 0o644, Typeflag: tar.TypeReg, ModTime: time.Unix(1e9, 0)})
		io.WriteString(w, files[i+1])
	}
	w.Close()
	return b.Bytes()
}

func xz(t *testing.T, b []byte, format string) string {
	c := exec.Command("xz", "-c", "-F", format)
	c.Stdin = bytes.NewReader(b)
	out, err := c.Output()
	if err != nil {
		t.Skip("no xz: ", err)
	}
	return string(out)
}

// patOf is an unencrypted PAT of DSM 7.4.1-90080 with this smallfixnumber.
func patOf(t *testing.T, fix int, extra string) []byte {
	version := fmt.Sprintf("majorversion=\"7\"\nproductversion=\"7.4.1\"\nbuildnumber=\"90080\"\nsmallfixnumber=\"%d\"\n", fix)
	rd := xz(t, tarOf("usr/lib/modules/a.ko", "ramdisk", "usr/lib/modules/b.ko", "ramdisk", "etc/x", "x"), "lzma") + "signature"
	hda := xz(t, tarOf("./usr/lib/modules/b.ko", "system", "bin/sh", "sh"), "xz")
	return tarOf("VERSION", version, "zImage", "kernel"+extra, "rd.gz", rd, "GRUB_VER", "g", "grub_cksum.syno", "c",
		"hda1.tgz", hda, "../../evil", "e", "packages/zImage", "no", "fill", strings.Repeat("x", 2<<20))
}

const u0 = "/download/DSM/release/7.4.1/90080/DSM_DS720%2B_90080.pat"

var day = time.Date(2026, 7, 23, 0, 0, 0, 0, time.UTC)

// setup makes an origin with one entry, DS720+ 7.4.1-90080-0, a checkout of
// it and the site with the same file.
func setup(t *testing.T) (s *site, origin string, clone func() string) {
	retryWait = time.Millisecond
	s = newSite(t)
	s.files[u0] = &served{data: patOf(t, 0, ""), modified: day}
	s.pages["7.4.1-90080"] = u0 + " /download/DSM/release/7.4.1/90080/DSM_DS120j_90080.pat"
	base := t.TempDir()
	origin = filepath.Join(base, "origin")
	seed := filepath.Join(base, "seed")
	for k, v := range map[string]string{"AUTHOR_NAME": "t", "AUTHOR_EMAIL": "t@t", "COMMITTER_NAME": "t", "COMMITTER_EMAIL": "t@t"} {
		t.Setenv("GIT_"+k, v)
	}
	git(t, base, "init", "-q", "--bare", "-b", "new", origin)
	git(t, origin, "config", "uploadpack.allowFilter", "true")
	git(t, base, "clone", "-q", origin, seed)
	write(t, seed, "dsm/DS720+/7.4.1-90080-0/pat_url", patHost+u0+"\n")
	write(t, seed, "dsm/DS720+/7.4.1-90080-0/pat_hash", md5Of(s.files[u0].data)+"\n")
	write(t, seed, "dsm/DS720+/7.4.1-90080-0/VERSION", "productversion=\"7.4.1\"\nbuildnumber=\"90080\"\nsmallfixnumber=\"0\"\n")
	write(t, seed, "dsm/DS720+/7.4.1-90080-0/zImage", "kernel")
	write(t, seed, "files/big", "big")
	write(t, seed, "updater/README.md", "x")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-qm", "start")
	git(t, seed, "push", "-q", "origin", "HEAD:new")
	return s, origin, func() string {
		d := filepath.Join(t.TempDir(), "c")
		git(t, base, "clone", "-q", "--depth=1", "--filter=blob:none", "--no-checkout", "file://"+origin, d)
		git(t, d, "sparse-checkout", "set", "--no-cone", "/updater/", "/dsm/*/*/pat_*", "/dsm/*/*/VERSION")
		git(t, d, "checkout", "-q", "new")
		write(t, d, "platforms.yml", "x:\n  no: 1\nplatforms:\n  geminilake:\n    dt: true\n")
		return d
	}
}

func git(t *testing.T, dir string, a ...string) string {
	t.Helper()
	c := exec.Command("git", a...)
	c.Dir = dir
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", a, err, b)
	}
	return strings.TrimSpace(string(b))
}

func write(t *testing.T, root, name, text string) {
	t.Helper()
	p := filepath.Join(root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cdn sends the requests for the CDN to the site.
type cdn string

func (c cdn) RoundTrip(q *http.Request) (*http.Response, error) {
	if "https://"+q.URL.Host == patHost {
		q = q.Clone(q.Context())
		q.URL.Scheme, q.URL.Host = "http", strings.TrimPrefix(string(c), "http://")
	}
	return http.DefaultTransport.RoundTrip(q)
}

func start(t *testing.T, ctx context.Context, s *site, dir string, change func(*options)) (*run, error) {
	o := options{root: dir, branch: "new", platforms: filepath.Join(dir, "platforms.yml"), rss: s.URL + "/rss", archive: s.URL + "/os",
		workers: 3, limit: time.Hour}
	if change != nil {
		change(&o)
	}
	r := &run{options: o, client: &http.Client{Transport: cdn(s.URL)}, start: time.Now()}
	err := r.all(ctx)
	r.summary(err)
	return r, err
}

func must(t *testing.T, s *site, dir string) *run {
	t.Helper()
	r, err := start(t, t.Context(), s, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func counts(t *testing.T, r *run, added, open, problems, gone int) {
	t.Helper()
	if len(r.added) != added || len(r.open) != open || len(r.problems) != problems || len(r.gone) != gone {
		t.Fatalf("added %q\nopen %q\nproblems %q\ngone %q", r.added, r.open, r.problems, r.gone)
	}
}

func show(t *testing.T, origin, name string) string { return git(t, origin, "show", "new:"+name) }

func TestNewVersion(t *testing.T) {
	s, origin, clone := setup(t)
	u1 := "/download/DSM/release/7.4.1/90080-1/DSM_DS720%2B_90080.pat"
	s.files[u1] = &served{data: patOf(t, 1, "1"), modified: day.AddDate(0, 1, 0)}
	s.pages["7.4.1-90080-1"] = u1
	before := git(t, origin, "rev-parse", "new:dsm/DS720+/7.4.1-90080-0")

	dry := clone()
	r, err := start(t, t.Context(), s, dry, func(o *options) { o.dryRun = true })
	if err != nil || len(r.planned) != 2 || s.gets != 0 || git(t, dry, "status", "--porcelain") != "?? platforms.yml" {
		t.Fatal(err, r.planned, s.gets)
	}
	r, _ = start(t, t.Context(), s, dry, func(o *options) { o.dryRun = true; o.model = "ds720+"; o.version = "7.4.0" })
	if len(r.planned) != 0 {
		t.Fatal(r.planned)
	}

	counts(t, must(t, s, clone()), 1, 0, 0, 0)
	sum := md5Of(s.files[u1].data)
	d := "dsm/DS720+/7.4.1-90080-1/"
	for n, want := range map[string]string{"zImage": "kernel1", "pat_hash": sum, "pat_url": patHost + u1, "GRUB_VER": "g"} {
		if got := show(t, origin, d+n); got != want {
			t.Errorf("%s: %q", n, got)
		}
	}
	if n := git(t, origin, "ls-tree", "-r", "--name-only", "new"); strings.Contains(n, "evil") || strings.Contains(n, "platforms") ||
		!strings.Contains(n, "files/big") {
		t.Error(n)
	}
	if git(t, origin, "rev-parse", "new:dsm/DS720+/7.4.1-90080-0") != before {
		t.Error("the old entry changed")
	}
	mods := map[string]string{}
	tr := tar.NewReader(strings.NewReader(git(t, origin, "cat-file", "blob", "new:modules/DS720+/7.4.1/"+sum+".tar") + "\x00"))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		mods[h.Name] = string(b)
	}
	if mods["./a.ko"] != "ramdisk" || mods["./b.ko"] != "system" || mods["./.module_pat_hash"] != sum+"\n" || len(mods) != 4 {
		t.Errorf("modules %q", mods)
	}

	// A second run has nothing to do.
	head, gets := git(t, origin, "rev-parse", "new"), s.gets
	r = must(t, s, clone())
	counts(t, r, 0, 0, 0, 0)
	if git(t, origin, "rev-parse", "new") != head || s.gets != gets || r.upToDate != 2 {
		t.Error("the second run did something")
	}
}

func TestSwap(t *testing.T) {
	s, origin, clone := setup(t)
	counts(t, must(t, s, clone()), 0, 0, 0, 0) // fills the index
	old := *s.files[u0]
	oldTree := git(t, origin, "rev-parse", "new:dsm/DS720+/7.4.1-90080-0")

	// Another smallfixnumber: an entry of its own.
	s.files[u0] = &served{data: patOf(t, 1, "1"), modified: day.AddDate(0, 3, 0)}
	r := must(t, s, clone())
	counts(t, r, 1, 0, 0, 0)
	if show(t, origin, "dsm/DS720+/7.4.1-90080-1/pat_hash") != md5Of(s.files[u0].data) ||
		git(t, origin, "rev-parse", "new:dsm/DS720+/7.4.1-90080-0") != oldTree {
		t.Fatal("wrong entries")
	}
	head, gets := git(t, origin, "rev-parse", "new"), s.gets
	counts(t, must(t, s, clone()), 0, 0, 0, 0)

	// A node that still has the older file.
	now := s.files[u0]
	s.files[u0] = &old
	r = must(t, s, clone())
	counts(t, r, 0, 0, 0, 0)
	if r.otherNode != 1 || git(t, origin, "rev-parse", "new") != head || s.gets != gets {
		t.Fatal("the older node counted")
	}

	// The same version, another file: nothing is added, and it is read once.
	now = &served{data: patOf(t, 1, "again"), modified: day.AddDate(0, 4, 0)}
	s.files[u0] = now
	tree := git(t, origin, "rev-parse", "new:dsm")
	counts(t, must(t, s, clone()), 0, 1, 0, 0)
	gets = s.gets
	counts(t, must(t, s, clone()), 0, 1, 0, 0)
	if git(t, origin, "rev-parse", "new:dsm") != tree || s.gets != gets {
		t.Fatal("a file of the same version was added or read twice")
	}

	// The same file uploaded anew: only the index.
	s.files[u0] = &served{data: now.data, modified: day.AddDate(0, 5, 0), etag: "0123-45"}
	counts(t, must(t, s, clone()), 0, 1, 0, 0)
	if git(t, origin, "rev-parse", "new:dsm") != tree {
		t.Fatal("changed")
	}
}

// data.yml puts -10 below -2: the loaders would take the older file for the
// present one, so there is no entry without the owner.
func TestSwapSorting(t *testing.T) {
	s, _, clone := setup(t)
	for i, fix := range []int{2, 10} {
		s.files[u0] = &served{data: patOf(t, fix, "x"), modified: day.AddDate(0, i, 0)}
		counts(t, must(t, s, clone()), 1-i, i, 0, 0)
	}
}

func TestBadAnswers(t *testing.T) {
	s, origin, clone := setup(t)
	must(t, s, clone())
	head := git(t, origin, "rev-parse", "new")
	good := s.files[u0]
	for _, c := range []struct {
		f              *served
		problems, gone int
	}{
		{&served{status: 404}, 0, 1}, {&served{status: 403}, 0, 1}, {&served{status: 503}, 1, 0}, {&served{html: true}, 1, 0},
		{&served{data: good.data, etag: "ffffffffffffffffffffffffffffffff-1", modified: day.AddDate(0, 1, 0)}, 1, 0}, // damaged
		{&served{data: good.data[:100], modified: day.AddDate(0, 1, 0)}, 1, 0},
		{&served{data: bytes.Repeat([]byte("junk"), 1<<20), modified: day.AddDate(0, 1, 0)}, 1, 0},
	} {
		s.files[u0] = c.f
		counts(t, must(t, s, clone()), 0, 0, c.problems, c.gone)
		if git(t, origin, "rev-parse", "new") != head {
			t.Fatalf("%+v changed something", c)
		}
	}
	// A download that is cut off twice goes on.
	s.files[u0] = &served{data: patOf(t, 1, "1"), modified: day.AddDate(0, 1, 0), cut: 2}
	counts(t, must(t, s, clone()), 1, 0, 0, 0)
	if show(t, origin, "dsm/DS720+/7.4.1-90080-1/pat_hash") != md5Of(s.files[u0].data) {
		t.Fatal("damaged")
	}
	// Without the feed or the archive nothing is done.
	s.pages = map[string]string{}
	if _, err := start(t, t.Context(), s, clone(), nil); err == nil {
		t.Fatal("no pages, no error")
	}
}

func TestInterrupted(t *testing.T) {
	s, origin, clone := setup(t)
	for i := 1; i <= 9; i++ {
		u := fmt.Sprintf("/download/DSM/release/7.4.1/90080-%d/DSM_DS720%%2B_90080.pat", i)
		s.files[u] = &served{data: patOf(t, i, fmt.Sprint(i)), modified: day}
		s.pages[fmt.Sprintf("7.4.1-90080-%d", i)] = u
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			s.mu.Lock()
			n := s.gets
			s.mu.Unlock()
			if n >= 4 {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	d := clone()
	// Somebody else pushes meanwhile.
	o := clone()
	write(t, o, "updater/other", "x")
	git(t, o, "add", "--sparse", "updater/other")
	git(t, o, "commit", "-qm", "other")
	git(t, o, "push", "-q", "origin", "HEAD:new")
	r, err := start(t, ctx, s, d, func(o *options) { o.workers = 1 })
	if err != nil {
		t.Fatal(err)
	}
	first := len(r.added)
	if first == 0 || first >= 9 {
		t.Fatalf("%d added before the stop", first)
	}
	show(t, origin, "updater/other")
	if n := len(must(t, s, clone()).added); n != 9-first {
		t.Fatalf("%d, then %d", first, n)
	}
	// The time limit starts nothing.
	s.files[u0] = &served{data: patOf(t, 11, "11"), modified: day.AddDate(1, 0, 0)}
	r, err = start(t, t.Context(), s, clone(), func(o *options) { o.limit = 0 })
	if err != nil {
		t.Fatal(err)
	}
	counts(t, r, 0, 0, 1, 0)
}

func TestReproducible(t *testing.T) {
	src := t.TempDir()
	u := &Unpacker{}
	pat := filepath.Join(src, "x.pat")
	os.WriteFile(pat, patOf(t, 0, ""), 0o644)
	if err := u.unpack(t.Context(), pat, src); err != nil {
		t.Fatal(err)
	}
	p := entryPaths("M", "7.4.1-90080-0", "abc")
	var got [2]string
	for i := range got {
		out := t.TempDir()
		if err := build(t.Context(), src, out, p, "u", "abc", day); err != nil {
			t.Fatal(err)
		}
		a, _ := os.ReadFile(filepath.Join(out, p.Files))
		b, _ := os.ReadFile(filepath.Join(out, p.Modules))
		if len(a)%10240 != 0 || len(b)%10240 != 0 || len(b) == 0 {
			t.Error(len(a), len(b))
		}
		got[i] = string(a) + string(b)
	}
	if got[0] != got[1] {
		t.Error("two runs differ")
	}
}

func TestCpio(t *testing.T) {
	cmd := exec.Command("cpio", "-o", "-H", "newc", "--quiet")
	cmd.Dir = t.TempDir()
	write(t, cmd.Dir, "usr/lib/modules/x.ko", "12345")
	write(t, cmd.Dir, "usr/lib/modules/empty", "")
	os.Symlink("x.ko", filepath.Join(cmd.Dir, "usr/lib/modules/l.ko"))
	cmd.Stdin = strings.NewReader("usr/lib/modules\nusr/lib/modules/x.ko\nusr/lib/modules/empty\nusr/lib/modules/l.ko\n")
	b, err := cmd.Output()
	if err != nil {
		t.Skip("no cpio: ", err)
	}
	f := filepath.Join(cmd.Dir, "rd.gz")
	os.WriteFile(f, []byte(xz(t, b, "lzma")+"junk"), 0o644)
	mods := map[string]*member{}
	if err := readModules(t.Context(), f, mods); err != nil {
		t.Fatal(err)
	}
	if len(mods) != 3 || string(mods["x.ko"].data) != "12345" || mods["l.ko"].head.Linkname != "x.ko" {
		t.Errorf("%v", mods)
	}
	os.WriteFile(f, []byte(xz(t, b[:len(b)/2], "lzma")), 0o644)
	if readModules(t.Context(), f, mods) == nil {
		t.Error("a cut archive passed")
	}
}
