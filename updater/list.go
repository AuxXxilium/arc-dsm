package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// The hosts of a PAT. The archive names the first, the repository the second.
const (
	siteHost = "https://global.synologydownload.com"
	patHost  = "https://global.download.synology.com"
)

// The pages are untrusted: what does not look like this is left out.
var (
	reModel   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+_-]{0,31}$`)
	reVersion = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}-\d{1,7}-\d{1,3}$`)
	reURL     = regexp.MustCompile(`^` + regexp.QuoteMeta(patHost) + `/download/[A-Za-z0-9._%+/-]+\.pat$`)
	reMD5     = regexp.MustCompile(`^[0-9a-f]{32}$`)

	reIndexHref = regexp.MustCompile(`href=["']?/download/Os/[^/]+/(\d+)\.(\d+)(?:\.(\d+))?-(\d+)(?:-(\d+))?(?:-NanoPacked)?["']?`)
	rePatHref   = regexp.MustCompile(`href=["']?(https://[^"']*\.pat|/download/[^"']*\.pat)["']?`)
	reRelease   = regexp.MustCompile(`/release/[^/]+/(\d+)/`)
	rePrefix    = regexp.MustCompile(`^(ds|rs|fs|sa|hd|dva|pas)`)
)

// Item is one PAT Synology lists: Version is its folder's name in dsm/.
type Item struct {
	Model, Version, URL string
}

// Listing is what Synology offers for the supported platforms.
type Listing struct {
	Items []Item
	// MD5 is the RSS feed's mCheckSum by address. It has only the versions
	// DSM updates to at present.
	MD5 map[string]string
	// Failed says what could not be read: those PATs are missing in Items.
	Failed []string
}

// platformNames reads the keys below "platforms:" of arc-configs' platforms.yml.
func platformNames(yml string) map[string]bool {
	out := map[string]bool{}
	in := false
	for _, l := range strings.Split(yml, "\n") {
		l = strings.TrimRight(l, " \r")
		switch {
		case l == "" || strings.HasPrefix(strings.TrimSpace(l), "#"):
		case l[0] != ' ':
			in = l == "platforms:"
		case in && len(l) > 2 && l[:2] == "  " && l[2] != ' ':
			name, _, _ := strings.Cut(l[2:], ":")
			out[strings.ToLower(strings.Trim(name, `"'`))] = true
		}
	}
	return out
}

// fetchList reads the RSS feed (which models belong to a supported platform)
// and the archive's pages from DSM 7.2 on.
func fetchList(ctx context.Context, c *http.Client, rssURL, archiveURL string, platforms map[string]bool) (*Listing, error) {
	l := &Listing{MD5: map[string]string{}}
	text, err := getText(ctx, c, rssURL)
	if err != nil {
		return nil, fmt.Errorf("RSS feed: %w", err)
	}
	var rss struct {
		Items []struct {
			Major  string `xml:"ReqMajorVer"`
			Minor  string `xml:"ReqMinorVer"`
			Models []struct {
				Unique string `xml:"mUnique"`
				Link   string `xml:"mLink"`
				MD5    string `xml:"mCheckSum"`
			} `xml:"model"`
		} `xml:"channel>item"`
	}
	if err := xml.Unmarshal([]byte(text), &rss); err != nil {
		return nil, fmt.Errorf("RSS feed: %w", err)
	}
	models := map[string]bool{}
	var enterprise []Item
	for _, it := range rss.Items {
		for _, m := range it.Models {
			link := patAddress(strings.TrimSpace(m.Link))
			if sum := strings.ToLower(strings.TrimSpace(m.MD5)); reMD5.MatchString(sum) {
				if old, ok := l.MD5[link]; ok && old != sum {
					sum = "" // two answers are none
				}
				l.MD5[link] = sum
			}
			p := strings.SplitN(strings.TrimSpace(m.Unique), "_", 3)
			if len(p) < 3 || p[0] != "synology" || !platforms[strings.ToLower(p[1])] {
				continue
			}
			models[strings.ToLower(p[2])] = true
			// DSM Enterprise counts versions of its own; the folder is
			// named after the DSM it stands on.
			if strings.Contains(strings.ToLower(link), "/download/dsm_enterprise/") && it.Major != "" && it.Minor != "" {
				if b := reRelease.FindStringSubmatch(link); b != nil {
					enterprise = append(enterprise, Item{patModel(link), it.Major + "." + it.Minor + ".0-" + b[1] + "-0", link})
				}
			}
		}
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("the RSS feed has no supported model")
	}

	index, err := getText(ctx, c, archiveURL)
	if err != nil {
		return nil, fmt.Errorf("archive: %w", err)
	}
	pages := archivePages(index)
	if len(pages) == 0 {
		return nil, fmt.Errorf("the archive lists no DSM version")
	}
	texts, errs := make([]string, len(pages)), make([]error, len(pages))
	parallel(4, len(pages), func(i int) { texts[i], errs[i] = getText(ctx, c, archiveURL+"/"+pages[i].path) })

	found := map[[2]string]int{}
	add := func(it Item) {
		if !reModel.MatchString(it.Model) || !reVersion.MatchString(it.Version) || !reURL.MatchString(it.URL) {
			l.Failed = append(l.Failed, fmt.Sprintf("odd entry %q", []string{it.Model, it.Version, it.URL}))
			return
		}
		k := [2]string{it.Model, it.Version}
		if i, ok := found[k]; ok {
			l.Items[i] = it
			return
		}
		found[k] = len(l.Items)
		l.Items = append(l.Items, it)
	}
	for i, p := range pages {
		if errs[i] != nil {
			l.Failed = append(l.Failed, fmt.Sprintf("page %s: %v", p.path, errs[i]))
			continue
		}
		for _, m := range rePatHref.FindAllStringSubmatch(texts[i], -1) {
			link := m[1]
			if strings.HasPrefix(link, "/") {
				link = siteHost + link
			}
			if !strings.Contains(strings.ToLower(link), "/download/dsm/release/") {
				continue
			}
			// The feed names many models without their prefix.
			model := patModel(link)
			key := strings.ToLower(model)
			if model == "" || !models[key] && !models[rePrefix.ReplaceAllString(key, "")] {
				continue
			}
			add(Item{model, p.version, patAddress(link)})
		}
	}
	for _, it := range enterprise {
		add(it)
	}
	return l, nil
}

