package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// bootFiles are kept in dsm/ and files/ as they are in the PAT.
var bootFiles = []string{"zImage", "rd.gz", "VERSION", "GRUB_VER", "grub_cksum.syno"}

// maxMember is more than one file of a PAT has.
const maxMember = 1 << 30

// Unpacker takes the wanted files out of a PAT.
type Unpacker struct {
	// Extractor is the folder of syno_extract_system_patch and its libraries.
	Extractor string
	// Sandbox is the command line it runs behind.
	Sandbox []string
}

// newUnpacker keeps Synology's extractor from the network, from root's other
// rights and from the environment where the system allows that. It needs
// CHOWN, or stops.
func newUnpacker(extractor string) *Unpacker {
	u := &Unpacker{Extractor: extractor}
	box := []string{"unshare", "-n", "--", "setpriv", "--no-new-privs", "--inh-caps=-all",
		"--bounding-set=-all,+chown,+fowner,+dac_override", "--"}
	if exec.Command(box[0], append(box[1:], "true")...).Run() == nil {
		u.Sandbox = box
	}
	return u
}

// unpack writes at least the boot files of the PAT to dir.
func (u *Unpacker) unpack(ctx context.Context, pat, dir string) error {
	f, err := os.Open(pat)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 512)
	if _, err := io.ReadFull(f, head); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var r io.Reader = f
	switch {
	case head[1] == 0xAD: // encrypted
		return u.extract(ctx, pat, dir)
	case head[0] == 0x1F && head[1] == 0x8B:
		if r, err = gzip.NewReader(f); err != nil {
			return err
		}
	case string(head[257:262]) == "ustar":
	default:
		return fmt.Errorf("unknown kind of PAT (%x)", head[:4])
	}
	for tr := tar.NewReader(r); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if h.Typeflag != tar.TypeReg || !slices.Contains(bootFiles, name) {
			continue
		}
		if h.Size > maxMember {
			return fmt.Errorf("%s has %d bytes", name, h.Size)
		}
		if err := writeFile(filepath.Join(dir, name), tr, h.FileInfo().Mode()); err != nil {
			return err
		}
	}
}

func (u *Unpacker) extract(ctx context.Context, pat, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	args := append(slices.Clone(u.Sandbox), "prlimit", fmt.Sprintf("--fsize=%d", maxMember), "--cpu=300", "--",
		filepath.Join(u.Extractor, "syno_extract_system_patch"), pat, dir)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LD_LIBRARY_PATH=" + u.Extractor}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("extractor: %w: %.300s", err, out)
	}
	return nil
}

func writeFile(name string, r io.Reader, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode.Perm()&^0o022|0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}

var reVersionLine = regexp.MustCompile(`(?m)^(\w+)="([^"]*)"`)

// insideVersion is the version a VERSION file names, written as the folders
// in dsm/ are: "7.4.1-90080-1". "" if it is none.
func insideVersion(text string) string {
	v := map[string]string{}
	for _, m := range reVersionLine.FindAllStringSubmatch(text, -1) {
		v[m[1]] = m[2]
	}
	p := v["productversion"]
	if strings.Count(p, ".") == 1 {
		p += ".0"
	}
	if p += "-" + v["buildnumber"] + "-" + v["smallfixnumber"]; reVersion.MatchString(p) {
		return p
	}
	return ""
}

// Paths are an entry's places in the repository.
type Paths struct{ DSM, Files string }

func entryPaths(model, version, md5 string) Paths {
	product, _, _ := strings.Cut(version, "-")
	return Paths{path.Join("dsm", model, version), path.Join("files", model, product, md5+".tar")}
}

// build makes the entry's files below out from an unpacked PAT. The tar has
// the PAT's date and a fixed order: the same PAT gives the same bytes.
func build(src, out string, p Paths, url, md5 string, date time.Time) error {
	date = date.UTC().Truncate(time.Second)
	members := map[string]*member{}
	put := func(name string, mode int64, b []byte) {
		members[name] = &member{tar.Header{Typeflag: tar.TypeReg, Mode: mode, ModTime: date}, b}
	}
	for _, n := range bootFiles {
		st, err := os.Lstat(filepath.Join(src, n))
		if errors.Is(err, fs.ErrNotExist) && (n == "GRUB_VER" || n == "grub_cksum.syno") {
			continue
		}
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > maxMember {
			return fmt.Errorf("%s is no usable file", n)
		}
		b, err := os.ReadFile(filepath.Join(src, n))
		if err != nil {
			return err
		}
		put(n, int64(st.Mode().Perm()&^0o022|0o600), b)
	}
	sum := func(n string) []byte {
		s := sha256.Sum256(members[n].data)
		return []byte(hex.EncodeToString(s[:]) + "\n")
	}
	put("zImage_hash", 0o644, sum("zImage"))
	put("ramdisk_hash", 0o644, sum("rd.gz"))
	put("pat_hash", 0o644, []byte(md5+"\n"))
	put("pat_url", 0o644, []byte(url+"\n"))

	dsm := filepath.Join(out, p.DSM)
	if err := os.MkdirAll(dsm, 0o755); err != nil {
		return err
	}
	for n, m := range members {
		if err := writeFile(filepath.Join(dsm, n), bytes.NewReader(m.data), fs.FileMode(m.head.Mode)); err != nil {
			return err
		}
	}
	return writeTar(filepath.Join(out, p.Files), members, date)
}

type member struct {
	head tar.Header
	data []byte
}

// writeTar writes what "tar -cf name ." gives as root, but sorted.
func writeTar(name string, members map[string]*member, date time.Time) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)
	tw := tar.NewWriter(w)
	add := func(n string, m *member) error {
		h := m.head
		h.Name, h.Size, h.Format, h.Uname, h.Gname = "./"+n, int64(len(m.data)), tar.FormatGNU, "root", "root"
		if err := tw.WriteHeader(&h); err != nil {
			return err
		}
		_, err := tw.Write(m.data)
		return err
	}
	if err := add("", &member{head: tar.Header{Typeflag: tar.TypeDir, Mode: 0o755, ModTime: date}}); err != nil {
		return err
	}
	for _, n := range slices.Sorted(maps.Keys(members)) {
		if err := add(n, members[n]); err != nil {
			return err
		}
	}
	if err := errors.Join(tw.Close(), w.Flush()); err != nil {
		return err
	}
	// GNU tar fills its last block of 20 records.
	size, err := f.Seek(0, io.SeekEnd)
	if err == nil {
		err = f.Truncate((size + 10239) / 10240 * 10240)
	}
	return errors.Join(err, f.Close())
}
