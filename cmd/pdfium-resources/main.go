package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const release = "https://github.com/bblanchon/pdfium-binaries/releases/download/chromium/8218/"

type archive struct{ name, digest, library, libraryDigest string }

var archives = map[string]archive{
	"darwin/amd64":  {"mac-x64", "29112f4f2ea351b8285ca62dacbcbd825f184f914cbe8486b1de4a4c85013082", "lib/libpdfium.dylib", "d67854a87005b15c5cbf94731f3ae06dda8a8eb1f78046650041e1a022c9cb93"},
	"darwin/arm64":  {"mac-arm64", "2252fbdd084c6691da6b53629c2c512fcbe04cd20baae1eae3c4fb573e59f18f", "lib/libpdfium.dylib", "508a4782b207e8f213843192a7105956e427fddde770e8a59568c3625357f9aa"},
	"linux/amd64":   {"linux-x64", "56a043d7a70a28d990a6dad6a72c84f7587d41c5ed763c830da58e06e3fcbc3b", "lib/libpdfium.so", "b65f72ac27330bd778f737aa7f2db92d1749c67cda8e19a179d1328464e98aaa"},
	"linux/arm64":   {"linux-arm64", "5acb4dcb2110d5e9fbaea2c8ce2b604418e3ad3a2ca56802a880ae47856d3f4a", "lib/libpdfium.so", "5eff8cb60363e34823dc694fa0e11d443e0d4a51467a38ecea5c27f65cde69c0"},
	"windows/amd64": {"win-x64", "b2618ee0062c49b784d42457f8ec9a7fa600f2068f3a3da29abed81966eae6ec", "bin/pdfium.dll", "11d98455fb929224ae006ee7ff4166acd8e251a76bd258938e8baf8a4458d710"},
	"windows/arm64": {"win-arm64", "72514821b33ee659bbd7715ccfdd8764130045255a3220bf3081b2181d9a16de", "bin/pdfium.dll", "946005d8d03271ae96c2d7590c302d9364f3aeea22e757424c37ace9481d547b"},
}

func main() {
	platform := flag.String("platform", runtime.GOOS+"/"+runtime.GOARCH, "Target platform as GOOS/GOARCH. Separate multiple targets with commas.")
	output := flag.String("output", "resources", "Directory for prepared platform resources")
	tag := flag.String("release", "", "Prepare assets and a plugin manifest for this MyGo PDF release tag")
	flag.Parse()
	if *tag != "" {
		if err := prepareRelease(*tag); err != nil {
			log.Fatal(err)
		}
		return
	}
	for target := range strings.SplitSeq(*platform, ",") {
		spec, ok := archives[target]
		if !ok {
			log.Fatalf("PDFium does not support %s", target)
		}
		if err := prepare(*output, target, spec); err != nil {
			log.Fatalf("prepare PDFium for %s: %v", target, err)
		}
	}
}

func prepare(root, target string, spec archive) error {
	parent := filepath.Join(root, strings.Replace(target, "/", "-", 1))
	output := filepath.Join(parent, "pdfium")
	if prepared(output, spec) {
		return nil
	}
	data, err := download(spec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".pdfium-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	next := filepath.Join(stage, "next")
	if err := extract(next, spec.library, data); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(next, archiveMarker), []byte(spec.digest), 0o644); err != nil {
		return err
	}
	if !prepared(next, spec) {
		return fmt.Errorf("PDFium library SHA-256 mismatch")
	}
	return install(next, output, spec)
}

const archiveMarker = ".archive-sha256"

func prepared(dir string, spec archive) bool {
	digest, err := os.ReadFile(filepath.Join(dir, archiveMarker))
	if err != nil || string(digest) != spec.digest {
		return false
	}
	if checkFiles(dir, spec.library) != nil {
		return false
	}
	path := filepath.Join(dir, filepath.Base(spec.library))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, io.LimitReader(file, 32<<20))
	return err == nil && fmt.Sprintf("%x", hash.Sum(nil)) == spec.libraryDigest
}

func install(next, output string, spec archive) error {
	if err := os.Rename(next, output); err == nil || prepared(output, spec) {
		return nil
	}
	// Keep the previous directory so it can be restored if replacement fails.
	previous := filepath.Join(filepath.Dir(next), "previous")
	moveErr := os.Rename(output, previous)
	if moveErr != nil && !os.IsNotExist(moveErr) {
		return moveErr
	}
	if err := os.Rename(next, output); err != nil && !prepared(output, spec) {
		if moveErr == nil {
			return errors.Join(err, os.Rename(previous, output))
		}
		return err
	}
	return nil
}

func download(spec archive) ([]byte, error) {
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Get(release + "pdfium-" + spec.name + ".tgz")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != spec.digest {
		return nil, fmt.Errorf("PDFium archive SHA-256 mismatch")
	}
	return data, nil
}

func extract(dir, library string, data []byte) error {
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer compressed.Close()
	files := tar.NewReader(compressed)
	for {
		entry, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := entry.Name
		if entry.Typeflag != tar.TypeReg || !fs.ValidPath(name) || strings.Contains(name, `\`) {
			continue
		}
		switch {
		case name == library:
			name = filepath.Base(name)
		case name != "LICENSE" && !strings.HasPrefix(name, "licenses/"):
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		body, err := io.ReadAll(files)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return err
		}
	}
	return checkFiles(dir, library)
}

func checkFiles(dir, library string) error {
	for _, name := range []string{filepath.Base(library), "LICENSE", "licenses"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}
