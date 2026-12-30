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
	"strconv"
	"strings"
	"time"
)

// bootFiles are kept in dsm/ and files/ as they are in the PAT.
var bootFiles = []string{"zImage", "rd.gz", "VERSION", "GRUB_VER", "grub_cksum.syno"}

const (
	maxMember  = 1 << 30 // one file of a PAT
	maxTree    = 8 << 30 // rd.gz or hda1.tgz unpacked
	maxModules = 1 << 30 // the module files
)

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

// unpack writes the boot files and hda1.tgz of the PAT to dir.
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
		if h.Typeflag != tar.TypeReg || name != "hda1.tgz" && !slices.Contains(bootFiles, name) {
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
type Paths struct{ DSM, Files, Modules string }

func entryPaths(model, version, md5 string) Paths {
	product, _, _ := strings.Cut(version, "-")
	return Paths{path.Join("dsm", model, version), path.Join("files", model, product, md5+".tar"),
		path.Join("modules", model, product, md5+".tar")}
}

// build makes the entry's files below out from an unpacked PAT. The tars have
// the PAT's date and a fixed order: the same PAT gives the same bytes.
func build(ctx context.Context, src, out string, p Paths, url, md5 string, date time.Time) error {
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
	if err := writeTar(filepath.Join(out, p.Files), members, date); err != nil {
		return err
	}

	// The modules of the ramdisk, and over them those of the system.
	mods := map[string]*member{}
	for _, n := range []string{"rd.gz", "hda1.tgz"} {
		if _, err := os.Lstat(filepath.Join(src, n)); err != nil {
			continue
		}
		if err := readModules(ctx, filepath.Join(src, n), mods); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	if len(mods) == 0 {
		return nil
	}
	mods[".module_pat_hash"] = &member{tar.Header{Typeflag: tar.TypeReg, Mode: 0o644, ModTime: date}, []byte(md5 + "\n")}
	return writeTar(filepath.Join(out, p.Modules), mods, date)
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
		if h.Typeflag == tar.TypeDir && n != "" {
			h.Name += "/"
		}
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

const modulesDir = "usr/lib/modules"

// readModules adds usr/lib/modules of an xz or lzma packed cpio or tar to mods.
func readModules(ctx context.Context, file string, mods map[string]*member) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "xz", "-dcq", "-T0", "--memlimit-decompress=2GiB", "--", file)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var total int64
	err = walk(bufio.NewReaderSize(io.LimitReader(pipe, maxTree), 1<<20), func(h *tar.Header, r io.Reader) error {
		name := path.Clean("/" + h.Name)[1:]
		rel, ok := strings.CutPrefix(name, modulesDir+"/")
		if !ok {
			if name == modulesDir && h.Typeflag != tar.TypeDir {
				return fmt.Errorf("%s is no folder", name)
			}
			return nil
		}
		m := &member{head: tar.Header{Typeflag: h.Typeflag, Mode: h.Mode & 0o7777, ModTime: h.ModTime.Truncate(time.Second)}}
		switch h.Typeflag {
		case tar.TypeDir:
		case tar.TypeSymlink:
			m.head.Linkname = h.Linkname
		case tar.TypeReg:
			if total += h.Size; total > maxModules {
				return fmt.Errorf("too many module files")
			}
			m.data = make([]byte, h.Size)
			if _, err := io.ReadFull(r, m.data); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s is of kind %q", name, h.Typeflag)
		}
		mods[rel] = m
		return nil
	})
	// The archive counts as whole when its own end was reached. A signed rd.gz
	// has its signature behind the packed data, which xz reports as damage.
	if err != nil {
		cancel()
	}
	io.Copy(io.Discard, pipe)
	cmd.Wait()
	return err
}

// walk calls f for every member of a tar or a newc cpio, up to its end mark.
func walk(r *bufio.Reader, f func(*tar.Header, io.Reader) error) error {
	magic, err := r.Peek(6)
	if err != nil {
		return fmt.Errorf("no archive in it: %w", err)
	}
	if string(magic) != "070701" && string(magic) != "070702" {
		for tr := tar.NewReader(r); ; {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err == nil {
				err = f(h, tr)
			}
			if err != nil {
				return err
			}
		}
	}
	for {
		raw := make([]byte, 110)
		if _, err := io.ReadFull(r, raw); err != nil {
			return fmt.Errorf("cpio: cut off: %w", err)
		}
		if m := string(raw[:6]); m != "070701" && m != "070702" {
			return fmt.Errorf("cpio: bad header %q", m)
		}
		var v [13]int64
		for i := range v {
			n, err := strconv.ParseUint(string(raw[6+8*i:14+8*i]), 16, 32)
			if err != nil {
				return fmt.Errorf("cpio: %w", err)
			}
			v[i] = int64(n)
		}
		mode, links, mtime, size, nameLen := v[1], v[4], v[5], v[6], v[11]
		if nameLen < 1 || nameLen > 4096 || size > maxMember {
			return fmt.Errorf("cpio: bad sizes")
		}
		b := make([]byte, nameLen+(4-(110+nameLen)%4)%4)
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		h := &tar.Header{Name: string(b[:nameLen-1]), Mode: mode & 0o7777, ModTime: time.Unix(mtime, 0), Size: size}
		if h.Name == "TRAILER!!!" {
			return nil
		}
		body := io.LimitReader(r, size)
		switch mode & 0o170000 {
		case 0o040000:
			h.Typeflag = tar.TypeDir
		case 0o100000:
			h.Typeflag = tar.TypeReg
			// A hard link's data stands only with the last of its names.
			if links > 1 && size == 0 {
				h.Typeflag = tar.TypeLink
			}
		case 0o120000:
			h.Typeflag = tar.TypeSymlink
			if size > 4096 {
				return fmt.Errorf("cpio: bad link")
			}
			t, err := io.ReadAll(body)
			if err != nil {
				return err
			}
			h.Linkname = string(t)
		default:
			h.Typeflag = tar.TypeChar
		}
		if err := f(h, body); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, body); err != nil {
			return err
		}
		if _, err := r.Discard(int((4 - size%4) % 4)); err != nil {
			return err
		}
	}
}