func patAddress(link string) string { return strings.Replace(link, siteHost, patHost, 1) }

// patModel is the model in .../DSM_DS1019%2B_90080.pat, "" if it has none.
func patModel(link string) string {
	name, err := url.PathUnescape(link[strings.LastIndex(link, "/")+1:])
	if err != nil {
		return ""
	}
	p := strings.Split(strings.TrimSuffix(name, ".pat"), "_")
	if len(p) < 3 {
		return ""
	}
	m := strings.Join(p[1:len(p)-1], "_")
	if strings.HasPrefix(strings.ToLower(m), "enterprise_") {
		m = m[len("enterprise_"):]
	}
	return m
}

type page struct {
	path, version string
	key           [5]int
}

// archivePages are the version pages in the archive's index, oldest first.
func archivePages(index string) []page {
	var out []page
	seen := map[[5]int]bool{}
	for _, m := range reIndexHref.FindAllStringSubmatch(index, -1) {
		var k [5]int
		for i := range k {
			k[i], _ = strconv.Atoi(m[i+1])
		}
		if k[0] < 7 || k[0] == 7 && k[1] < 2 || seen[k] {
			continue
		}
		seen[k] = true
		p := fmt.Sprintf("%d.%d", k[0], k[1])
		if k[2] != 0 {
			p += fmt.Sprintf(".%d", k[2])
		}
		p += fmt.Sprintf("-%d", k[3])
		if k[4] != 0 {
			p += fmt.Sprintf("-%d", k[4])
		}
		out = append(out, page{p, fmt.Sprintf("%d.%d.%d-%d-%d", k[0], k[1], k[2], k[3], k[4]), k})
	}
	slices.SortFunc(out, func(a, b page) int {
		return cmp.Or(cmp.Compare(a.key[0], b.key[0]), cmp.Compare(a.key[1], b.key[1]),
			cmp.Compare(a.key[2], b.key[2]), cmp.Compare(a.key[3], b.key[3]), cmp.Compare(a.key[4], b.key[4]))
	})
	return out
}

func getText(ctx context.Context, c *http.Client, u string) (string, error) {
	var text string
	err := retry(ctx, func() error {
		ctx, cancel := pageTimeout(ctx)
		defer cancel()
		resp, err := request(ctx, c, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return statusError(resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		text = string(b)
		return err
	})
	return text, err
}

// parallel runs f(0) to f(n-1), at most limit at a time.
func parallel(limit, n int, f func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			f(i)
		})
	}
	wg.Wait()
}
